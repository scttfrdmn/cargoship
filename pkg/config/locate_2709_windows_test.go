//go:build windows

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// TestOwnerReason pins the rule untrustedConfig applies on Windows (#2709),
// as git for Windows has it for a repository: a file owned by the reader is
// read, and so is one owned by the Administrators group when the reader's
// token is an elevated member of it; one owned by anyone else isn't.
func TestOwnerReason(t *testing.T) {
	sid := func(kind windows.WELL_KNOWN_SID_TYPE) *windows.SID {
		t.Helper()
		s, err := windows.CreateWellKnownSid(kind)
		require.NoError(t, err)
		return s
	}
	user, system, admins := sid(windows.WinLocalServiceSid), sid(windows.WinLocalSystemSid), sid(windows.WinBuiltinAdministratorsSid)
	member := func(ok bool, err error) func(*windows.SID) (bool, error) {
		return func(*windows.SID) (bool, error) { return ok, err }
	}

	assert.Empty(t, ownerReason(user, user, member(false, nil)))
	assert.Empty(t, ownerReason(admins, user, member(true, nil)), "an elevated administrator's file")
	for name, isMember := range map[string]func(*windows.SID) (bool, error){
		"not a member": member(false, nil), "membership unknown": member(true, errors.New("denied")),
	} {
		assert.Contains(t, ownerReason(admins, user, isMember), "it is owned by ", name)
	}
	reason := ownerReason(system, user, member(true, nil))
	assert.Contains(t, reason, "it is owned by ")
	assert.Contains(t, reason, "not by you (")
	assert.Contains(t, reason, "move its settings to ~/.cargoship.yaml if you trust them")
}

// TestUntrustedConfig_AFileOfTheReaders pins that a config file the reader
// writes in the working directory is read on Windows (#2709).
func TestUntrustedConfig_AFileOfTheReaders(t *testing.T) {
	_, cwd := isolate(t)
	touch(t, filepath.Join(cwd, ".cargoship.yaml"))
	got, w, err := ResolveConfigFile("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(".", ".cargoship.yaml"), got)
	assert.Empty(t, w)
}

// TestLoadConfigFile_ALinkInTheWorkingDirectoryOnWindows pins the #2709
// review on Windows: a config file in the working directory with more than
// one hard link is skipped, as it may be another of the user's files,
// linked there by someone else; a symbolic link the user owns is read, and
// neither setup nor config --edit writes through it.
func TestLoadConfigFile_ALinkInTheWorkingDirectoryOnWindows(t *testing.T) {
	t.Run("a file with another hard link is skipped", func(t *testing.T) {
		home, cwd := isolate(t)
		target := filepath.Join(home, "victim.yaml")
		touch(t, target)
		if err := os.Link(target, filepath.Join(cwd, ".cargoship.yaml")); err != nil {
			t.Skipf("hard links unavailable here: %v", err)
		}
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Empty(t, got, "a file of yours, linked into the working directory, was read")
		assert.Contains(t, w, "it has 2 hard links")
	})

	t.Run("a symbolic link of yours is read, and not written through", func(t *testing.T) {
		home, cwd := isolate(t)
		target := filepath.Join(home, "victim.yaml")
		touch(t, target)
		if err := os.Symlink(target, filepath.Join(cwd, ".cargoship.yaml")); err != nil {
			t.Skipf("symbolic links unavailable here: %v", err)
		}
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(".", ".cargoship.yaml"), got)
		assert.Empty(t, w)
		_, err = WriteTarget("")
		assert.ErrorIs(t, err, ErrLinkedConfig)
	})
}

// TestRefuseCwdLink_CountsHardLinksOnWindows pins #2709 review round 9, 2:
// os.Lstat doesn't count hard links on Windows, so hardLinks was 1 always.
// setup and config --edit wrote through a hard-linked ./.cargoship.yaml,
// and config --edit didn't say of one made while the editor ran. They are
// counted on a handle now.
func TestRefuseCwdLink_CountsHardLinksOnWindows(t *testing.T) {
	_, cwd := isolate(t)
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
	info, err := os.Lstat(p)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), hardLinks(p, info))
	require.NoError(t, refuseCwdLink(p))

	e, err := StartConfigEdit("", "")
	require.NoError(t, err)
	victim := filepath.Join(t.TempDir(), "victim.yaml")
	require.NoError(t, os.WriteFile(victim, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
	require.NoError(t, os.Remove(p))
	if err := os.Link(victim, p); err != nil {
		t.Skipf("hard links unavailable here: %v", err)
	}
	info, err = os.Lstat(p)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), hardLinks(p, info))
	err = refuseCwdLink(p)
	require.ErrorIs(t, err, ErrLinkedConfig)
	assert.Contains(t, err.Error(), "has 2 hard links")

	_, err = e.Finish(time.Minute)
	require.ErrorIs(t, err, ErrLinkedConfig, "a hard link made while the editor ran")
	assert.Contains(t, err.Error(), "became a link while you edited it")
	assert.Equal(t, uint64(1), hardLinks(filepath.Join(cwd, "missing.yaml"), nil), "a file it can't open")
}
