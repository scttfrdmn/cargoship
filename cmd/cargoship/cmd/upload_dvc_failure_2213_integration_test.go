//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_AFailedDVCStepExits1 pins #2213: a --generate-dvc-files step
// that failed printed a warning, and the upload exited 0, so a pipeline that
// asked for the .dvc files went on without them. It now exits 1, and the
// upload is kept: its manifest is stored, and the error says so.
func TestUpload_AFailedDVCStepExits1(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2213 a\n"})
	// A regular file where the .dvc files' directory should be: the step
	// can't create it.
	notADir := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o600))

	const prefix = "dvc-fail-2213"
	out, err := e.upload(t, src, prefix, "--generate-dvc-files", "--dvc-output-dir", notADir)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--generate-dvc-files")
	assert.Contains(t, err.Error(), "is stored")
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	assert.Contains(t, err.Error(), id, "the error names the upload it kept")
	var manifests int
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, prefix+"/uploads/"+id+"/manifest") {
			manifests++
		}
	}
	assert.Positive(t, manifests, "the upload is kept")

	t.Run("a DVC step that works still exits 0", func(t *testing.T) {
		dir := t.TempDir()
		out, err := e.upload(t, src, prefix+"-ok", "--generate-dvc-files", "--dvc-output-dir", dir)
		require.NoError(t, err, out)
		entries, rerr := os.ReadDir(dir)
		require.NoError(t, rerr)
		assert.NotEmpty(t, entries, "the .dvc files are written")
	})
}
