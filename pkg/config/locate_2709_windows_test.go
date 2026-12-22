//go:build windows

package config

import (
	"errors"
	"path/filepath"
	"testing"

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
