package pipeline

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostResponseS3 is an S3 that stores every PUT and answers it with a 500, as
// when S3 stores an object and the response to its PUT is lost, and records
// the keys a DeleteObjects names. Everything else is a 404.
type lostResponseS3 struct {
	mu      sync.Mutex
	stored  []string
	deleted []string
}

func (s *lostResponseS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/bkt/")
	switch {
	case r.Method == http.MethodPut:
		_, _ = io.Copy(io.Discard, r.Body)
		s.stored = append(s.stored, key)
		http.Error(w, "lost", http.StatusInternalServerError)
	case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
		var req struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		_ = xml.NewDecoder(r.Body).Decode(&req)
		for _, o := range req.Objects {
			s.deleted = append(s.deleted, o.Key)
		}
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`)
	default:
		http.NotFound(w, r)
	}
}

// TestS3Uploader_CleanupDeletesAChunkWhoseResponseWasLost pins #1643's fifth
// item, the single-prefix uploader's half of #1628: it tracked a chunk's key
// only once its PUT succeeded, so a failed upload's cleanup left a chunk S3
// had stored, when the responses to its PUT were lost, billed and in no
// manifest. No CLI path builds this uploader (DefaultUploadConfig sets
// EnableMultiPrefix), but a PipelineConfig that leaves EnableMultiPrefix
// unset does.
func TestS3Uploader_CleanupDeletesAChunkWhoseResponseWasLost(t *testing.T) {
	fake := &lostResponseS3{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	client := s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1},
		func(o *s3.Options) { o.UsePathStyle = true })

	p := &Pipeline{config: &PipelineConfig{CleanupOnFailure: true, UseRealS3: true, S3Client: client,
		S3Bucket: "bkt", S3Prefix: "pfx", UploadID: "u-1643"}}
	stage, err := NewS3UploaderStage(&S3UploaderConfig{S3Client: client, Bucket: "bkt", Prefix: "pfx",
		MaxRetries: 1, PartSize: 5 << 20}, nil, nil, p, nil)
	require.NoError(t, err)
	p.s3Uploader = stage

	const key = "uploads/u-1643/shard-0/chunk-1.tar.zst"
	job := &Job{ID: 1, S3Key: key, Archive: io.NopCloser(bytes.NewReader([]byte("cargoship-test 1643 chunk")))}
	require.Error(t, stage.Process(context.Background(), job), "the PUT's response is lost")
	require.Contains(t, fake.stored, "pfx/"+key, "S3 stored the chunk")

	require.NoError(t, p.cleanupPartialUpload(context.Background()))
	assert.Contains(t, fake.deleted, "pfx/"+key, "the failed upload's cleanup deletes the chunk S3 stored")
}
