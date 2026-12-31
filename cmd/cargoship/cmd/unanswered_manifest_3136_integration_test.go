//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUpload_AnUnansweredManifestWriteKeepsTheUpload pins #3136 for upload.
// Each PUT of the final manifest got no answer, as when the network drops
// it, and the read-back found nothing at the key. The upload said "❌ Upload
// failed" and its cleanup deleted every object it stored, though S3 can
// still store an attempt it got. It now says the final manifest is
// unconfirmed and may yet appear, keeps everything, and exits 1, and
// --resume, on a working network, writes the manifest.
func TestUpload_AnUnansweredManifestWriteKeepsTheUpload(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "unanswered-upload-3136"
	files := map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, files)

	dp := newDroppedManifestProxy(t, e, prefix, 0, false)
	t.Setenv("AWS_ENDPOINT_URL", dp.url)
	out, err := e.upload(t, src, prefix)
	key, puts, reads := dp.counts()
	require.Greater(t, puts, 1, "the SDK must have retried the write that went unanswered")
	require.Positive(t, reads, "the upload must have read its manifest's key back")
	id := newUploadIn(prefix, key)
	require.NotEmpty(t, id)

	require.Error(t, err)
	t.Logf("output:\n%s\nerror: %v", out, err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.NotContains(t, out, "Upload failed", "nothing failed for certain: the manifest may yet be stored")
	assert.NotContains(t, out, "Cleanup complete")
	assert.Contains(t, out, "Upload "+id+": the final manifest is unconfirmed")
	assert.Contains(t, err.Error(), "may or may not be stored")
	assert.Contains(t, err.Error(), "may yet appear")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Contains(t, err.Error(), "--resume", "the error says how to finish the upload")
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	_, objects := e.storedUnder(t, prefix+"/uploads/"+id)
	assert.Positive(t, objects, "what the upload stored is kept")

	out, err = e.upload(t, src, prefix, "--resume")
	require.NoError(t, err, out)
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, dest, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for rel, body := range files {
		got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		if assert.NoError(t, rerr, "%s must restore:\n%s", rel, out) {
			assert.Equal(t, body, string(got), rel)
		}
	}
}

// TestRunOneSync_AnUnansweredManifestWriteMayBeStored pins #3136 for an
// agent cycle, whose cleanup is off. A cycle whose final manifest PUTs went
// unanswered, with nothing at the key when it was read back, failed with
// "failed to upload manifest", as if no version could exist. Its version may
// yet be stored, so it says so, as a cycle that can't read the key back does
// (#1622), and the next cycle, on a working network, stores the change once.
func TestRunOneSync_AnUnansweredManifestWriteMayBeStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, e.s3)
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	want["a.txt"] = "cargoship-test a, changed\n"
	touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))

	dp := newDroppedManifestProxy(t, e, p.prefix, 0, false, v1)
	dropped := p
	dropped.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(dp.url) })
	res, err := runOneSync(ctx, dropped)
	key, puts, reads := dp.counts()
	require.Positive(t, puts, "the proxy must have dropped the version's manifest write")
	require.Positive(t, reads, "the cycle must have read its manifest's key back")
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "may or may not be stored")
	assert.Contains(t, err.Error(), "may yet appear")
	v2 := newUploadIn(p.prefix, key, v1)
	require.NotEmpty(t, v2)
	require.NotNil(t, res)
	u := unconfirmedManifest(res.Result)
	require.NotNil(t, u, "its result must carry the unconfirmed manifest")
	assert.Equal(t, key, u.Key)
	assert.NoError(t, u.ReadErr, "the read found nothing; it didn't fail")
	assert.True(t, res.Result.Interrupted, "nothing failed for certain")
	assert.NotContains(t, err.Error(), "wasn't written")

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, next.NoChanges, "the change isn't stored")
	assert.Equal(t, v1, next.PrevUploadID)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "the change is stored once")
	assertDatasetRestores(t, e, p.prefix, want)
}
