//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// interruptUpload turns the complete upload id under prefix into an
// interrupted one: its final manifest becomes the partial manifest a run
// saves, and a chunk the run stored after its last save is added. It returns
// the upload's URL.
func (e *uploadEmulator) interruptUpload(t *testing.T, prefix, id string) string {
	t.Helper()
	ctx := context.Background()
	root := prefix + "/uploads/" + id + "/"
	out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(root + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)
	body, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	require.NoError(t, out.Body.Close())
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(root + manifest.PartialManifestFileNameGZ),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
	e.deleteKeys(t, root+manifest.ManifestFileNameGZ)
	e.putObject(t, root+"shard-1/chunk-after-last-save.tar.zst", "cargoship-test 1534 chunk stored after the last save")
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

var lastModifiedRE = regexp.MustCompile(`<LastModified>[^<]*</LastModified>`)

// staleListing points the CLI at a proxy in front of the emulator whose
// listings date every object 2026-01-01, as if the partial manifest had been
// saved long ago. onList, if set, sees each listing's prefix before it is
// forwarded.
func staleListing(t *testing.T, onList func(prefix string)) {
	t.Helper()
	staleListingTo(t, substrateURL, onList)
}

// staleListingTo is staleListing in front of the endpoint to, such as a
// proxy a test set before it (proxyEndpoint).
func staleListingTo(t *testing.T, to string, onList func(prefix string)) {
	t.Helper()
	target, err := url.Parse(to)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !resp.Request.URL.Query().Has("list-type") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>2026-01-01T00:00:00.000Z</LastModified>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") && onList != nil {
			onList(q.Get("prefix"))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestDelete_RemovesAnInterruptedUpload pins #1534: the resuming guide says to
// `cargoship delete` an interrupted upload, but delete read only the final
// manifest, which such an upload doesn't have, so it failed and the chunks and
// the partial manifest stayed billed.
func TestDelete_RemovesAnInterruptedUpload(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "interrupted1534"
	m, _ := e.uploadChunked(t, prefix)
	url := e.interruptUpload(t, prefix, m.UploadID)
	staleListing(t, nil)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "interrupted", "the dry run must say the upload has no final manifest")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+prefix+"/uploads/"+m.UploadID+"/"+manifest.PartialManifestFileNameGZ+"\n")
	assert.NotEmpty(t, e.keys(t, prefix), "a dry run deletes nothing")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix), "delete left objects of the interrupted upload:\n%s", out)
	assert.Contains(t, out, "Deletion complete")
}

// TestDelete_InterruptedUploadKeepsWhatAnotherUploadNames: an object under the
// interrupted upload's own prefix that another upload's manifest names is
// that upload's data, and is kept (#1021, #1432).
func TestDelete_InterruptedUploadKeepsWhatAnotherUploadNames(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "interrupted1534shared"
	a, _ := e.uploadChunked(t, prefix)
	shared := prefix + "/uploads/" + a.UploadID + "/files/shared.txt"
	e.putObject(t, shared, "cargoship-test 1534 shared")

	src := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 1534 b\n"})
	out, err := e.upload(t, src, prefix, "--direct-upload")
	require.NoError(t, err, out)
	var b *manifest.Manifest
	for _, m := range e.manifestsUnder(t, prefix) {
		if m.UploadID != a.UploadID {
			b = m
		}
	}
	require.NotNil(t, b)
	b.Files = append(b.Files, manifest.FileEntry{Path: "shared.txt", Size: int64(len("cargoship-test 1534 shared")), S3Key: shared, ObjectETag: "e", Mode: new(uint32(0o644))})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(context.Background(), e.s3, true))

	url := e.interruptUpload(t, prefix, a.UploadID)
	staleListing(t, nil)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	var left []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, prefix+"/uploads/"+a.UploadID+"/") {
			left = append(left, k)
		}
	}
	assert.Equal(t, []string{shared}, left, "only the object another upload names may stay:\n%s", out)
	assert.Contains(t, out, "Kept:")
}

// TestDelete_RefusesAnInterruptedUploadThatMayBeRunning: a running upload
// saves its partial manifest every 30 seconds, and has no final manifest yet
// either. Deleting it would leave the final manifest it writes naming chunks
// that are gone, so a recently saved partial manifest is refused.
func TestDelete_RefusesAnInterruptedUploadThatMayBeRunning(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "running1534"
	m, _ := e.uploadChunked(t, prefix)
	url := e.interruptUpload(t, prefix, m.UploadID)
	before := e.keys(t, prefix)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "may still be running")
	assert.Equal(t, before, e.keys(t, prefix), "nothing may be deleted")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "a dry run of a refused delete exits non-zero (#1464)")
	assert.Contains(t, out, "may still be running")
}

// TestDelete_InterruptedUploadCompletedMeanwhile: the upload is resumed and
// completes between delete's first look and the delete. Its final manifest
// now names the chunks, so the re-check just before deleting refuses (#1025).
func TestDelete_InterruptedUploadCompletedMeanwhile(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed1534"
	m, _ := e.uploadChunked(t, prefix)
	url := e.interruptUpload(t, prefix, m.UploadID)
	root := prefix + "/uploads/" + m.UploadID + "/"
	partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, m.UploadID)
	require.NoError(t, err)

	var mu sync.Mutex
	guardLists, completed := 0, false
	var completeErr error
	staleListing(t, func(listPrefix string) {
		mu.Lock()
		defer mu.Unlock()
		if listPrefix != manifest.UploadsPrefix(prefix) {
			return
		}
		// The second listing of every manifest is the re-check before deleting.
		if guardLists++; guardLists == 2 {
			completed, completeErr = true, partial.UploadToS3(context.Background(), e.s3, true)
		}
	})

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	mu.Lock()
	defer mu.Unlock()
	require.True(t, completed, "delete never re-checked before deleting:\n%s", out)
	require.NoError(t, completeErr)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "completed")
	assert.Contains(t, e.keys(t, prefix), root+manifest.ManifestFileNameGZ)
	assert.Len(t, dataKeysOf(e.keys(t, prefix)), len(m.Chunks)+2, "the completed upload's chunks must stay")
}
