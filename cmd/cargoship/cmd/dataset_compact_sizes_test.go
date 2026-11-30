package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sizeStubS3 returns an S3 client whose every request is answered with status
// and, for a success, a Content-Length of size.
func sizeStubS3(t *testing.T, status int, size string) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status == http.StatusOK {
			w.Header().Set("Content-Length", size)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
}

// TestRecordRealChunkSizes pins the compaction half of #971: a chunk an old
// (pre-2.1) root wrote gets its object's real size; the delta's is untouched.
func TestRecordRealChunkSizes(t *testing.T) {
	merged := func() *manifest.Manifest {
		root := &manifest.Manifest{UploadID: "u1", Version: "2.0",
			Files:  []manifest.FileEntry{{Path: "a", S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}},
			Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst", CompressedSize: 12582912}}}
		delta := &manifest.Manifest{UploadID: "u2", Version: manifest.ManifestVersion, PreviousManifestID: "u1",
			Files:  []manifest.FileEntry{{Path: "b", S3Key: "uploads/u2/shard-0/chunk-0.tar.zst"}},
			Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u2/shard-0/chunk-0.tar.zst", CompressedSize: 100}}}
		return manifest.MergeChain([]*manifest.Manifest{delta, root})
	}
	sizes := func(m *manifest.Manifest) map[string]int64 {
		out := map[string]int64{}
		for _, c := range m.Chunks {
			out[c.S3Key] = c.CompressedSize
		}
		return out
	}

	m := merged()
	if err := recordRealChunkSizes(context.Background(), sizeStubS3(t, http.StatusOK, "1844"), "b", "archives", m); err != nil {
		t.Fatal(err)
	}
	got := sizes(m)
	if got["uploads/u1/shard-0/chunk-0.tar.zst"] != 1844 || got["uploads/u2/shard-0/chunk-0.tar.zst"] != 100 {
		t.Errorf("chunk sizes = %v, want the root's real 1844 and the delta's 100 unchanged", got)
	}

	if err := recordRealChunkSizes(context.Background(), sizeStubS3(t, http.StatusForbidden, ""), "b", "archives", merged()); err == nil {
		t.Error("an old chunk whose size can't be read must stop the compaction")
	}
}
