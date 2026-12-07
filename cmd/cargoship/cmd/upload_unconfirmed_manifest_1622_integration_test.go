//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestUpload_UnconfirmedManifestSaysSo pins how upload reports a final
// manifest that may or may not be stored (#1622): its write failed, and the
// key couldn't be read back. It isn't headed "❌ Upload failed" (#1651 item
// 11): nothing was deleted, and --resume finishes the upload, which is what
// the error says to run. Here the manifest is stored, so the resume says
// "already completed" and succeeds (#1786 review round 2), and the upload
// restores.
func TestUpload_UnconfirmedManifestSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "unconfirmed-upload-1622"
	files := map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"}
	src := writeSourceTree(t, files)

	lp := newLostManifestProxy(t, e, prefix, true)
	t.Setenv("AWS_ENDPOINT_URL", lp.url)
	out, err := e.upload(t, src, prefix)
	key, puts, stored, reads := lp.counts()
	require.True(t, stored, "the proxy must have stored the manifest")
	require.Greater(t, puts, 1, "the SDK must have retried the write whose response was lost")
	require.Positive(t, reads, "the upload must have tried to read its manifest back")
	id := newUploadIn(prefix, key)
	require.NotEmpty(t, id)

	require.Error(t, err)
	t.Logf("output:\n%s\nerror: %v", out, err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.NotContains(t, out, "Upload failed", "nothing failed for certain: the manifest may be stored")
	assert.Contains(t, out, "Upload "+id+": the final manifest is unconfirmed")
	assert.Contains(t, err.Error(), "may or may not be stored")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Contains(t, err.Error(), "--resume", "the error says how to finish the upload")
	assert.Equal(t, 1, strings.Count(out, "may or may not be stored"), "the message is reported once:\n%s", out)

	// On a working network, --resume finds the manifest stored. The S3
	// client is cached by bucket and region, not endpoint, so without the
	// clear the resume kept the proxy's, whose HEAD of the manifest failed,
	// and "check whether upload … already completed" passed for the finding.
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	out, err = e.upload(t, src, prefix, "--resume")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")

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
