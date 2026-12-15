//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// selectPaths stands in for browse's terminal UI: it selects paths, files
// as the manifest records them, and takes the destination given on the
// command line.
func selectPaths(paths ...string) browseSelector {
	return func(_ *manifest.Manifest, destHint string) (*tui.RestoreResult, error) {
		return &tui.RestoreResult{DestDir: destHint, SelectedPaths: paths}, nil
	}
}

// TestBrowse_AChainOfTwoSourceRootsNeedsTheFlag pins #2302 for browse: of
// the chain #1713 is about, browse warned, then restored A's files under
// their whole path, A's y.txt, which v2 replaced, among them, and exited 0.
// It now refuses a selection that holds a file outside v2's root, as
// download does (#1713 review), unless --allow-mixed-roots, and writes
// nothing. A selection under v2's root goes ahead, with the warning.
func TestBrowse_AChainOfTwoSourceRootsNeedsTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-browse-2302"
	m1, m2 := e.mixedChain(t, prefix, true)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID

	for name, sel := range map[string]browseSelector{
		"every file":  selectAllFiles,
		"A's y.txt":   selectPaths(filepath.Join(m1.SourcePath, "y.txt")),
		"B's and A's": selectPaths(filepath.Join(m2.SourcePath, "y.txt"), filepath.Join(m1.SourcePath, "x.txt")),
	} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, newBrowseCmd(sel), url, dest, "--region", testRegion)
			if assert.Error(t, err, "browse restored files outside v2's root:\n%s", out) {
				t.Log(err)
				assert.ErrorContains(t, err, "--allow-mixed-roots")
				assert.ErrorContains(t, err, m2.SourcePath, "the root v2 records")
				assert.ErrorContains(t, err, m1.SourcePath, "and a selected file outside it")
			}
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "a refused browse writes nothing")
		})
	}

	t.Run("under v2's root", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectPaths(filepath.Join(m2.SourcePath, "y.txt"))), url, dest, "--region", testRegion)
		require.NoError(t, err, "a selection under the version's root is only warned:\n%s", out)
		assert.Contains(t, out, "source roots")
		got, err := os.ReadFile(filepath.Join(dest, "y.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got))
	})

	t.Run("--allow-mixed-roots", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--allow-mixed-roots", "--region", testRegion)
		require.NoError(t, err, out)
		got, err := os.ReadFile(filepath.Join(dest, "y.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got), "v2's y.txt is at the root")
	})
}

// TestShellGet_AChainOfTwoSourceRootsNeedsTheFlag pins #2302 for shell's
// get: of the chain #1713 is about, get restored A's y.txt, which v2
// replaced, under its whole path. It now refuses a file outside v2's root,
// as download does, unless get --allow-mixed-roots, and writes nothing. A
// file under v2's root is got as before.
func TestShellGet_AChainOfTwoSourceRootsNeedsTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-shell-2302"
	m1, m2 := e.mixedChain(t, prefix, true)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID

	var sh *archiveShell
	var err error
	loaded := captureStdout(t, func() {
		sh, err = openArchiveShell(context.Background(), url, testRegion, 0, shellTrust{}, false)
	})
	require.NoError(t, err, loaded)
	var out bytes.Buffer
	sh.out = &out
	var aY, bY string
	for shellPath, recorded := range sh.paths {
		switch recorded {
		case filepath.Join(m1.SourcePath, "y.txt"):
			aY = shellPath
		case filepath.Join(m2.SourcePath, "y.txt"):
			bY = shellPath
		}
	}
	require.NotEmpty(t, aY, "the shell lists A's y.txt: %v", sh.paths)
	require.NotEmpty(t, bY, "the shell lists B's y.txt: %v", sh.paths)

	// get is asked for a name in its directory, into a destination relative
	// to the working directory. (A temporary directory's path may hold a
	// space, which the shell split a command on before #2366; the #2366
	// test names a whole path, quoted.)
	t.Chdir(t.TempDir())
	get := func(flags, shellPath, dest string) string {
		t.Helper()
		out.Reset()
		sh.cwd = path.Dir(shellPath)
		sh.dispatch(context.Background(), "get "+flags+path.Base(shellPath)+" "+dest)
		t.Logf("get %s%s: %s", flags, shellPath, out.String())
		return out.String()
	}

	said := get("", aY, "refused")
	assert.Contains(t, said, "--allow-mixed-roots", "get refuses A's y.txt")
	assert.Contains(t, said, m2.SourcePath, "naming the root v2 records")
	assert.Contains(t, said, m1.SourcePath, "and the file outside it")
	assert.Contains(t, said, "get: refusing to restore upload ", "#2411 review: get still restores")
	assert.Contains(t, said, "and is placed under its whole path", "and says where the file would be placed")
	assert.NotContains(t, said, "Restored")
	_, err = os.Lstat("refused")
	assert.True(t, os.IsNotExist(err), "a refused get writes nothing: %v", err)

	said = get("", bY, "b")
	assert.Contains(t, said, "Restored", "a file under v2's root is got")
	got, err := os.ReadFile(filepath.Join("b", "y.txt"))
	require.NoError(t, err, said)
	assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got))

	said = get("--allow-mixed-roots ", aY, "a")
	assert.Contains(t, said, "Restored", "get --allow-mixed-roots gets it")
	got, err = os.ReadFile(filepath.Join("a", filepath.FromSlash(aY)))
	require.NoError(t, err, said)
	assert.Equal(t, "cargoship-test 1713 y, v1\n", string(got), "A's y.txt, under its whole path")
}
