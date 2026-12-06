package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkTree makes base/<dirs...>/share, a symbolic link to base/real, with
// base/real/docs in it, and returns base and the link. It skips the test
// where a symbolic link can't be made.
func linkTree(t *testing.T, dirs ...string) (base, share string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	real := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "docs"), 0o750))
	parent := filepath.Join(append([]string{base}, dirs...)...)
	require.NoError(t, os.MkdirAll(parent, 0o750))
	share = filepath.Join(parent, "share")
	if err := os.Symlink(real, share); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	return base, share
}

// TestLinkInPath_NonASCIIComponents pins review round 2 of #1614: linkInPath
// split the path where os.IsPathSeparator(uint8(r)) held, the low byte of
// each rune, so a letter whose low byte is "/" (Я U+042F, د U+062F, į
// U+012F), or "\" on Windows (ぜ U+305C), split its component. Lstat of the
// pieces failed, so a link after it wasn't found: the #1417 refusal was lost,
// and a followed, pinned path was refused as "no longer reached through a
// symbolic link".
func TestLinkInPath_NonASCIIComponents(t *testing.T) {
	names := []string{"Яндекс", "دليل", "į", "plain"}
	if runtime.GOOS == "windows" {
		names = append(names, "ぜ")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			_, share := linkTree(t, name)
			docs := filepath.Join(share, "docs")
			assert.Equal(t, share, linkInPath(docs), "the link in %s wasn't found", docs)

			_, _, err := watchRoot(docs, false, "", pullRootLinkHints)
			require.Error(t, err, "a parent link must need follow_root_symlink")
			assert.Contains(t, err.Error(), "through the symbolic link "+share)
		})
	}
}

// TestLinkInPath_RelativeForms pins review round 2 of #1614: a path that
// isn't absolute was joined to the working directory as text. That is right
// for a relative path, and wrong for the two Windows forms relative to a
// drive: \data, on the working directory's drive, read as wd\\data, and
// C:data, in drive C's current directory, as wd\C:data. Neither found the
// link in it.
func TestLinkInPath_RelativeForms(t *testing.T) {
	base, share := linkTree(t, "top")
	t.Chdir(base)
	sep := string(filepath.Separator)
	rows := map[string]string{
		"relative":              "top" + sep + "share" + sep + "docs",
		"relative, with \"..\"": "real" + sep + ".." + sep + "top" + sep + "share" + sep + "docs",
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(base)
		rows[`rooted on the current drive (\data)`] = strings.TrimPrefix(share, vol) + sep + "docs"
		rows["in the drive's current directory (C:data)"] = vol + "top" + sep + "share" + sep + "docs"
	}
	for name, path := range rows {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, share, linkInPath(path), "the link in %s wasn't found", path)
		})
	}
}
