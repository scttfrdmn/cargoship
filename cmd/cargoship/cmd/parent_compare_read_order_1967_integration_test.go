//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVerify_AFinalManifestStoredEarlierInTheReadOrder pins #1967 at the
// check the write makes (syncParent.verify), as the issue has it: a version
// whose manifest is judged at one key is listed, a final manifest is stored
// at a key a read tries before it, and the write is refused, since a reader
// now resolves the version by the newer one. The objects are bytes the
// check lists, not read.
func TestVerify_AFinalManifestStoredEarlierInTheReadOrder(t *testing.T) {
	const id = "20261207-1967abcdef012345"
	at := func(prefix string, base int, name string) string {
		return manifest.UploadsPrefixes(prefix)[base] + id + "/" + name
	}
	const current, legacy = 0, 1
	for _, tc := range []struct {
		name, prefix   string
		judged, stored func(prefix string) string
		refused        bool
	}{
		{"a current-key manifest stored beside the legacy one judged", "verify-1967-legacy",
			func(p string) string { return at(p, legacy, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) }, true},
		{"an encrypted manifest stored beside the plaintext one judged", "verify-1967-encrypted",
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, current, manifest.EncryptedManifestFileNameGZ) }, true},
		{"a legacy manifest stored beside the current one judged", "verify-1967-control",
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, legacy, manifest.ManifestFileNameGZ) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			put := func(key, body string) {
				t.Helper()
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					Body: bytes.NewReader([]byte(body))})
				require.NoError(t, err)
			}
			put(tc.judged(tc.prefix), "cargoship-test 1967 the manifest judged")
			put(manifest.UploadsPrefix(tc.prefix)+id+"/shard-1/chunk-1.tar.zst", "cargoship-test 1967 a chunk")
			p, err := incrementalParent(ctx, io.Discard, e.s3, e.bucket, tc.prefix, id, parentRole{})
			require.NoError(t, err)
			require.NotNil(t, p)
			require.NoError(t, p.verify(ctx), "nothing changed yet")

			put(tc.stored(tc.prefix), "cargoship-test 1967 a manifest stored after the judgment")
			err = p.verify(ctx)
			if !tc.refused {
				assert.NoError(t, err, "a reader still resolves the version by the manifest judged")
				return
			}
			require.Error(t, err, "a reader now resolves the version by %s", tc.stored(tc.prefix))
			t.Log(err)
			assert.ErrorContains(t, err, "was rewritten (as a dataset prune compacts a version)")
		})
	}
}
