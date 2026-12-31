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

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCleanupPartialUpload_CleanedOnlyWhenEveryDeleteIsConfirmed pins #2880
// review, round 3: a fresh run's cleanup that found no key to delete set
// Cleaned, and returned before its partial manifest's delete, so a run that
// stored data whose keys it didn't track released its budget reservation.
// Cleaned is set only when every delete, the partial manifest's with them,
// is confirmed.
func TestCleanupPartialUpload_CleanedOnlyWhenEveryDeleteIsConfirmed(t *testing.T) {
	partial := manifest.UploadKey("p", "u", manifest.PartialManifestFileNameGZ)
	for name, tc := range map[string]struct {
		keys    []string
		refuse  string
		cleaned bool
	}{
		"no key to delete":               {},
		"every delete confirmed":         {keys: []string{"uploads/u/shard-0/chunk-1.tar.zst"}, cleaned: true},
		"the partial manifest's refused": {keys: []string{"uploads/u/shard-0/chunk-1.tar.zst"}, refuse: partial},
		"a chunk's refused":              {keys: []string{"uploads/u/shard-0/chunk-1.tar.zst"}, refuse: "p/uploads/u/shard-0/chunk-1.tar.zst"},
	} {
		t.Run(name, func(t *testing.T) {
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
						k := part[:strings.Index(part, "</Key>")]
						if k == tc.refuse {
							fmt.Fprintf(&b, "<Error><Key>%s</Key><Code>AccessDenied</Code><Message>refused</Message></Error>", k)
						} else {
							fmt.Fprintf(&b, "<Deleted><Key>%s</Key></Deleted>", k)
						}
					}
					b.WriteString(`</DeleteResult>`)
					_, _ = io.WriteString(w, b.String())
				default:
					w.WriteHeader(http.StatusNotImplemented)
				}
			}))
			t.Cleanup(srv.Close)
			client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
			p := &Pipeline{config: &PipelineConfig{S3Client: client, S3Bucket: "b", S3Prefix: "p", UploadID: "u",
				UseRealS3: true, CleanupOnFailure: true}, uploadedKeys: tc.keys}
			captureStderr(t, func() {
				_ = captureStdout2004(t, func() { _ = p.cleanupPartialUpload(context.Background()) })
			})
			assert.Equal(t, tc.cleaned, p.cleanedStored)
		})
	}
}
