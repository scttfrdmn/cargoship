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

// isolatedHome points HOME (and USERPROFILE, which Windows reads) at a fresh
// directory and the working directory at another, so the config search
// (~, ~/.config/cargoship, .) sees only what the test puts there.
// XDG_CONFIG_HOME is unset, so the user config directory is ~/.config
// (#2709).
func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Chdir(t.TempDir())
	return home
}

// TestSetup_WritesTheActiveConfigFile pins #982: setup always wrote
// ~/.cargoship.yaml. When the config in use is another file the search finds
// (~/.cargoship.yml, ~/.config/cargoship/.cargoship.yaml), the new file shadowed
// it: ~/.cargoship.yaml is searched first, so the user's real config stopped
// being read. setup must update the file that is in use.
func TestSetup_WritesTheActiveConfigFile(t *testing.T) {
	for _, rel := range []string{".cargoship.yml", filepath.Join(".config", "cargoship", ".cargoship.yaml")} {
		t.Run(rel, func(t *testing.T) {
			stubSetupAWS(t)
			home := isolatedHome(t)
			active := filepath.Join(home, rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(active), 0o700))
			require.NoError(t, os.WriteFile(active, []byte(userConfig), 0o600))

			require.NoError(t, runSetupWith(strings.NewReader(""), true, true, ""))

			shadow := filepath.Join(home, ".cargoship.yaml")
			_, err := os.Stat(shadow)
			assert.True(t, os.IsNotExist(err), "setup created %s, which shadows the active %s", shadow, active)
			// The active file was the one updated, and kept the user's values.
			aws := section(t, readYAML(t, active), "aws")
			assert.Equal(t, "eu-west-1", aws["region"])
			_, err = os.Stat(active + ".bak")
			assert.NoError(t, err, "setup should have backed up the file it changed")
		})
	}
}

// TestSetup_NoConfigWritesHomeYAML: with no config anywhere, setup still
// creates ~/.cargoship.yaml.
func TestSetup_NoConfigWritesHomeYAML(t *testing.T) {
	stubSetupAWS(t)
	home := isolatedHome(t)
	require.NoError(t, runSetupWith(strings.NewReader(""), true, false, ""))
	_, err := os.Stat(filepath.Join(home, ".cargoship.yaml"))
	assert.NoError(t, err)
}

// TestSetup_KeepsASymlinkedConfig pins #982: the atomic write renamed a temp
// file over the path, so a config that is a symlink (a dotfile manager's) was
// replaced by a regular file and the real target was left stale.
func TestSetup_KeepsASymlinkedConfig(t *testing.T) {
	stubSetupAWS(t)
	home := isolatedHome(t)
	real := filepath.Join(t.TempDir(), "dotfiles", "cargoship.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(real), 0o700))
	require.NoError(t, os.WriteFile(real, []byte(userConfig), 0o600))
	link := filepath.Join(home, ".cargoship.yaml")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}

	require.NoError(t, runSetupWith(strings.NewReader(""), true, true, ""))

	fi, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "setup replaced the symlink %s with a regular file", link)
	data, err := os.ReadFile(real)
	require.NoError(t, err)
	assert.NotEqual(t, userConfig, string(data), "the symlink's target should hold the update")
	assert.Contains(t, string(data), "do not lose", "the target keeps the user's comments")
}

// writeRecordingEditor writes a stand-in $EDITOR that records the path it was
// asked to open into record, and leaves the file alone.
func writeRecordingEditor(t *testing.T, record string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	editCopiesInTestDir(t)
	p := filepath.Join(t.TempDir(), "editor.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" > '" + record + "'\n"
	require.NoError(t, os.WriteFile(p, []byte(script), 0o700))
	return p
}

// TestEditConfig_OpensTheActiveConfigFile pins #982 for `config --edit`: it
// opened (and, if missing, created) ~/.cargoship.yaml whatever file was in use.
func TestEditConfig_OpensTheActiveConfigFile(t *testing.T) {
	home := isolatedHome(t)
	active := filepath.Join(home, ".cargoship.yml")
	require.NoError(t, os.WriteFile(active, []byte(userConfig), 0o600))

	// The "editor" records the file it was given.
	got := filepath.Join(t.TempDir(), "edited")
	editor := writeRecordingEditor(t, got)
	t.Setenv("EDITOR", editor)
	t.Setenv("VISUAL", "")
	prev := configFile
	configFile = ""
	t.Cleanup(func() { configFile = prev })

	_ = editConfig()

	data, err := os.ReadFile(got)
	require.NoError(t, err, "the editor never ran")
	// #2709 review round 6, 2: a private copy of it, named as it is, which
	// is written back to it.
	opened := strings.TrimSpace(string(data))
	assert.Equal(t, filepath.Base(active), filepath.Base(opened))
	assert.True(t, strings.HasPrefix(filepath.Base(filepath.Dir(opened)), "cargoship-edit-"), "%s", opened)
	t.Setenv("EDITOR", writeEditor(t, "aws:\n  region: eu-west-1\n"))
	require.NoError(t, editConfig())
	edited, err := os.ReadFile(active)
	require.NoError(t, err)
	assert.Equal(t, "aws:\n  region: eu-west-1\n", string(edited), "the edit didn't land in %s", active)
	_, err = os.Stat(filepath.Join(home, ".cargoship.yaml"))
	assert.True(t, os.IsNotExist(err), "config --edit created a ~/.cargoship.yaml that shadows %s", active)
}
