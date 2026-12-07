//go:build integration

package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_EncryptionDowngradeIsRefusedAtExpiry pins #1641's review: a
// write-only writer's cache entry expires, and the cycle uploads a full
// version that continues the dataset the entry names. The downgrade check
// looked only at the version a cycle builds on, so after 30 days of
// refusals that full version went ahead with a plaintext manifest.
func TestRunOneSync_EncryptionDowngradeIsRefusedAtExpiry(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)

	p.enc = syncEncryption{kmsClient: e.kms}
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "refused while the entry is fresh")
	before := e.keys(t, p.prefix)

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err := runOneSync(ctx, p)
	if res != nil {
		t.Logf("DeltaSource=%s SyncType=%s CacheNote=%q", res.DeltaSource, res.SyncType, res.CacheNote)
	}
	require.Error(t, err, "the full version at expiry continues the encrypted dataset, so it is refused too")
	t.Log(err)
	assert.ErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), "upload "+first.Result.UploadID+", the newest version of the dataset this cycle's "+
		"full version continues,", "it names the version as the dataset's newest, not as the one the cycle builds on")
	assert.NotContains(t, err.Error(), "the version this cycle builds on")
	assert.Contains(t, err.Error(), "drop_encryption: true")
	assert.Equal(t, before, e.keys(t, p.prefix), "nothing is written")
}

// TestGhostshipRun_DropEncryptionStartsANewDataset pins #1641's review end to
// end in fleet mode, from the signed config's YAML to the cycle. Neither
// remedy the refusal named worked for a write-only writer: `sync --force`
// left the encrypted manifests unreadable to it, so it stayed on its cache
// and was refused again, and so was a config adopted with
// allow_scope_expansion: true. A watch path's drop_encryption: true is the
// operator saying, in the signed config, that the encryption is dropped on
// purpose: the next cycle starts a new dataset with a full version, so
// plaintext never extends the encrypted dataset, which stays as it was.
func TestGhostshipRun_DropEncryptionStartsANewDataset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client func(e *uploadEmulator) *s3.Client
	}{
		{name: "write-only", client: func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) }},
		{name: "reads its manifests", client: func(e *uploadEmulator) *s3.Client { return e.s3 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			// cycle runs one cycle of the config: encrypted, or not; wp is
			// more of the watch path's keys.
			cycle := func(encrypted bool, wp string) (*syncRunResult, error) {
				t.Helper()
				enc, kms := "", ""
				if encrypted {
					enc, kms = "encrypt_manifest: true\n", "  kms_key_id: "+key+"\n"
				}
				raw := fmt.Sprintf("id: w1\n%ss3_config:\n  bucket: %s\n%swatch_paths:\n  - path: %q\n%s", enc, e.bucket, kms, abs, wp)
				cfg, unknown, err := unmarshalGhostshipConfig([]byte(raw))
				require.NoError(t, err)
				require.Empty(t, unknown, "every key is read")
				_, srcs, _, err := buildRunPlan(cfg, "", runDefaults{region: testRegion, storageClass: "STANDARD",
					shardCount: 2, shardStrategy: "round-robin"})
				require.NoError(t, err)
				require.Len(t, srcs, 1)
				s := srcs[0]
				s.s3Client, s.manifestCache, s.enc.kmsClient = tc.client(e), store, e.kms
				return runOneSync(ctx, s)
			}
			first, err := cycle(true, "")
			require.NoError(t, err)
			encKeys := e.keysUnder(t, "writers/w1", first.Result.UploadID)
			require.NotEmpty(t, encKeys)

			// The config drops the encryption without saying so: refused,
			// naming the key that says so.
			touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
			_, err = cycle(false, "")
			require.Error(t, err)
			t.Log(err)
			assert.Contains(t, err.Error(), "drop_encryption: true on this watch path")
			// #1762 round 4: drop_encryption is the one remedy. `sync --force`
			// doesn't help a writer that can't read its manifests, and one
			// that can would extend the encrypted dataset with a plaintext
			// full version.
			assert.NotContains(t, err.Error(), "--force", "drop_encryption is the remedy, for every writer")

			// It says so: a new dataset, with a plaintext full version.
			res, err := cycle(false, "    drop_encryption: true\n")
			require.NoError(t, err, "drop_encryption lets the cycle go ahead")
			t.Logf("ParentWarning=%q", res.ParentWarning)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
			assert.Empty(t, res.PrevUploadID, "it builds on nothing")
			assert.Contains(t, res.ParentWarning, "new dataset")
			assert.Contains(t, res.ParentWarning, first.Result.UploadID)
			fresh, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "writers/w1", res.Result.UploadID)
			require.NoError(t, err, "a plaintext manifest")
			assert.Nil(t, fresh.Encryption)
			assert.Len(t, fresh.Files, 2)
			assert.Empty(t, fresh.PreviousManifestID)
			id, err := manifest.DatasetIDOf(ctx, fresh, nil)
			require.NoError(t, err)
			assert.Equal(t, res.Result.UploadID, id, "a dataset of its own, not the encrypted one")
			assert.Equal(t, 1, fresh.VersionOrdinal)
			assert.Equal(t, encKeys, e.keysUnder(t, "writers/w1", first.Result.UploadID), "the encrypted dataset stays as it was")

			// The next cycle builds on the new dataset; the key does nothing more.
			touchFile(t, src, "b.txt", "cargoship-test b, v4\n", time.Now().Add(-30*time.Minute))
			next, err := cycle(false, "    drop_encryption: true\n")
			require.NoError(t, err)
			assert.Equal(t, res.Result.UploadID, next.PrevUploadID)
			assert.Empty(t, next.ParentWarning)
		})
	}
}
