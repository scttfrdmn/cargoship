package cmd

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestValidateChainDataset covers the chain completeness check that replaced
// a hard-coded "dataset-completeness: true" (#1046).
func TestValidateChainDataset(t *testing.T) {
	base := &manifest.Manifest{
		UploadID: "base",
		Chunks:   []manifest.ChunkEntry{{S3Key: "uploads/base/shard-0/chunk-0.tar.zst"}},
		Files:    []manifest.FileEntry{{Path: "a", S3Key: "uploads/base/shard-0/chunk-0.tar.zst"}},
	}
	direct := &manifest.Manifest{
		UploadID: "direct", PreviousManifestID: "base",
		Files: []manifest.FileEntry{{Path: "b", S3Key: "uploads/direct/files/b"}},
	}
	cases := []struct {
		name   string
		files  []manifest.FileEntry
		valid  bool
		inText string
	}{
		{"every file is backed by a chunk or a direct object", []manifest.FileEntry{base.Files[0], direct.Files[0]}, true, ""},
		{"a file names an object no version records", []manifest.FileEntry{{Path: "c", S3Key: "uploads/gone/shard-0/chunk-9.tar.zst"}}, false, "c is stored in uploads/gone"},
		{"a file names no object", []manifest.FileEntry{{Path: "d"}}, false, "d names no stored object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := validateChainDataset([]*manifest.Manifest{direct, base}, &manifest.Manifest{Files: tc.files})
			assert.Equal(t, tc.valid, res.Valid)
			assert.Equal(t, tc.valid, res.Checks["dataset-completeness"])
			assert.True(t, res.Checks["chain-structure"])
			if tc.inText != "" {
				require.Len(t, res.Errors, 1)
				assert.Contains(t, res.Errors[0].Message, tc.inText)
			}
		})
	}
}

// TestRunDeepVerify_EmptyUploadSaysWhy: an empty upload failed verify --deep
// with no reason (#1046).
func TestRunDeepVerify_EmptyUploadSaysWhy(t *testing.T) {
	m := &manifest.Manifest{UploadID: "empty", Bucket: "b", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256}
	var err error
	out := captureStdout(t, func() {
		err = runDeepVerify(context.Background(), glacierDownloader{}, nil, m, "b", "", false)
	})
	require.Error(t, err)
	assert.Contains(t, out, "records no files")
	assert.Contains(t, err.Error(), "records no files")
}

// glacierDownloader answers every GetObject as S3 does for an unrestored
// GLACIER object.
type glacierDownloader struct{}

func (glacierDownloader) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, &types.InvalidObjectState{Message: aws.String("not valid for the object's storage class"), StorageClass: types.StorageClassGlacier}
}

// TestRunDeepVerify_ArchivedIsNotMissing: an unrestored GLACIER chunk was
// reported MISSING (#1046).
func TestRunDeepVerify_ArchivedIsNotMissing(t *testing.T) {
	m := &manifest.Manifest{
		UploadID: "u", Bucket: "b", CompressionType: "zstd", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256,
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: "00"}},
		Files:  []manifest.FileEntry{{Path: "a.txt", S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Size: 1}},
	}
	var err error
	out := captureStdout(t, func() {
		err = runDeepVerify(context.Background(), glacierDownloader{}, nil, m, "b", "", false)
	})
	require.Error(t, err)
	assert.NotContains(t, out, "MISSING")
	for _, want := range []string{
		"chunk 0 ARCHIVED", "a.txt ARCHIVED", "GLACIER",
		"1 archived (need a restore) (of 1 chunks)", "1 archived (need a restore) (of 1 files)",
		"run verify --deep again",
	} {
		assert.Contains(t, out, want)
	}
	assert.Contains(t, err.Error(), "1 archived")
}

func TestArchivedCount(t *testing.T) {
	assert.Equal(t, "", archivedCount(0))
	assert.Equal(t, fmt.Sprintf(", %d archived (need a restore)", 3), archivedCount(3))
}
