package pipeline

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// putStoringS3 is an S3 that answers every PUT as stored, and a listing of
// upload u's root as holding storedState's chunk 3, its 100-byte object,
// which a resume checks before it skips the chunk (#2201, #2270).
// Everything else is a 404.
type putStoringS3 struct{}

func (putStoringS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query(); r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == "pfx/uploads/u/" {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bkt</Name>`+
			`<Prefix>pfx/uploads/u/</Prefix><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated>`+
			`<Contents><Key>pfx/uploads/u/shard-0/chunk-3.tar.zst</Key><Size>100</Size></Contents></ListBucketResult>`)
		return
	}
	if r.Method != http.MethodPut {
		http.NotFound(w, r)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("ETag", `"0123456789abcdef0123456789abcdef"`)
	w.WriteHeader(http.StatusOK)
}

// TestS3Uploaders_RecordWhatS3Stores pins #1702 on both chunk uploaders: a
// chunk sent is stored as the archive bytes its upload read, which are its
// object, not as the bytes the archiver archived; and a chunk a resume skips
// as its object's size, as the interrupted run's manifest proves it.
func TestS3Uploaders_RecordWhatS3Stores(t *testing.T) {
	srv := httptest.NewServer(putStoringS3{})
	defer srv.Close()
	client := s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1},
		func(o *s3.Options) { o.UsePathStyle = true })
	cfg := func() *S3UploaderConfig {
		return &S3UploaderConfig{S3Client: client, Bucket: "bkt", Prefix: "pfx", MaxRetries: 1, PartSize: 5 << 20}
	}
	uploaders := []struct {
		name    string
		process func(t *testing.T, p *Pipeline, job *Job) error
	}{
		{"single-prefix", func(t *testing.T, p *Pipeline, job *Job) error {
			s, err := NewS3UploaderStage(cfg(), nil, nil, p, nil)
			require.NoError(t, err)
			return s.Process(context.Background(), job)
		}},
		{"multi-prefix", func(t *testing.T, p *Pipeline, job *Job) error {
			s, err := NewS3MultiPrefixUploaderStage(cfg(), map[string]<-chan *Job{"shard-0": make(chan *Job)}, nil, 1, p, nil)
			require.NoError(t, err)
			return s.processJob(context.Background(), job, "shard-0")
		}},
	}

	a := chunking.File{Path: "a", Size: 1, ModTime: t0}
	b := chunking.File{Path: "b", Size: 2, ModTime: t0}
	stored := storedState() // chunk 3 holds a and b, its object 100 bytes
	stored.Version = "2.1"
	stored.Chunks[0].Checksum = "sha256:00" // which proves its size
	body := []byte("cargoship-test 1702 chunk, as zstd stored it")

	for _, u := range uploaders {
		t.Run(u.name+", sent", func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{UseRealS3: true, S3Client: client, S3Bucket: "bkt", S3Prefix: "pfx", UploadID: "u-1702"}}
			job := &Job{ID: 1, S3Key: "uploads/u-1702/shard-0/chunk-1.tar.zst", Archive: io.NopCloser(bytes.NewReader(body)), ArchiveSize: 4096}
			require.NoError(t, u.process(t, p, job))
			assertStored(t, job, ClassTotal{Bytes: 4096, Stored: int64(len(body)), Objects: 1})
		})
		t.Run(u.name+", skipped by a resume", func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{UseRealS3: true, S3Client: client, S3Bucket: "bkt", S3Prefix: "pfx", UploadID: "u",
				ResumeMode: true, Quiet: true}, resumeIdx: newResumeIndex(stored)}
			job := &Job{ID: 4, S3Key: "uploads/u/shard-0/chunk-4.tar.zst", Chunk: chunking.Chunk{Files: files(a, b), TotalSize: 3},
				Archive: io.NopCloser(bytes.NewReader(body))}
			require.NoError(t, u.process(t, p, job))
			require.True(t, job.Skipped)
			assertStored(t, job, ClassTotal{Bytes: 3, Stored: 100, Objects: 1})
		})
		t.Run(u.name+", skipped by a resume, its size unproven", func(t *testing.T) {
			unproven := storedState() // a state before 2.1: its sizes were estimates (#445)
			p := &Pipeline{config: &PipelineConfig{UseRealS3: true, S3Client: client, S3Bucket: "bkt", S3Prefix: "pfx", UploadID: "u",
				ResumeMode: true, Quiet: true}, resumeIdx: newResumeIndex(unproven)}
			job := &Job{ID: 4, S3Key: "uploads/u/shard-0/chunk-4.tar.zst", Chunk: chunking.Chunk{Files: files(a, b), TotalSize: 3},
				Archive: io.NopCloser(bytes.NewReader(body))}
			require.NoError(t, u.process(t, p, job))
			require.True(t, job.Skipped)
			assertStored(t, job, ClassTotal{Bytes: 3, Stored: 3, Objects: 1, Estimated: true})
		})
	}
}

// assertStored asserts job stored want, in STANDARD.
func assertStored(t *testing.T, job *Job, want ClassTotal) {
	t.Helper()
	var r Result
	r.addStoredByClass(job)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: want}, r.StoredByClass,
		"the bytes counted, and what S3 stores")
}
