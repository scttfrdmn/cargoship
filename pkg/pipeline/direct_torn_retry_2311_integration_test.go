//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storedThenRefused is an http.RoundTripper that rewrites the file at path in
// place, to the same size with a newer modification time, around each PUT
// of the direct object whose key ends in suffix: after S3 answered the first,
// so S3 stores it and the file then changed, and before each later one, which
// it refuses as S3 refuses a body that no longer matches the checksum the SDK
// sent with it (#2311).
//
// The refusal is the transport's (badDigest): each later PUT isn't sent.
// Real S3 over TLS stores a body that changes as it is sent, since the SDK
// sends a trailing checksum taken of the bytes as they go, so only the
// emulator, over plain HTTP, refused them itself (#2602). The test needs the
// shape on both: the first PUT stored, then each later one refused.
type storedThenRefused struct {
	t      *testing.T
	next   http.RoundTripper
	suffix string
	path   string
	size   int

	mu      sync.Mutex
	puts    int
	codes   []int // the status of each PUT sent to S3
	refused int   // the PUTs it refused, which it didn't send
	mtime   time.Time
}

func (r *storedThenRefused) rewrite() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mtime = r.mtime.Add(time.Minute)
	// On the SDK's goroutine: assert, not require (#1834).
	assert.NoError(r.t, rewriteInPlace(r.path, byte('A'+r.puts), r.size, r.mtime))
}

func (r *storedThenRefused) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, r.suffix) {
		return r.next.RoundTrip(req)
	}
	r.mu.Lock()
	r.puts++
	first := r.puts == 1
	if !first {
		r.refused++
	}
	r.mu.Unlock()
	if !first {
		r.rewrite()
		return badDigest(req)
	}
	resp, err := r.next.RoundTrip(req)
	if err == nil {
		r.mu.Lock()
		r.codes = append(r.codes, resp.StatusCode)
		r.mu.Unlock()
	}
	r.rewrite()
	return resp, err
}

// TestUpload_DeletesOrCountsTheObjectAnEarlierPUTOfALeftOutFileStored is
// #2311's end to end check. A direct file's first PUT is stored and the file
// then changes; each later PUT is refused (BadDigest), as the file changes
// while it is sent. The transport refuses them, on the emulator and on real
// S3 alike (storedThenRefused, #2602). The file is left out (#1766), but the
// run took whether an object was stored from the last PUT alone, so the
// first one's 2 MiB torn object, which no manifest names, was neither
// deleted nor counted in Undeleted. It is deleted once the manifest is
// stored, and a run that doesn't delete it counts it.
func TestUpload_DeletesOrCountsTheObjectAnEarlierPUTOfALeftOutFileStored(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleanup bool // CleanupOnFailure, which deleteSkippedObjects deletes under
	}{
		{"the run deletes it", true},
		{"a run that doesn't delete counts it", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			files := []string{"torn.img", "keep1.dat", "keep2.dat"}
			for _, name := range files {
				data := []byte("cargoship-test 2311 " + name)
				if name == "torn.img" {
					data = bytes.Repeat([]byte("A"), tornSize)
				}
				require.NoError(t, os.WriteFile(filepath.Join(src, name), data, 0o600))
			}
			puts := &storedThenRefused{t: t, next: http.DefaultTransport, suffix: "/" + DirectFilesSegment + "/torn.img",
				path: filepath.Join(src, "torn.img"), size: tornSize, mtime: time.Now().Add(-time.Hour)}
			client, bucket, region := skipped1766(t, puts)
			prefix := fmt.Sprintf("torn-retry-2311-%d", time.Now().UnixNano())
			set := func(cfg *PipelineConfig) {
				KeepDirectUpload(cfg)
				cfg.EnableDirectUpload = true
				cfg.CleanupOnFailure = tc.cleanup
			}

			result := upload1766(t, client, bucket, region, prefix, src, set, nil, nil)
			require.True(t, result.Success, "a run that leaves a file out stores the rest: %v", result.Errors)
			assert.Equal(t, map[string]SkipReason{"torn.img": SkipChanged}, skippedReasons(result.SkippedFiles))
			require.Equal(t, 3, puts.puts, "the torn file was sent three times")
			assert.Equal(t, []int{http.StatusOK}, puts.codes, "S3 stored the first PUT, the only one sent to it")
			assert.Equal(t, 2, puts.refused, "each later PUT was refused")

			m, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
			require.NoError(t, err, "the run writes its manifest")
			assert.Len(t, m.Files, len(files)-1, "it lists every file but the one left out")

			key := manifest.UploadKey(prefix, result.UploadID, DirectFilesSegment+"/torn.img")
			_, err = client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			if tc.cleanup {
				assert.Error(t, err, "no object of the torn file, which no manifest names, is left")
				assert.Zero(t, result.Undeleted.Objects, "nothing is left to count")
				return
			}
			assert.NoError(t, err, "a run that doesn't delete leaves the first PUT's object")
			assert.Equal(t, int64(1), result.Undeleted.Objects, "and counts it, so the budget books it")
			assert.Equal(t, int64(tornSize), result.Undeleted.Bytes)
			assert.Equal(t, int64(tornSize), result.Undeleted.Stored)
			// The test cleans up what the run leaves.
			_, err = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			assert.NoError(t, err)
		})
	}
}
