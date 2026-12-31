package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// captureStdout2004 runs fn and returns everything it wrote to os.Stdout.
func captureStdout2004(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	rd, wr, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = wr
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, rd)
		done <- buf.String()
	}()
	defer func() { os.Stdout = orig }()
	fn()
	_ = wr.Close()
	os.Stdout = orig
	return <-done
}

// TestCleanupPartialUpload_CountsWhatS3Held pins #2004's cleanup count. A
// failed upload's cleanup deletes every key it tracked. It said "Cleanup
// complete: N objects deleted" counting keys S3 never held: a PUT that never
// landed (#1628), or a partial manifest never saved. It now counts only those
// the upload's listing holds. A refused delete is reported either way: a
// key the listing didn't show may still be stored (#2043 review L1).
func TestCleanupPartialUpload_CountsWhatS3Held(t *testing.T) {
	held := []string{"p/uploads/u/shard-0/chunk-1.tar.zst", "p/uploads/u/shard-1/chunk-2.tar.zst"}
	var mu sync.Mutex
	var deleteAsked []string
	refuse := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodHead: // #3137: cleanup asks first whether a final manifest is stored
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var b strings.Builder
			b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated>`)
			for _, k := range held {
				fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>1</Size></Contents>", k)
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = io.WriteString(w, b.String())
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			body, _ := io.ReadAll(r.Body)
			var b strings.Builder
			b.WriteString(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			mu.Lock()
			for _, part := range strings.Split(string(body), "<Key>")[1:] {
				k := part[:strings.Index(part, "</Key>")]
				deleteAsked = append(deleteAsked, k)
				switch {
				case refuse[k]:
					fmt.Fprintf(&b, "<Error><Key>%s</Key><Code>AccessDenied</Code><Message>refused</Message></Error>", k)
				case !strings.Contains(string(body), "<Quiet>true</Quiet>"): // each deleted key is listed, as S3 does
					fmt.Fprintf(&b, "<Deleted><Key>%s</Key></Deleted>", k)
				}
			}
			mu.Unlock()
			b.WriteString(`</DeleteResult>`)
			_, _ = io.WriteString(w, b.String())
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	newPipe := func() *Pipeline {
		return &Pipeline{config: &PipelineConfig{S3Client: client, S3Bucket: "b", S3Prefix: "p", UploadID: "u",
			UseRealS3: true, CleanupOnFailure: true},
			uploadedKeys: []string{"uploads/u/shard-0/chunk-1.tar.zst", "uploads/u/shard-1/chunk-2.tar.zst",
				"uploads/u/shard-2/chunk-3.tar.zst"}} // chunk-3's PUT never landed
	}

	var err error
	var out string
	// #2420: the cleanup's warnings are on stderr, its "Cleanup complete" on
	// stdout.
	warn := captureStderr(t, func() {
		out = captureStdout2004(t, func() { err = newPipe().cleanupPartialUpload(context.Background()) })
	})
	require.NoError(t, err)
	assert.Contains(t, out, "Cleanup complete: 2 objects deleted")
	assert.Empty(t, warn)
	mu.Lock()
	assert.Contains(t, deleteAsked, "p/uploads/u/shard-2/chunk-3.tar.zst", "every tracked key is still deleted")
	assert.Contains(t, deleteAsked, manifest.UploadKey("p", "u", manifest.PartialManifestFileNameGZ))
	// #2043 review L1: a refused key the listing didn't show is still
	// reported. A PUT the run gave up on can land after the listing (#1628),
	// and S3 refuses a key whether it holds it or not.
	refuse["p/uploads/u/shard-2/chunk-3.tar.zst"] = true
	mu.Unlock()
	warn = captureStderr(t, func() {
		out = captureStdout2004(t, func() { err = newPipe().cleanupPartialUpload(context.Background()) })
	})
	var ci *CleanupIncompleteError
	require.ErrorAs(t, err, &ci)
	assert.Equal(t, 2, ci.Total, "the objects S3 held")
	assert.Equal(t, 2, ci.Deleted)
	assert.Equal(t, 1, ci.Unlisted)
	require.Len(t, ci.Failed, 1)
	assert.Equal(t, "p/uploads/u/shard-2/chunk-3.tar.zst", ci.Failed[0].Key)
	assert.Contains(t, warn, "Could not delete s3://b/p/uploads/u/shard-2/chunk-3.tar.zst: AccessDenied: refused")
	assert.Contains(t, warn, "Cleanup incomplete: deleted 2 of 2 objects; S3 refused to delete 1 more that its listing "+
		"didn't show, which a PUT that landed since may have stored")
	assert.NotContains(t, out, "Could not delete", "a warning on stdout")
	assert.NotContains(t, out, "Cleanup incomplete", "a warning on stdout")
	assert.ErrorContains(t, err, "cleanup incomplete: deleted 2 of 2 objects; 0 left, and 1 more S3 refused to delete "+
		"that its listing didn't show: s3://b/p/uploads/u/shard-2/chunk-3.tar.zst (AccessDenied)")

	mu.Lock()
	delete(refuse, "p/uploads/u/shard-2/chunk-3.tar.zst")
	refuse["p/uploads/u/shard-1/chunk-2.tar.zst"] = true // held: it is left
	mu.Unlock()
	warn = captureStderr(t, func() {
		out = captureStdout2004(t, func() { err = newPipe().cleanupPartialUpload(context.Background()) })
	})
	require.ErrorAs(t, err, &ci)
	assert.Equal(t, 2, ci.Total, "the objects S3 held")
	assert.Equal(t, 1, ci.Deleted)
	assert.Zero(t, ci.Unlisted)
	require.Len(t, ci.Failed, 1)
	assert.Equal(t, "p/uploads/u/shard-1/chunk-2.tar.zst", ci.Failed[0].Key)
	assert.Contains(t, warn, "deleted 1 of 2 objects; 1 are left in S3")
	assert.NotContains(t, out, "1 are left in S3", "a warning on stdout")
}
