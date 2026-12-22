//go:build integration

package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	assertModes(t, dest, modes, out)
}

// assertModes checks that each file of modes is restored under dest with its
// mode.
func assertModes(t *testing.T, dest string, modes map[string]os.FileMode, out string) {
	t.Helper()
	for name, mode := range modes {
		fi, err := os.Stat(filepath.Join(dest, name))
		require.NoError(t, err, out)
		assert.Equal(t, fmt.Sprintf("%o", mode), fmt.Sprintf("%o", fi.Mode().Perm()), "%s restores with its mode", name)
	}
}

// TestBalance_AMovedFileOfACompactedVersionRestoresWithItsMode is #1954's
// second test: a version dataset prune compacted names the chunks of both
// versions it merged, and balance moves files out of its own, which restore
// with their own modes. Of four files, v2 changes three, so the compaction
// names three in v2's chunk and one in v1's, and balance moves v2's three
// (as #1930's TestBalance_ACompactedVersionRestoresByteIdentical). #2659: a
// balance moves only the version's own files; v2 changed the two larger,
// and balance moved three, from both chunks.
func TestBalance_AMovedFileOfACompactedVersionRestoresWithItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to restore")
	}
	e := newUploadEmulator(t)
	const prefix = "balance-keeps-mode-compacted-1954"
	body := func(tag string, size int) string {
		b := make([]byte, size)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	modes := map[string]os.FileMode{"f000.dat": 0o600, "f001.dat": 0o755, "f002.dat": 0o640, "f003.dat": 0o700}
	want := map[string]string{}
	for i := range 4 {
		// #2629: the smaller two of 4 KiB, so that moving one of the larger,
		// from v2's chunk, still lowers the imbalance.
		want[fmt.Sprintf("f%03d.dat", i)] = body("v1", []int{16, 16, 4, 4}[i]*1024)
	}
	src := writeSourceTree(t, want)
	for name, mode := range modes {
		require.NoError(t, os.Chmod(filepath.Join(src, name), mode))
	}
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	for _, name := range []string{"f000.dat", "f001.dat", "f002.dat"} {
		want[name] = body("v2", 16*1024)
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(want[name]), 0o600))
		mt := time.Now().Add(10 * time.Minute)
		require.NoError(t, os.Chtimes(p, mt, mt))
	}
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	kept := vs[1].UploadID
	require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID)
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+kept)

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Files moved:       3")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for name, b := range want {
		got, err := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, err, out)
		assert.True(t, string(got) == b, "%s restores byte-identical", name)
	}
	assertModes(t, dest, modes, out)
}
