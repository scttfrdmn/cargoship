//go:build unix

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDirModeReason pins #2765: config --edit refuses a config file in a
// directory someone other than the user, or root, can create entries in:
// one another user owns, one others can write to, sticky or not, and one a
// group can write to that isn't the user's own private group.
func TestDirModeReason(t *testing.T) {
	const uid, upg, staff = 1000, 1000, 20
	id := identity{uid: uid, gid: upg,
		privateGroup: func(_, g int) string {
			if g == upg {
				return ""
			}
			return "it is staff, not a group named as you (alice) are, so others may be in it"
		},
		loginGroup: func(int) (int, error) { return upg, nil },
	}
	sudo := id
	sudo.uid, sudo.gid, sudo.sudoUID, sudo.sudoGID = 0, 0, uid, upg
	for _, tc := range []struct {
		name         string
		mode         os.FileMode
		owner, group int
		id           identity
		want         string // a part of the reason, "" for none
	}{
		{name: "yours", mode: 0o700, owner: uid, group: upg, id: id},
		{name: "root's", mode: 0o755, owner: 0, group: 0, id: id},
		{name: "another user's", mode: 0o755, owner: 1001, group: 1001, id: id, want: "owned by uid 1001, not by you"},
		{name: "others can write", mode: 0o777, owner: uid, group: upg, id: id,
			want: "others can create entries in it (mode 0777)"},
		{name: "sticky, as /tmp is", mode: os.ModeSticky | 0o777, owner: 0, group: 0, id: id,
			want: "(mode 0777, sticky, which stops others removing an entry, not making one)"},
		{name: "your private group", mode: 0o770, owner: uid, group: upg, id: id},
		{name: "a shared group", mode: 0o775, owner: uid, group: staff, id: id,
			want: "its group, gid 20, can create entries in it (mode 0775), and that isn't your primary group"},
		{name: "a shared group of root's", mode: 0o775, owner: 0, group: staff, id: id,
			want: "its group, gid 20, can create entries in it"},
		{name: "yours, under sudo", mode: 0o755, owner: uid, group: upg, id: sudo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := dirModeReason(tc.mode, tc.owner, tc.group, tc.id)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

// TestStartConfigEdit_RefusesASharedDirectory pins #2765: config --edit ran
// the editor on a config file in a directory others can create entries in,
// where a link made at the file while the editor ran, as vim's save leaves
// the path empty for a moment, sent its save into another file of the
// user's. It refuses now, before it creates the file or the editor runs,
// and names a way through that doesn't race.
func TestStartConfigEdit_RefusesASharedDirectory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   os.FileMode
		exists bool
	}{
		{name: "others can write", mode: 0o777, exists: true},
		{name: "sticky, as /tmp is", mode: os.ModeSticky | 0o777, exists: true},
		{name: "a new file", mode: 0o777},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "cargoship.yaml")
			if tc.exists {
				require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
			}
			require.NoError(t, os.Chmod(dir, tc.mode))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			e, err := StartConfigEdit(path, "# example\n")
			require.Error(t, err)
			assert.Nil(t, e)
			assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
			assert.ErrorContains(t, err, "others can create entries in it")
			assert.ErrorContains(t, err, "Move the file to a directory only you can write to")
			assert.ErrorContains(t, err, "open it in your editor yourself")
			if !tc.exists {
				_, serr := os.Lstat(path)
				assert.True(t, errors.Is(serr, os.ErrNotExist), "nothing is created: %v", serr)
			}
		})
	}

	t.Run("a directory only you can write to", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		path := filepath.Join(dir, "cargoship.yaml")
		require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
		e, err := StartConfigEdit(path, "")
		require.NoError(t, err)
		assert.Equal(t, path, e.Path)
	})
}
