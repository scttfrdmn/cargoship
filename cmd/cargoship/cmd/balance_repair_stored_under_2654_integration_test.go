//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalanceRepair_StoresTheRepairAsItsDataIsStored pins #2654: balance
// --repair --execute stored the repaired manifest under the KMS key its
// content records, which whoever wrote that manifest chose. The guard
// judges the chain by where its data is found stored (#2614), so a
// manifest a read trusts could record another key than its data's, and the
// repair stored it under that key with the operator's credentials. Of an
// upload outside KMS, a manifest stored again by anyone who may PutObject,
// recording the dataset's key, was stored under that key, so every read
// after took it as written by someone who may use the key. Now the repair
// is stored under the key its data is found under (DataKey), or, with none
// of its data under a KMS key, as its manifest object is stored. A manifest
// that records the key its data is under is stored under it, as before.
func TestBalanceRepair_StoresTheRepairAsItsDataIsStored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		data     bool // the upload's data is under a KMS key, which its manifest object is stored under
		recorded bool // the manifest records another key than the one its object is stored under
	}{
		{name: "data under a key, the manifest recording another", data: true, recorded: true},
		{name: "data under a key, the manifest recording it", data: true, recorded: false},
		{name: "data outside KMS, the manifest stored under a key and recording another", data: false, recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			ctx := context.Background()
			storedKey, other := e.newKey(t), e.newKey(t)
			const prefix = "repair2654"
			var m *manifest.Manifest
			if tc.data {
				m = e.keyedChunked2614(t, prefix, storedKey, 12, 2048)
			} else {
				m = e.chunked2641(t, prefix, 12, 2048)
			}
			// One file named in a chunk named as a balance names one, for the
			// repair to point back at its own chunk, stored as its data is.
			planted := *m
			planted.Files = append([]manifest.FileEntry(nil), m.Files...)
			rebalanced := "uploads/" + m.UploadID + "/shard-1/chunk-rebalance-9.tar.zst"
			cp := &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
				CopySource: aws.String(e.bucket + "/" + manifest.ResolveObjectKey(m.Prefix, m.Bucket, planted.Files[0].S3Key)),
				Key:        aws.String(prefix + "/" + rebalanced)}
			if tc.data {
				cp.ServerSideEncryption, cp.SSEKMSKeyId = s3types.ServerSideEncryptionAwsKms, aws.String(storedKey)
			}
			_, err := e.s3.CopyObject(ctx, cp)
			require.NoError(t, err)
			planted.Files[0].S3Key = rebalanced
			if tc.recorded {
				planted.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: other}
			}
			body, err := planted.ToJSONCompressed()
			require.NoError(t, err)
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:                  aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)),
				Body:                 bytes.NewReader(body),
				ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(storedKey)})
			require.NoError(t, err)

			out, err := e.balance(t, prefix, m.UploadID, nil, "--repair", "--execute")
			t.Log(out)
			require.NoError(t, err, out)
			require.Contains(t, out, "Storing the repaired manifest", "the test needs a repair that is stored")
			alg, under := e.manifestSSE2614(t, prefix, m.UploadID)
			assert.Equal(t, "aws:kms", alg)
			assert.Equal(t, storedKey, under, "the repair is stored under the key its data, or its manifest object, is under")
			got, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, m.UploadID)
			require.NoError(t, err)
			require.NotNil(t, got.RebalanceCheck, "the repair is stored")
		})
	}
}
