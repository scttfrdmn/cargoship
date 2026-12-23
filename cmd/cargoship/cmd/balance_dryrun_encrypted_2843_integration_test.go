//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceDryRun_SaysAnEncryptedUploadIsRefused pins #2843. balance
// --execute refuses an upload whose manifest records encryption, before
// anything is read or written (#903), and a dry run planned it and exited 0:
// the check came after the dry run returned. A dry run says why --execute
// would refuse, and exits 1 (#2665), so it says this too, after its plan, as
// it does of a copied or moved upload: v0.54.0 documented that --dry-run of
// an encrypted upload still shows its plan. Of an upload under
// a KMS key on a bucket whose default is that key, which no check of how its
// chunks are stored refuses (refuseMoveOutOfKMS), and of one whose manifest,
// stored over data outside KMS, records a key. Neither run changes anything.
func TestBalanceDryRun_SaysAnEncryptedUploadIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		planted bool // the manifest is stored again, over data outside KMS, recording a key
		other   bool // the bucket's default encryption isn't the upload's key
	}{
		{name: "an upload under the bucket's default KMS key"},
		{name: "a manifest recording a key over data outside KMS", planted: true},
		// Its chunks' storage is refused too (refuseMoveOutOfKMS), and the
		// dry run says each.
		{name: "an upload under a key the bucket's default isn't", other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			const prefix = "balance2843"
			var m *manifest.Manifest
			if tc.planted {
				m = e.chunked2641(t, prefix, 12, 2048)
				planted := *m
				planted.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}
				e.storeManifestAs2843(t, &planted, manifest.StoredSSE{Algorithm: s3types.ServerSideEncryptionAwsKms,
					KMSKeyID: key})
			} else {
				if !tc.other {
					e.defaultKMS2641(t, key)
				}
				m = e.keyedChunked2614(t, prefix, key, 12, 2048)
			}
			at := manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)
			before, was := e.keys(t, prefix), e.objectBody(t, at)
			for _, run := range []struct {
				args []string
				dry  bool
			}{
				{args: []string{"--dry-run", "--threshold", "1.01"}, dry: true},
				{args: []string{"--execute", "--yes", "--threshold", "1.01"}},
			} {
				out, err := e.balance(t, prefix, m.UploadID, nil, run.args...)
				t.Logf("%v\n%s\nerr: %v", run.args, out, err)
				require.Error(t, err, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				if run.dry {
					// As of a copied or moved upload: the plan, then the refusal.
					assert.Contains(t, out, "🔍 Dry Run Results:", "the dry run shows its plan")
					assert.Contains(t, out, "Files to move:")
					assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: rebalancing an encrypted upload "+
						"is not supported")
					if tc.other {
						assert.Contains(t, out, "--execute would refuse, to keep files under a KMS key")
						assert.Equal(t, 2, strings.Count(out, "⛔ This balance --execute would be REFUSED"),
							"each refusal is said")
					}
				} else {
					assert.ErrorContains(t, err, "refusing to rebalance: rebalancing an encrypted upload is not supported")
					assert.NotContains(t, out, "Dry Run Results")
				}
				assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
				assert.Equal(t, was, e.objectBody(t, at), "the manifest is as it was")
			}
		})
	}
}

// storeManifestAs2843 stores m in place of its upload's manifest, as sse
// says, as anyone who may PutObject in the bucket can.
func (e *uploadEmulator) storeManifestAs2843(t *testing.T, m *manifest.Manifest, sse manifest.StoredSSE) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)),
		Body: bytes.NewReader(body), ServerSideEncryption: sse.Algorithm, SSEKMSKeyId: aws.String(sse.KMSKeyID)})
	require.NoError(t, err)
}
