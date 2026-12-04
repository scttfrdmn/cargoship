//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadRestore_DedupDuplicateKeepsItsMode is #1431 end to end: with
// --enable-dedup a chunked duplicate has no tar member of its own, and it
// restored with the original's mode, so a 0600 copy of a 0644 file came back
// 0644. The upload now records the duplicate's mode (scanner.go) and restore
// applies it (#1510).
func TestUploadRestore_DedupDuplicateKeepsItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to restore")
	}
	e := newUploadEmulator(t)
	content := "cargoship-test dedup duplicate mode\n"
	src := writeSourceTree(t, map[string]string{"a.txt": content, "b_secret.txt": content})
	require.NoError(t, os.Chmod(filepath.Join(src, "a.txt"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(src, "b_secret.txt"), 0o600))

	out, err := e.upload(t, src, "dupmode", "--enable-dedup", "--direct-upload=false")
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, "dupmode", e.keys(t, "dupmode"))
	url := "s3://" + e.bucket + "/dupmode/uploads/" + id

	dst := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dst, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for name, want := range map[string]os.FileMode{"a.txt": 0o644, "b_secret.txt": 0o600} {
		fi, err := os.Stat(filepath.Join(dst, name))
		require.NoError(t, err, "%s restored", name)
		assert.Equal(t, want, fi.Mode().Perm(), "%s restored with the wrong mode", name)
	}
}
