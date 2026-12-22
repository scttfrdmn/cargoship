//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveConfigFile_SkipsAWorkingDirConfigOthersCanWrite pins #2709. A
// .cargoship.yaml in the working directory was read whoever wrote it, so a
// directory others can write to, a shared project tree or /tmp, could set
// the bucket, the endpoint or the KMS key of every command run there. It is
// read now only when its group and others can't write to it, as git's
// safe.directory has it for a repository, and one that isn't is skipped
// with a warning that names it, with why and what to do. A .yml beside it
// that passes is read; a home config, searched first, wins with no warning.
func TestResolveConfigFile_SkipsAWorkingDirConfigOthersCanWrite(t *testing.T) {
	for _, tc := range []struct {
		mode os.FileMode
		read bool
	}{{0o600, true}, {0o644, true}, {0o400, true}, {0o646, false}, {0o666, false}, {0o602, false}, {0o777, false}} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			_, cwd := isolate(t)
			p := filepath.Join(cwd, ".cargoship.yaml")
			touch(t, p)
			require.NoError(t, os.Chmod(p, tc.mode))
			got, w, err := ResolveConfigFile("")
			require.NoError(t, err)
			if tc.read {
				assert.Equal(t, filepath.Join(".", ".cargoship.yaml"), got)
				assert.Empty(t, w)
				return
			}
			assert.Empty(t, got, "a config others can write to is read")
			abs, err := filepath.Abs(".cargoship.yaml")
			require.NoError(t, err)
			for _, want := range []string{"skipping " + abs + ": ", "read only when you own it and no one else can write to it",
				"others can write to it (mode " + octal(tc.mode) + ")", "FAT, exFAT or SMB mount",
				"none of its settings apply", "chmod o-w", "#2709"} {
				assert.Contains(t, w, want)
			}
			got, err = WriteTarget("")
			require.NoError(t, err)
			assert.NotEqual(t, filepath.Join(".", ".cargoship.yaml"), got, "setup and config --edit write the skipped file")
		})
	}

	t.Run("a .yml beside it", func(t *testing.T) {
		_, cwd := isolate(t)
		touch(t, filepath.Join(cwd, ".cargoship.yaml"))
		require.NoError(t, os.Chmod(filepath.Join(cwd, ".cargoship.yaml"), 0o666))
		touch(t, filepath.Join(cwd, ".cargoship.yml"))
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(".", ".cargoship.yml"), got)
		assert.Contains(t, w, ".cargoship.yaml: ", "the skipped .yaml is named")
	})

	t.Run("both skipped", func(t *testing.T) {
		_, cwd := isolate(t)
		for _, name := range []string{".cargoship.yaml", ".cargoship.yml"} {
			touch(t, filepath.Join(cwd, name))
			require.NoError(t, os.Chmod(filepath.Join(cwd, name), 0o666))
		}
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Equal(t, 2, strings.Count(w, "skipping "), "one warning naming both: %s", w)
	})

	t.Run("a home config", func(t *testing.T) {
		home, cwd := isolate(t)
		touch(t, filepath.Join(cwd, ".cargoship.yaml"))
		require.NoError(t, os.Chmod(filepath.Join(cwd, ".cargoship.yaml"), 0o666))
		touch(t, filepath.Join(home, ".cargoship.yaml"))
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".cargoship.yaml"), got)
		assert.Empty(t, w, "the working directory isn't searched")
	})

	t.Run("an explicit path", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, "cargoship.yaml")
		touch(t, p)
		require.NoError(t, os.Chmod(p, 0o666))
		got, w, err := ResolveConfigFile(p)
		require.NoError(t, err)
		assert.Equal(t, p, got, "a path the user names is read")
		assert.Empty(t, w)
	})
}

// octal is mode's permission bits as the warning gives them, 0664.
func octal(mode os.FileMode) string {
	const digits = "01234567"
	m := uint32(mode.Perm())
	return "0" + string(digits[m>>6&7]) + string(digits[m>>3&7]) + string(digits[m&7])
}

// TestModeReason pins the rule untrustedConfig applies (#2709): a file the
// reader doesn't own, whatever its mode, and one others can write to,
// aren't read, each with what to do. #2709 review round 6, 1: nor is one a
// group can write to, unless that is the reader's own primary group and a
// group of theirs alone, as umask 002 under user private groups makes a
// user's own file, 0664. It was skipped whatever the group.
func TestModeReason(t *testing.T) {
	const uid, upg, staff = 1000, 1000, 20
	own := identity{uid: uid, gid: upg, ownGroup: func(u, g int) bool { return u == uid && g == upg }}
	shared := identity{uid: uid, gid: staff, ownGroup: func(int, int) bool { return false }}

	assert.Empty(t, modeReason(0o644, uid, staff, shared))
	assert.Empty(t, modeReason(0o600, 0, 0, identity{ownGroup: own.ownGroup}))
	assert.Equal(t, "it is owned by uid 1001, not by you (uid 1000): move its settings to ~/.cargoship.yaml if you trust them",
		modeReason(0o600, 1001, upg, own))
	assert.Contains(t, modeReason(0o600, 0, 0, own), "owned by uid 0", "root's file, read by another user")

	// A group of the reader's own can write to it: read.
	assert.Empty(t, modeReason(0o664, uid, upg, own), "0664 with the user's own group")
	assert.Empty(t, modeReason(0o620, uid, upg, own))
	// Another group, or the reader's primary group shared with others.
	assert.Equal(t, "its group, gid 20, which isn't a group of yours alone, can write to it (mode 0664), so none of "+
		"its settings apply: run chmod g-w on it to have it read", modeReason(0o664, uid, staff, own))
	assert.Contains(t, modeReason(0o664, uid, staff, shared), "gid 20", "macOS's staff, every user's group")
	// Others can write to it: never read, nor on a mount that shows 0777.
	for _, perm := range []os.FileMode{0o666, 0o602, 0o777} {
		assert.Equal(t, "others can write to it (mode "+octal(perm)+"), as every file on a FAT, exFAT or SMB mount "+
			"shows, so none of its settings apply: run chmod o-w on it to have it read, or move its settings to "+
			"~/.cargoship.yaml", modeReason(perm, uid, upg, own))
	}
}

// TestLoadConfigFile_AFileItsOwnGroupCanWrite pins #2709 review round 6, 1
// through the search: a 0664 ./.cargoship.yaml whose group is the user's
// own is read, its security.require_encryption with it; one whose group is
// another is skipped, and none of its settings apply.
func TestLoadConfigFile_AFileItsOwnGroupCanWrite(t *testing.T) {
	_, cwd := isolate(t)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte("security:\n  require_encryption: true\n"), 0o600))
	require.NoError(t, os.Chmod(p, 0o664))
	info, err := os.Stat(p)
	require.NoError(t, err)
	gid := int(info.Sys().(*syscall.Stat_t).Gid)
	search := func(ownGroup bool) cwdSearch {
		s := theCwdSearch()
		id := identity{uid: os.Geteuid(), gid: gid, ownGroup: func(int, int) bool { return ownGroup }}
		s.untrusted = func(_ *os.File, info os.FileInfo) string { return untrustedFor(info, id) }
		return s
	}

	cf, w, err := findConfigFile("", search(true), true)
	require.NoError(t, err)
	require.NotNil(t, cf, "the user's own 0664 file is skipped: %s", w)
	assert.Empty(t, w)
	s, err := cf.Settings()
	require.NoError(t, err)
	assert.True(t, s.RequireEncryption)

	cf, w, err = findConfigFile("", search(false), true)
	require.NoError(t, err)
	assert.Nil(t, cf, "a file another group can write to is read")
	assert.Contains(t, w, "its group, gid "+strconv.Itoa(gid)+", which isn't a group of yours alone")
}

// TestResolveConfigFile_AWorkingDirectoryItCantSearch pins #2709 review
// round 6, 3: in a working directory the user can't search (no x bit), the
// Lstat of each candidate fails, and each counted as a file found and
// skipped, so every command there warned twice, "skipping …: CargoShip
// can't check its owner". Nothing can be read there, as v0.54.0's
// fileExists had it: no file is found, and nothing is said.
func TestResolveConfigFile_AWorkingDirectoryItCantSearch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches any directory")
	}
	_, cwd := isolate(t)
	touch(t, filepath.Join(cwd, ".cargoship.yaml"))
	require.NoError(t, os.Chmod(cwd, 0o600))
	t.Cleanup(func() { _ = os.Chmod(cwd, 0o700) })
	_, err := os.Lstat(".cargoship.yaml")
	require.ErrorIs(t, err, os.ErrPermission, "the directory can't be searched")

	got, w, err := ResolveConfigFile("")
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, w, "a warning for a directory that can't be searched")
	cf, w, err := LoadConfigFile("")
	require.NoError(t, err)
	assert.Nil(t, cf)
	assert.Empty(t, w)
}

// TestResolveConfigFile_SaysOfAnotherFormatWhenItSkips pins #2709 review
// round 6, 4: once a working-directory candidate was skipped, the search
// returned with the skip, and never looked for a config of another format,
// so a ~/.cargoship.toml was ignored without the warning it gets when no
// YAML config is there. It gets it beside the skip now.
func TestResolveConfigFile_SaysOfAnotherFormatWhenItSkips(t *testing.T) {
	home, cwd := isolate(t)
	p := filepath.Join(cwd, ".cargoship.yaml")
	touch(t, p)
	require.NoError(t, os.Chmod(p, 0o666))
	toml := filepath.Join(home, ".cargoship.toml")
	touch(t, toml)

	got, w, err := ResolveConfigFile("")
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Contains(t, w, "skipping ")
	assert.Contains(t, w, "ignoring "+toml+": CargoShip reads YAML config only")
	cf, w, err := LoadConfigFile("")
	require.NoError(t, err)
	assert.Nil(t, cf)
	assert.Contains(t, w, "ignoring "+toml)
}
