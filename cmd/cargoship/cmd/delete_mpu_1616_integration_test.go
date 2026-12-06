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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

var initiatedRE = regexp.MustCompile(`<Initiated>[^<]*</Initiated>`)

// staleMultipart points the CLI at a proxy in front of the emulator that
// dates every listed object, every multipart upload's start and every part
// 2026-01-01, as if the run that left them had stopped long ago. With
// denyAbort, it refuses every AbortMultipartUpload, as a bucket policy or a
// missing s3:AbortMultipartUpload does.
func staleMultipart(t *testing.T, denyAbort bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	const old = "2026-01-01T00:00:00.000Z"
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		q := resp.Request.URL.Query()
		listing := q.Has("list-type") || q.Has("uploads") || resp.Request.Method == http.MethodGet && q.Has("uploadId")
		if !listing {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>"+old+"</LastModified>"))
		body = initiatedRE.ReplaceAll(body, []byte("<Initiated>"+old+"</Initiated>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if denyAbort && r.Method == http.MethodDelete && r.URL.Query().Has("uploadId") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>cargoship-test 1616 denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// openMultipart starts a multipart upload at key and stores one part of it,
// as a run that stopped while storing a chunk leaves behind.
func (e *uploadEmulator) openMultipart(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key), UploadId: mpu.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("cargoship-test 1616 part"))})
	require.NoError(t, err)
}

// openMultipartKeys returns the keys of the multipart uploads in progress
// under prefix.
//
// The emulator (Substrate v0.130.0, emulator/s3_plugin.go listMultipartUploads)
// ignores ListMultipartUploads' Prefix and returns every multipart upload in
// the bucket (#1715). This helper, and delete's listOpenUploads, keep only the
// keys under the prefix they asked for, so the emulator and S3 give them the
// same set: no test here passes because the server filters nothing, and a
// wrong Prefix would be as wrong against either.
func (e *uploadEmulator) openMultipartKeys(t *testing.T, prefix string) []string {
	t.Helper()
	var keys []string
	p := s3.NewListMultipartUploadsPaginator(e.s3, &s3.ListMultipartUploadsInput{Bucket: aws.String(e.bucket), Prefix: aws.String(prefix + "/")})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, u := range page.Uploads {
			// The emulator ignores Prefix.
			if k := aws.ToString(u.Key); strings.HasPrefix(k, prefix+"/") {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// TestDelete_AbortsTheUploadsOpenMultipartUploads pins #1616: delete removed
// a complete or interrupted upload's objects but never listed its multipart
// uploads, so one a run left open under uploads/<id>/ stayed, its parts
// billed, while delete printed "Deletion complete!" and exited 0. Only an
// upload with no manifest had them listed, and then only counted.
func TestDelete_AbortsTheUploadsOpenMultipartUploads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(e *uploadEmulator, t *testing.T, prefix, id string)
	}{
		{"a complete upload", func(*uploadEmulator, *testing.T, string, string) {}},
		{"an interrupted upload", func(e *uploadEmulator, t *testing.T, prefix, id string) { e.interruptUpload(t, prefix, id) }},
		{"an upload with no manifest", func(e *uploadEmulator, t *testing.T, prefix, id string) { e.orphanUpload(t, prefix, id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "mpu1616"
			m, url := e.uploadChunked(t, prefix)
			tc.shape(e, t, prefix, m.UploadID)
			e.openMultipart(t, prefix+"/uploads/"+m.UploadID+"/shard-3/chunk-in-flight.tar.zst")
			require.Len(t, e.openMultipartKeys(t, prefix), 1)
			staleMultipart(t, false)

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Incomplete:       1 multipart upload(s)", "the dry run must count the open multipart upload")
			assert.Len(t, e.openMultipartKeys(t, prefix), 1, "a dry run aborts nothing")

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Empty(t, e.keysUnder(t, prefix, m.UploadID), "delete left objects of the upload")
			assert.Empty(t, e.openMultipartKeys(t, prefix), "delete left the upload's multipart upload open, its parts billed")
			assert.Contains(t, out, "Aborted:          1 multipart upload(s)")
			assert.Contains(t, out, "Deletion complete")
		})
	}
}

// TestDelete_RefusesAnUploadWithAMultipartUploadReceivingParts: a multipart
// upload under the upload's own uploads/<id>/ that received a part within
// the quiet period is a run still storing a chunk there. Delete neither
// aborts it nor deletes the upload under it (#1616, as #1563 refuses for an
// upload with no manifest).
func TestDelete_RefusesAnUploadWithAMultipartUploadReceivingParts(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mpu1616active"
	m, url := e.uploadChunked(t, prefix)
	e.openMultipart(t, prefix+"/uploads/"+m.UploadID+"/shard-3/chunk-in-flight.tar.zst")
	before := e.keysUnder(t, prefix, m.UploadID)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "received a part")
	assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "nothing is deleted")
	assert.Len(t, e.openMultipartKeys(t, prefix), 1, "a multipart upload receiving parts is not aborted")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.Error(t, err, "a dry run of a refused delete exits non-zero (#1464)")
	assert.Contains(t, out, "received a part")
}

// TestDelete_AMultipartUploadThatCannotBeAbortedIsReported: an abort S3
// refuses (a role without s3:AbortMultipartUpload) stops the delete before
// any object is deleted, and exits non-zero. The objects used to go first and
// the abort after, so every chunk was deleted and the manifest kept naming
// them, and every re-run did the same (review round 2).
func TestDelete_AMultipartUploadThatCannotBeAbortedIsReported(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mpu1616denied"
	m, url := e.uploadChunked(t, prefix)
	key := prefix + "/uploads/" + m.UploadID + "/shard-3/chunk-in-flight.tar.zst"
	e.openMultipart(t, key)
	before := e.keysUnder(t, prefix, m.UploadID)
	require.Contains(t, before, manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ))
	require.Greater(t, len(before), 1, "the upload has data objects besides its manifest")
	staleMultipart(t, true)

	for run := 1; run <= 2; run++ {
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		t.Log(out)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "could not be aborted")
		assert.Contains(t, err.Error(), "nothing was deleted")
		assert.Contains(t, out, key)
		assert.NotContains(t, out, "Deletion complete!")
		assert.NotContains(t, out, "Deleting ", "run %d: no object may be deleted before the aborts succeed", run)
		assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "run %d: every object and the manifest stay", run)
		assert.Len(t, e.openMultipartKeys(t, prefix), 1)
	}
}
