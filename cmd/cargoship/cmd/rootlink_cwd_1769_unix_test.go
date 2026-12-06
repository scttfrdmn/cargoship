//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWatchRoot_PinResolvesTheWorkingDirectorysLink pins the #1769 review: a
// relative watch path's pin kept a symbolic link in the working directory.
// It was EvalSymlinks of the relative path made absolute, which goes through
// $PWD, the working directory as reached through the link, so the pin named
// <link>/docs. A link repointed since matched it, and the agent backed up
// the other directory without a word.
func TestWatchRoot_PinResolvesTheWorkingDirectorysLink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, d := range []string{"A", "B"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, d, "docs"), 0o750))
	}
	link := filepath.Join(base, "cwdlink")
	if err := os.Symlink(filepath.Join(base, "A"), link); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	t.Chdir(link)
	dir, pin, err := watchRoot("docs", true, "", pullRootLinkHints)
	require.NoError(t, err)
	require.True(t, pin, "the first cycle pins it")
	assert.Equal(t, filepath.Join(base, "A", "docs"), dir, "the pin names the directory, not the link")

	// A relative pin saved before the #1717 follow-up names the same
	// directory from here, so it is pinned again, absolute.
	again, pin, err := watchRoot("docs", true, "docs", pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, dir, again)
	assert.True(t, pin)

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(filepath.Join(base, "B"), link))
	t.Chdir(link)
	_, _, err = watchRoot("docs", true, dir, pullRootLinkHints)
	require.Error(t, err, "the working directory's link leads to B now")
	assert.Contains(t, err.Error(), "#1359")
	assert.Contains(t, err.Error(), filepath.Join(base, "B", "docs"))
}
