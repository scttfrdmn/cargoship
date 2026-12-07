//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBalance_AMovedFileRestoresWithItsMode pins #1954 end to end: balance
// wrote each file it moved with mode 0644, and restore applies a chunked
// file's mode from its tar header, so a 0600 file came back readable by
// every user and an executable lost its execute bits. Of four files in one
// chunk of one shard, balance moves three; each restores with its own mode.
func TestBalance_AMovedFileRestoresWithItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to restore")
	}
	e := newUploadEmulator(t)
	const prefix = "balance-keeps-mode-1954"
	modes := map[string]os.FileMode{"f000.dat": 0o600, "f001.dat": 0o755, "f002.dat": 0o640, "f003.dat": 0o700}
	want := map[string]string{}
	for name := range modes {
		want[name] = strings.Repeat("cargoship-test 1954 "+name+"\n", 512)
	}
	src := writeSourceTree(t, want)
	for name, mode := range modes {
		require.NoError(t, os.Chmod(filepath.Join(src, name), mode))
	}
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID

	out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Files moved:       3")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for name, mode := range modes {
		fi, err := os.Stat(filepath.Join(dest, name))
		require.NoError(t, err, out)
		assert.Equal(t, fmt.Sprintf("%o", mode), fmt.Sprintf("%o", fi.Mode().Perm()), "%s restores with its mode", name)
	}
}
