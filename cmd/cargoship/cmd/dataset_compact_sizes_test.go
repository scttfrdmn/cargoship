package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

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

// keyHeader answers HeadObject from sizes, and with errs[key] or a NotFound
// for a key it doesn't hold, recording the keys asked for.
type keyHeader struct {
	sizes map[string]int64
	errs  map[string]error
	asked []string
}

func (h *keyHeader) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	h.asked = append(h.asked, k)
	if err := h.errs[k]; err != nil {
		return nil, err
	}
	size, ok := h.sizes[k]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(size)}, nil
}

// TestHeadStoredObject: an object NotFound at its key is read at the first of
// its other keys that holds it (#1637), past one that fails otherwise. A miss
// at every key is its key's NotFound, unless another key failed otherwise.
func TestHeadStoredObject(t *testing.T) {
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	h := &keyHeader{sizes: map[string]int64{"third": 7}, errs: map[string]error{"second": slowDown}}
	out, err := headStoredObject(context.Background(), h, "b", "first", []string{"second", "third"})
	if err != nil || aws.ToInt64(out.ContentLength) != 7 {
		t.Fatalf("headStoredObject = %v, %v; want the object at third", out, err)
	}
	if fmt.Sprint(h.asked) != "[first second third]" {
		t.Errorf("asked for %v, want every key in order", h.asked)
	}

	_, err = headStoredObject(context.Background(), &keyHeader{}, "b", "first", []string{"second"})
	if !manifest.IsNotFound(err) {
		t.Errorf("a miss at every key = %v, want a NotFound", err)
	}
	_, err = headStoredObject(context.Background(), &keyHeader{errs: map[string]error{"second": slowDown}}, "b", "first", []string{"second", "third"})
	if !errors.Is(err, slowDown) {
		t.Errorf("a miss with another key failing otherwise = %v, want that error", err)
	}
}

// TestHeadStoredObject_AccessDenied: S3 answers a HEAD of a missing key 403,
// not 404, to a caller without s3:ListBucket, so a 403 at the object's key
// sends the HEAD on to its other keys too (#1637). When none holds it, the
// error is the 403 its key got.
func TestHeadStoredObject_AccessDenied(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	h := &keyHeader{sizes: map[string]int64{"third": 7}, errs: map[string]error{"first": denied, "second": denied}}
	out, err := headStoredObject(context.Background(), h, "b", "first", []string{"second", "third"})
	if err != nil || aws.ToInt64(out.ContentLength) != 7 {
		t.Fatalf("headStoredObject = %v, %v; want the object at third", out, err)
	}
	if fmt.Sprint(h.asked) != "[first second third]" {
		t.Errorf("asked for %v, want every key in order", h.asked)
	}

	_, err = headStoredObject(context.Background(), &keyHeader{errs: map[string]error{"first": denied, "second": denied}},
		"b", "first", []string{"second", "third"})
	if err != error(denied) {
		t.Errorf("a 403 at the key and a miss at every other = %v, want the key's 403 as it is", err)
	}
}

// TestRecordRealChunkSizes_RecordedBucket: a chunk's key resolves in the
// bucket its manifest records, which for a dataset copied from another bucket
// isn't the one it is read from. A key recorded as a path-style URL before
// v0.16.0 names that bucket, which is stripped only when it is the one the
// manifest records.
func TestRecordRealChunkSizes_RecordedBucket(t *testing.T) {
	const key = "p/uploads/u1/shard-0/chunk-0.tar.zst"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/copy/"+key {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", "1844")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	client := s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
	m := &manifest.Manifest{UploadID: "u1", Version: "2.0", Bucket: "orig", Prefix: "p",
		Chunks: []manifest.ChunkEntry{{S3Key: "http://s3.example/orig/" + key, CompressedSize: 12582912}}}

	if err := recordRealChunkSizes(context.Background(), client, "copy", "p", m); err != nil {
		t.Fatal(err)
	}
	if got := m.Chunks[0].CompressedSize; got != 1844 {
		t.Errorf("CompressedSize = %d, want the object's 1844", got)
	}
}
