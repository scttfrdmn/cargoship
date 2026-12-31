package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
)

// deletingS3 is a client for an S3 that lists nothing under the upload and
// confirms every delete it is sent.
func deletingS3(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead: // #3137: cleanup asks first whether a final manifest is stored
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			_, _ = io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated></ListBucketResult>`)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			body, _ := io.ReadAll(r.Body)
			var b strings.Builder
			b.WriteString(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			for _, part := range strings.Split(string(body), "<Key>")[1:] {
				fmt.Fprintf(&b, "<Deleted><Key>%s</Key></Deleted>", part[:strings.Index(part, "</Key>")])
			}
			b.WriteString(`</DeleteResult>`)
			_, _ = io.WriteString(w, b.String())
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestCleanupPartialUpload_NotCleanedWhileAPutWasNeverAnswered pins #2880
// review, round 6: a fresh run's cleanup set Cleaned once every delete was
// confirmed, though a PUT the run sent whose response was lost, or that
// failed, can be stored after the cleanup's listing and delete (#1628). Its
// budget reservation was then released, with that object counted by
// nothing. Cleaned stays unset while a PUT the run sent was never answered
// as stored, so the reservation is left, erring high.
func TestCleanupPartialUpload_NotCleanedWhileAPutWasNeverAnswered(t *testing.T) {
	const chunk = "uploads/u/shard-0/chunk-1.tar.zst"
	for name, tc := range map[string]struct {
		set     func(p *Pipeline)
		cleaned bool
	}{
		"a chunk's PUT never answered": {set: func(p *Pipeline) {
			p.s3Uploader = &S3UploaderStage{sent: []string{chunk}}
		}},
		"a multi-prefix chunk's PUT never answered": {set: func(p *Pipeline) {
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{sent: []string{chunk}}
		}},
		"a file's PUT never answered": {set: func(p *Pipeline) {
			p.directUploader = &DirectUploaderStage{sent: []string{"p/uploads/u/a.txt"}}
		}},
		"every PUT answered as stored": {set: func(p *Pipeline) {
			p.s3Uploader, p.multiPrefixUploader, p.directUploader = &S3UploaderStage{}, &S3MultiPrefixUploaderStage{}, &DirectUploaderStage{}
			for _, k := range []string{chunk, "uploads/u/shard-0/chunk-2.tar.zst"} {
				p.s3Uploader.noteSent(k)
				p.s3Uploader.noteStored(k)
				p.multiPrefixUploader.noteSent(k)
				p.multiPrefixUploader.noteStored(k)
			}
			p.directUploader.noteSent("p/uploads/u/a.txt")
			p.directUploader.noteStored("p/uploads/u/a.txt")
		}, cleaned: true},
		"one of two never answered": {set: func(p *Pipeline) {
			p.directUploader = &DirectUploaderStage{}
			p.directUploader.noteSent("p/uploads/u/a.txt")
			p.directUploader.noteStored("p/uploads/u/a.txt")
			p.directUploader.noteSent("p/uploads/u/b.txt")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Client: deletingS3(t), S3Bucket: "b", S3Prefix: "p", UploadID: "u",
				UseRealS3: true, CleanupOnFailure: true}}
			tc.set(p)
			captureStderr(t, func() {
				_ = captureStdout2004(t, func() { assert.NoError(t, p.cleanupPartialUpload(context.Background())) })
			})
			assert.Equal(t, tc.cleaned, p.cleanedStored, "every delete was confirmed")
		})
	}
}
