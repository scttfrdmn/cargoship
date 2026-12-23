package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSearchDirs_SeesTheSameDirectoryThroughALink pins the #2709 review:
// XDG_CONFIG_HOME was compared with ~/.config as a string, so with a home
// reached through a symbolic link (/home a link to /usr/home), and
// XDG_CONFIG_HOME naming the real path, the one directory was searched
// twice. The warning that ~/.config/cargoship's file is shadowed then told
// the user to remove the file being read. Both compare files now, with
// os.SameFile.
func TestSearchDirs_SeesTheSameDirectoryThroughALink(t *testing.T) {
	// linkedHome sets HOME to a symbolic link to a new directory, and
	// returns both.
	linkedHome := func(t *testing.T) (link, real string) {
		t.Helper()
		_, _ = isolate(t)
		real = t.TempDir()
		link = filepath.Join(t.TempDir(), "home")
		if err := os.Symlink(real, link); err != nil {
			t.Skipf("symbolic links unavailable here: %v", err)
		}
		t.Setenv("HOME", link)
		t.Setenv("USERPROFILE", link)
		return link, real
	}

	t.Run("XDG_CONFIG_HOME is ~/.config by another path", func(t *testing.T) {
		link, real := linkedHome(t)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(real, ".config"))
		dotConfig := filepath.Join(link, ".config", "cargoship")
		touch(t, filepath.Join(real, ".config", "cargoship", ".cargoship.yaml"))

		assert.Equal(t, []string{link, dotConfig, "."}, SearchDirs(), "the directory is searched twice")
		p, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dotConfig, ".cargoship.yaml"), p)
		assert.Empty(t, w, "the user is told to remove the file that is read")
	})

	t.Run("~/.config/cargoship's file is a link to the one read", func(t *testing.T) {
		link, _ := linkedHome(t)
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		in := filepath.Join(xdg, "cargoship", ".cargoship.yaml")
		touch(t, in)
		dotConfig := filepath.Join(link, ".config", "cargoship")
		require.NoError(t, os.MkdirAll(dotConfig, 0o700))
		require.NoError(t, os.Symlink(in, filepath.Join(dotConfig, ".cargoship.yaml")))

		p, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, in, p)
		assert.Empty(t, w, "the user is told to remove the file that is read")
	})
}
