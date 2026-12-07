//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWatchRoot_RelativeDotDotAfterALink pins R1c of the #1769 review: a
// relative lnk/../x, where lnk is a symbolic link, names x beside lnk's
// target, as the OS resolves it, not x beside lnk. Cleaned lexically, as
// filepath.Abs cleans it, it named the decoy directory beside the link.
func TestWatchRoot_RelativeDotDotAfterALink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	inner, secret := filepath.Join(base, "real", "inner"), filepath.Join(base, "real", "secret")
	decoy := filepath.Join(base, "secret") // where a lexical clean of lnk/../secret lands
	for _, d := range []string{inner, secret, decoy} {
		require.NoError(t, os.MkdirAll(d, 0o750))
	}
	require.NoError(t, os.Symlink(inner, filepath.Join(base, "lnk")))
	t.Chdir(base)
	// Built by hand: filepath.Join would clean it to "secret".
	path := "lnk" + string(filepath.Separator) + ".." + string(filepath.Separator) + "secret"

	_, _, err = watchRoot(path, false, "", pullRootLinkHints)
	require.Error(t, err, "%s reaches its directory through a link, and follow_root_symlink is off", path)
	assert.Contains(t, err.Error(), "symbolic link")

	dir, pin, err := watchRoot(path, true, "", pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, secret, dir, "resolved through the link, as the OS resolves it")
	assert.NotEqual(t, decoy, dir, "not cleaned lexically")
	assert.True(t, pin)

	// A pin saved for it is the same directory from here.
	dir, repin, err := watchRoot(path, true, secret, pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, secret, dir)
	assert.False(t, repin, "the saved pin names the directory the path resolves to")
}
