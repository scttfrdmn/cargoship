//go:build windows

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// junction makes link a junction to target with mklink /J, which needs no
// privilege, as a symbolic link does, and replaces any link already there.
func junction(t *testing.T, link, target string) {
	t.Helper()
	if _, err := os.Lstat(link); err == nil {
		require.NoError(t, os.Remove(link)) // the junction, not its target
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	require.NoError(t, err, "mklink /J: %s", out)
	fi, err := os.Lstat(link)
	require.NoError(t, err)
	t.Logf("Lstat's mode for the junction %s: %v", link, fi.Mode())
}

// TestWatchRoot_Junction pins #2205 on Windows, where Lstat gives a junction
// ModeIrregular without ModeDir since Go 1.23. linkInPath took only
// ModeSymlink for a link, so a junction in a parent of the watch path, or
// the watch path itself, was no link to it: the path was backed up without
// follow_root_symlink and never pinned, and once the junction was pointed
// elsewhere the scan read that directory, as #1417 did for a symbolic link.
// A junction is a link here, as for dvc status (#1829): it needs the opt-in,
// and is pinned, so a repointed junction is refused. The same goes for a
// volume mount point, which has the same reparse tag, and which a junction
// that any user can make may name too.
func TestWatchRoot_Junction(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	real1, real2 := filepath.Join(base, "real1"), filepath.Join(base, "real2")
	for _, d := range []string{real1, real2} {
		require.NoError(t, os.MkdirAll(filepath.Join(d, "docs"), 0o750))
	}
	docs1, docs2 := filepath.Join(real1, "docs"), filepath.Join(real2, "docs")

	t.Run("in a parent", func(t *testing.T) {
		share := filepath.Join(base, "share")
		junction(t, share, real1)
		docs := filepath.Join(share, "docs")
		assert.Equal(t, share, linkInPath(docs), "the junction in %s wasn't found", docs)

		_, _, err := watchRoot(docs, false, "", pullRootLinkHints)
		require.Error(t, err, "a junction in a parent must need follow_root_symlink")
		assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs1+" through the junction, mount "+
			"point or other reparse point "+share+", and ghostship follows a symlinked watch path only when its "+
			"config sets follow_root_symlink: true on it")
		assert.Contains(t, err.Error(), "or watch "+docs1+" itself")

		// SOURCE_DIR S3_URL, which can't opt in.
		_, _, err = watchRoot(docs, false, "", argRootLinkHints)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Pass "+docs1+" itself")

		dir, pin, err := watchRoot(docs, true, "", pullRootLinkHints)
		require.NoError(t, err)
		assert.Equal(t, docs1, dir, "followed to the directory the junction leads to")
		assert.True(t, pin, "the first cycle pins it")

		dir, pin, err = watchRoot(docs, true, docs1, pullRootLinkHints)
		require.NoError(t, err)
		assert.Equal(t, docs1, dir)
		assert.False(t, pin)

		junction(t, share, real2)
		_, _, err = watchRoot(docs, true, docs1, pullRootLinkHints)
		require.Error(t, err, "a repointed junction must be refused")
		assert.Contains(t, err.Error(), "watch path "+docs+" resolves to "+docs2+" through the junction, mount "+
			"point or other reparse point "+share+", but this writer pinned it to "+docs1)
	})

	t.Run("the watch path", func(t *testing.T) {
		latest := filepath.Join(base, "latest")
		junction(t, latest, docs1)
		assert.Equal(t, latest, linkInPath(latest))

		_, _, err := watchRoot(latest, false, "", pullRootLinkHints)
		require.Error(t, err, "a junction must need follow_root_symlink")
		assert.Contains(t, err.Error(), "watch path "+latest+" is a junction, mount point or other reparse point to "+
			docs1+", and ghostship follows a symlinked watch path only when its config sets follow_root_symlink")

		dir, pin, err := watchRoot(latest, true, "", pullRootLinkHints)
		require.NoError(t, err)
		assert.Equal(t, docs1, dir)
		assert.True(t, pin)

		junction(t, latest, docs2)
		_, _, err = watchRoot(latest, true, docs1, pullRootLinkHints)
		require.Error(t, err, "a repointed junction must be refused")
		assert.Contains(t, err.Error(), "pinned it to "+docs1)
	})

	t.Run("a symbolic link's target holds a junction", func(t *testing.T) {
		// A junction past a symbolic link: EvalSymlinks reads the junction as
		// a file, and fails with "not a directory".
		share := filepath.Join(base, "share2")
		junction(t, share, real1)
		via := filepath.Join(base, "via")
		if err := os.Symlink(share, via); err != nil {
			t.Skipf("can't make a symbolic link here: %v", err)
		}
		docs := filepath.Join(via, "docs")
		dir, pin, err := watchRoot(docs, true, "", pullRootLinkHints)
		require.NoError(t, err)
		assert.Equal(t, docs1, dir)
		assert.True(t, pin)
	})
}
