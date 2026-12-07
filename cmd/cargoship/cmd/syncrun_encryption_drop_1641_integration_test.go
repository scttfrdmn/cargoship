//go:build integration

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_EncryptionDowngradeIsRefused pins #1641. A fleet writer whose
// config dropped encrypt_manifest, or its KMS key, wrote the next version of
// an encrypted dataset with a plaintext manifest listing the changed files,
// or its data under the bucket's default encryption. `cargoship sync`
// refuses that (#990); runOneSync, which the agent runs, didn't check. The
// cycle is now refused, naming the config key that keeps the encryption and
// the way to drop it deliberately, whether the writer reads the version it
// builds on from S3 or from its manifest cache.
func TestRunOneSync_EncryptionDowngradeIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client func(e *uploadEmulator) *s3.Client
		source string
	}{
		{name: "from S3", client: func(e *uploadEmulator) *s3.Client { return e.s3 }, source: deltaSourceS3},
		{name: "from the cache", client: func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) },
			source: deltaSourceCache},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
			p := fleetCycleParams(t, e, src, tc.client(e))
			p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
			before := e.keys(t, p.prefix)

			for _, drop := range []struct {
				name      string
				enc       syncEncryption
				configKey string
			}{
				{name: "encrypt_manifest", enc: syncEncryption{kmsKeyID: key, kmsClient: e.kms}, configKey: "encrypt_manifest: true"},
				{name: "the KMS key", enc: syncEncryption{kmsClient: e.kms}, configKey: "s3_config.kms_key_id"},
			} {
				run := p
				run.enc = drop.enc
				res, err := runOneSync(ctx, run)
				if res != nil {
					t.Logf("DeltaSource=%s", res.DeltaSource)
				}
				require.Error(t, err, "dropping %s must not weaken the next version", drop.name)
				t.Log(err)
				assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
				assert.Contains(t, err.Error(), "the version this cycle builds on (upload "+first.Result.UploadID+")")
				assert.Contains(t, err.Error(), drop.configKey)
				assert.Contains(t, err.Error(), "drop_encryption: true", "the way to drop it on purpose (#1641 review)")
				// #1762 round 4: drop_encryption is the one remedy, for a
				// writer that reads its manifests too.
				assert.NotContains(t, err.Error(), "--force")
				assert.Equal(t, before, e.keys(t, p.prefix), "nothing is written")
			}

			// The config as it was: the cycle builds on the encrypted version.
			second, err := runOneSync(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, tc.source, second.DeltaSource)
			assert.Equal(t, first.Result.UploadID, second.PrevUploadID)
		})
	}
}
