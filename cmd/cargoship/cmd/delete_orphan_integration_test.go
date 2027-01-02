//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// orphanUpload turns the complete upload id under prefix into what a sync
// that failed before it saved any manifest leaves: its objects, and no
// manifest of any kind. It returns the upload's URL.
func (e *uploadEmulator) orphanUpload(t *testing.T, prefix, id string) string {
	t.Helper()
	e.deleteKeys(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
	require.NotEmpty(t, e.keys(t, prefix+"/uploads/"+id), "the orphan keeps its data objects")
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

// keysUnder returns the keys under upload id's own uploads/<id>/.
func (e *uploadEmulator) keysUnder(t *testing.T, prefix, id string) []string {
	t.Helper()
	var out []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, prefix+"/uploads/"+id+"/") {
			out = append(out, k)
		}
	}
	return out
}

// TestDelete_RemovesAnUploadWithNoManifest pins #1563: a sync that failed
// before it saved a manifest of any kind left its chunks under uploads/<id>/,
// and delete, which looked for a manifest, said NoSuchKey; only the scuttle
// recipe or `aws s3 rm` removed them.
func TestDelete_RemovesAnUploadWithNoManifest(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "orphan1563"
	m, _ := e.uploadChunked(t, prefix)
	url := e.orphanUpload(t, prefix, m.UploadID)
	staleListing(t, nil)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "no manifest", "the dry run must say the upload has no manifest")
	assert.NotEmpty(t, e.keysUnder(t, prefix, m.UploadID), "a dry run deletes nothing")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Empty(t, e.keysUnder(t, prefix, m.UploadID), "delete left objects of the upload:\n%s", out)
	assert.Contains(t, out, "Deletion complete")
	// The #2555 review, N2: #2549 moved this notice after the probe of the
	// rooted roots, so a refusal there doesn't print it first. A delete that
	// goes on still says it.
	assert.Contains(t, out, "No manifest: upload "+m.UploadID+" saved none, so its objects are found by listing "+
		"uploads/"+m.UploadID+"/")
}

// TestDelete_NoManifestKeepsWhatAnotherUploadNames: an object under the
// upload's own prefix that another upload's manifest names is that upload's
// data, and is kept (#1021, #1432).
func TestDelete_NoManifestKeepsWhatAnotherUploadNames(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "orphan1563shared"
	a, _ := e.uploadChunked(t, prefix)
	shared := prefix + "/uploads/" + a.UploadID + "/files/shared.txt"
	e.putObject(t, shared, "cargoship-test 1563 shared")

	src := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 1563 b\n"})
	out, err := e.upload(t, src, prefix, "--direct-upload")
	require.NoError(t, err, out)
	var b *manifest.Manifest
	for _, m := range e.manifestsUnder(t, prefix) {
		if m.UploadID != a.UploadID {
			b = m
		}
	}
	require.NotNil(t, b)
	b.Files = append(b.Files, manifest.FileEntry{Path: "shared.txt", Size: int64(len("cargoship-test 1563 shared")), S3Key: shared, ObjectETag: "e", Mode: new(uint32(0o644))})
	b.TotalFiles = int64(len(b.Files))
	require.NoError(t, b.UploadToS3(context.Background(), e.s3, true))

	url := e.orphanUpload(t, prefix, a.UploadID)
	staleListing(t, nil)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Equal(t, []string{shared}, e.keysUnder(t, prefix, a.UploadID), "only the object another upload names is left")
}

// TestDelete_RefusesAnUploadWithNoManifestThatMayBeRunning: with no manifest,
// what is still being written is the only sign that a sync or upload is
// running. A delete then would leave the manifest it writes naming objects
// that are gone, so it is refused: an object written within the quiet
// period, or a multipart upload under it that is still receiving parts.
func TestDelete_RefusesAnUploadWithNoManifestThatMayBeRunning(t *testing.T) {
	t.Run("an object written just now", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "orphan1563recent"
		m, _ := e.uploadChunked(t, prefix)
		url := e.orphanUpload(t, prefix, m.UploadID)
		before := e.keysUnder(t, prefix, m.UploadID)

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		t.Log(out)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "may still be running")
		assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "nothing is deleted")
	})
	t.Run("a multipart upload still receiving parts", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "orphan1563mpu"
		m, _ := e.uploadChunked(t, prefix)
		url := e.orphanUpload(t, prefix, m.UploadID)
		ctx := context.Background()
		key := aws.String(prefix + "/uploads/" + m.UploadID + "/shard-2/chunk-in-flight.tar.zst")
		mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket), Key: key})
		require.NoError(t, err)
		_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: key, UploadId: mpu.UploadId,
			PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("cargoship-test 1563 part"))})
		require.NoError(t, err)
		before := e.keysUnder(t, prefix, m.UploadID)
		staleListing(t, nil) // the objects look old; the part doesn't

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		t.Log(out)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "may still be running")
		assert.Equal(t, before, e.keysUnder(t, prefix, m.UploadID), "nothing is deleted")
	})
}

// failManifestWrites points the CLI at a proxy in front of the emulator that
// refuses every PUT of a final manifest under prefix whose upload isn't one
// of known, as a failure to write the manifest does.
func failManifestWrites(t *testing.T, e *uploadEmulator, prefix string, known ...string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if r.Method == http.MethodPut && newUploadIn(prefix, key, known...) != "" &&
			isFinalManifestName(key[strings.LastIndex(key, "/")+1:]) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>cargoship-test 1563 denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestSync_AFailedSyncDeletesWhatItStored pins the other half of #1563: a
// sync's pipeline didn't clean up on failure, as upload's does (#158, #999),
// and saves no partial manifest, so every failed sync left its objects under
// uploads/<id>/ with nothing to find them by.
func TestSync_AFailedSyncDeletesWhatItStored(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "failedsync1563"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1563 a\n", "b.txt": "cargoship-test 1563 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)

	touchFile(t, src, "a.txt", "cargoship-test 1563 a, v2\n", time.Now().Add(-time.Hour))
	failManifestWrites(t, e, prefix, vs[0].UploadID)
	require.Error(t, e.sync(t, src, prefix), "the sync must fail when its manifest can't be written")

	var left []string
	for _, k := range e.keys(t, prefix) {
		if newUploadIn(prefix, k, vs[0].UploadID) != "" {
			left = append(left, k)
		}
	}
	assert.Empty(t, left, "a failed sync must delete the objects it stored")
}
