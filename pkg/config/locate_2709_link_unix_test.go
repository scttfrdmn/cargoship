//go:build unix

package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfigFile_ALinkInTheWorkingDirectory pins the #2709 review: the
// search checked the owner and mode of the file it opened, so a
// ./.cargoship.yaml someone else put there as a symbolic link, or a hard
// link, to a file of yours passed, and setup and config --edit then wrote
// through it. A symbolic link is followed now only when you own it, a file
// with more than one hard link is skipped, and neither writer writes a link
// in the working directory.
func TestLoadConfigFile_ALinkInTheWorkingDirectory(t *testing.T) {
	// victim is a file of the user's own, outside the search, that a link
	// in the working directory points to.
	victim := func(t *testing.T, home string) string {
		t.Helper()
		p := filepath.Join(home, "victim.yaml")
		plantConfig(t, p, checkedConfig, 0o600)
		return p
	}

	// The link is the test's own, so the search is run as if by another
	// user, to whom the link is someone else's and the file it links to
	// passes as theirs: only the user the test runs as can create a link.
	t.Run("a symbolic link someone else owns is skipped", func(t *testing.T) {
		home, cwd := isolate(t)
		target := victim(t, home)
		require.NoError(t, os.Symlink(target, filepath.Join(cwd, cwdConfigSuffix)))
		s := theCwdSearch()
		s.linkReason = func(_ string, link os.FileInfo) string {
			owner := int(link.Sys().(*syscall.Stat_t).Uid)
			return linkOwnerReason(owner, identity{uid: owner + 1})
		}

		for _, read := range []bool{true, false} {
			cf, w, err := findConfigFile("", s, read)
			require.NoError(t, err)
			assert.Nil(t, cf, "the file the link points to was read")
			for _, want := range []string{"skipping ", "it is a symbolic link owned by uid ", ", not by you (uid ",
				"and may link to one of your files: remove it, or make the link yourself"} {
				assert.Contains(t, w, want)
			}
		}
	})

	t.Run("a file with another hard link is skipped", func(t *testing.T) {
		home, cwd := isolate(t)
		target := victim(t, home)
		if err := os.Link(target, filepath.Join(cwd, cwdConfigSuffix)); err != nil {
			t.Skipf("hard links unavailable here: %v", err)
		}

		cf, w, err := LoadConfigFile("")
		require.NoError(t, err)
		assert.Nil(t, cf, "a file of yours, linked into the working directory, was read")
		assert.Contains(t, w, "it has 2 hard links, and may be one of your files, linked there by someone else")
		got, err := WriteTarget("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".cargoship.yaml"), got, "setup and config --edit write the linked file")
	})

	t.Run("a symbolic link of yours is read, and not written through", func(t *testing.T) {
		home, cwd := isolate(t)
		target := victim(t, home)
		require.NoError(t, os.Symlink(target, filepath.Join(cwd, cwdConfigSuffix)))

		cf, w, err := LoadConfigFile("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Empty(t, w)
		require.NoError(t, cf.Err)
		assert.Equal(t, checkedConfig, string(cf.Data))

		_, err = WriteTarget("")
		require.Error(t, err, "config --edit opens the link")
		assert.ErrorIs(t, err, ErrLinkedConfig)
		assert.Contains(t, err.Error(), "is a symbolic link")
		_, _, err = LoadWriteTarget("")
		require.Error(t, err, "setup writes through the link")
		assert.ErrorIs(t, err, ErrLinkedConfig)
		assert.Contains(t, err.Error(), "is a symbolic link")
		_, err = cf.WriteKeys(map[string]string{"aws.profile": "work"}, "")
		require.Error(t, err, "the writer writes through the link")
		assert.ErrorIs(t, err, ErrLinkedConfig)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, checkedConfig, string(data), "the file the link points to was written")
	})
}

// TestLinkOwnerReason pins the rule linkReason applies (#2709 review): a
// symbolic link in the working directory is followed only when the user
// CargoShip runs as owns the link itself.
func TestLinkOwnerReason(t *testing.T) {
	as := func(uid int) identity { return identity{uid: uid} }
	assert.Empty(t, linkOwnerReason(501, as(501)))
	assert.Empty(t, linkOwnerReason(0, as(0)))
	assert.Equal(t, "it is a symbolic link owned by uid 502, not by you (uid 501), and may link to one of your "+
		"files: remove it, or make the link yourself if you trust the file it links to", linkOwnerReason(502, as(501)))
	assert.Contains(t, linkOwnerReason(0, as(501)), "owned by uid 0", "root's link, followed by another user")
}

// TestWriteKeys_NotThroughALinkPutInTheWorkingDirectoryAfterTheRead pins
// the #2709 review for the write: a file setup read in the working
// directory, and a link put in its place by the time it writes, with the
// same bytes, is refused, and the file the link points to is left as it
// was.
func TestWriteKeys_NotThroughALinkPutInTheWorkingDirectoryAfterTheRead(t *testing.T) {
	home, cwd := isolate(t)
	p := filepath.Join(cwd, cwdConfigSuffix)
	plantConfig(t, p, checkedConfig, 0o600)
	path, cf, err := LoadWriteTarget("")
	require.NoError(t, err)
	require.NotNil(t, cf)
	require.Equal(t, filepath.Join(".", cwdConfigSuffix), path)

	target := filepath.Join(home, "victim.yaml")
	plantConfig(t, target, checkedConfig, 0o600)
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink(target, p))
	_, err = cf.WriteKeys(map[string]string{"aws.profile": "work"}, "")
	assert.ErrorIs(t, err, ErrLinkedConfig)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, checkedConfig, string(data), "the file the link points to was written")
}

// TestConfigEdit_RefusesALinkPutInTheWorkingDirectory pins #2709 review
// round 6, 2: once the editor exits, config --edit of ./.cargoship.yaml
// checks again that it isn't a link (refuseCwdLink), and writes nothing
// into the file a link put there since links to.
func TestConfigEdit_RefusesALinkPutInTheWorkingDirectory(t *testing.T) {
	const original = "aws:\n  region: us-west-2\n"
	_, cwd := isolate(t)
	editCopiesIn(t, t.TempDir())
	t.Cleanup(UnpinConfigFile)
	require.NoError(t, os.Chmod(cwd, 0o777)) // others can change it: a private copy (sharedDir)
	t.Cleanup(func() { _ = os.Chmod(cwd, 0o700) })
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(original), 0o600))
	victim := filepath.Join(t.TempDir(), "victim.yaml")
	require.NoError(t, os.WriteFile(victim, []byte(original), 0o600))

	e, err := StartConfigEdit("", "")
	require.NoError(t, err)
	require.False(t, e.Created)
	require.True(t, e.Private)
	require.NoError(t, os.WriteFile(e.Edited, []byte("aws:\n  region: ap-south-1\n"), 0o600))
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink(victim, p))

	_, err = e.Finish(time.Minute)
	require.ErrorIs(t, err, ErrLinkedConfig)
	assert.Contains(t, err.Error(), "; your edit is kept at "+e.Edited)
	got, rerr := os.ReadFile(victim)
	require.NoError(t, rerr)
	assert.Equal(t, original, string(got), "the edit was written into the file the link links to")
}

// TestStartConfigEdit_AFileItCantRead pins #2709 review round 6, 2: a file
// config --edit can't read isn't edited, as the editor would have opened a
// copy of nothing.
func TestStartConfigEdit_AFileItCantRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of mode 0000")
	}
	isolate(t)
	editCopiesIn(t, t.TempDir())
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(t.TempDir(), "edited.yaml")
	require.NoError(t, os.WriteFile(p, []byte("aws:\n  region: us-west-2\n"), 0o600))
	require.NoError(t, os.Chmod(p, 0))
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

	_, err := StartConfigEdit(p, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read "+p)
	assert.ErrorIs(t, err, os.ErrPermission)
}

// TestUserPrivateGroup pins #2709 review round 6, 1's group check against
// the user database: the user's primary group is their own when it is named
// as they are, and no other group, or user the database doesn't know, is.
func TestUserPrivateGroup(t *testing.T) {
	u, err := user.Current()
	require.NoError(t, err)
	uid, err := strconv.Atoi(u.Uid)
	require.NoError(t, err)
	gid, err := strconv.Atoi(u.Gid)
	require.NoError(t, err)
	want := gid == uid && uid != 0 // #2709 review round 7, 3
	if g, err := user.LookupGroupId(u.Gid); err == nil && g.Name == u.Username {
		want = true
	}
	assert.Equal(t, want, userPrivateGroup(uid, gid) == "", "the user's primary group, %s", u.Gid)
	other := gid + 1
	if other == uid {
		other++
	}
	assert.NotEmpty(t, userPrivateGroup(uid, other), "a group other than the user's primary one")
	assert.NotEmpty(t, userPrivateGroup(2147480000, gid), "a user the database doesn't know")
}

// TestWriteFileAtomic_KeepsTheOwnerOfTheFileItReplaces pins #2709 review
// round 7, 2: the file renamed into place was the writer's, so sudo
// cargoship setup gave the user's ./.cargoship.yaml to root, and every
// later run without sudo skipped it. Run as root, the file gets the owner
// and group of the one it replaces, before the rename, and its mode; run as
// anyone else, or for a new file, nothing is chowned; a chown that fails
// fails the write, leaving the file as it was.
func TestWriteFileAtomic_KeepsTheOwnerOfTheFileItReplaces(t *testing.T) {
	type chowned struct {
		name     string
		uid, gid int
	}
	p := filepath.Join(t.TempDir(), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte("aws:\n  region: us-west-2\n"), 0o600))
	prior, err := os.Stat(p)
	require.NoError(t, err)
	st := prior.Sys().(*syscall.Stat_t)
	record := func(got *[]chowned) func(string, int, int) error {
		return func(name string, uid, gid int) error {
			_, err := os.Stat(name)
			require.NoError(t, err, "chowned %s, which isn't there", name)
			*got = append(*got, chowned{name, uid, gid})
			return nil
		}
	}

	var got []chowned
	require.NoError(t, writeFileAtomicAs(p, []byte("aws:\n  region: ap-south-1\n"), 0o640, prior, 0, record(&got)))
	require.Len(t, got, 1, "run as root, the file renamed into place isn't given the old one's owner")
	assert.Equal(t, filepath.Dir(p), filepath.Dir(got[0].name))
	assert.NotEqual(t, p, got[0].name, "chowned the file at the path, not the temporary file before the rename")
	assert.Equal(t, int(st.Uid), got[0].uid)
	assert.Equal(t, int(st.Gid), got[0].gid)
	info, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	got = nil
	require.NoError(t, writeFileAtomicAs(p, []byte("a: 1\n"), 0o600, prior, 1000, record(&got)))
	require.NoError(t, writeFileAtomicAs(p+".new", []byte("a: 1\n"), 0o600, nil, 0, record(&got)))
	assert.Empty(t, got, "chowned as a user that isn't root, or for a file that replaces none")

	before, err := os.ReadFile(p)
	require.NoError(t, err)
	err = writeFileAtomicAs(p, []byte("b: 2\n"), 0o600, prior, 0, func(string, int, int) error {
		return os.ErrPermission
	})
	require.ErrorIs(t, err, os.ErrPermission)
	assert.Contains(t, err.Error(), "give it the owner, uid ")
	after, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a write whose chown failed replaced the file")
	left, err := filepath.Glob(filepath.Join(filepath.Dir(p), ".*.tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, left, "the temporary file was left behind")
}

// TestConfigEdit_SaysOfALinkPutWhereItEditedInPlace pins #2709 review round
// 7, 1. A ./.cargoship.yaml in a directory only you can change is edited in
// place. If it is a link once the editor returns, the editor's save may have
// gone into the file it links to, and the command says so, loudly.
func TestConfigEdit_SaysOfALinkPutWhereItEditedInPlace(t *testing.T) {
	_, cwd := isolate(t)
	editCopiesIn(t, t.TempDir())
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte("aws:\n  region: us-west-2\n"), 0o600))
	victim := filepath.Join(t.TempDir(), "victim.yaml")
	require.NoError(t, os.WriteFile(victim, []byte("aws:\n  region: us-west-2\n"), 0o600))

	e, err := StartConfigEdit("", "")
	require.NoError(t, err)
	require.False(t, e.Private, "a private copy of a file in a directory only you can change")
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink(victim, p))

	_, err = e.Finish(time.Minute)
	require.ErrorIs(t, err, ErrLinkedConfig)
	assert.Contains(t, err.Error(), "became a link while you edited it, so your editor may have saved into the file it links to")
}

// TestSharedDirFor pins #2709 review round 7, 1: config --edit edits a
// private copy only where a user other than you, and root, can add, rename
// or remove the entries of the file's directory. That is the case when
// others can write to it, a group that isn't yours can, or another user
// owns it, unless it is sticky.
func TestSharedDirFor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns the directories it makes")
	}
	mine := func(gid int) identity {
		return identity{uid: os.Geteuid(), gid: gid, privateGroup: func(int, int) string { return "" }}
	}
	for _, tc := range []struct {
		name string
		mode os.FileMode
		id   func(gid int) identity
		want bool
	}{
		{name: "yours alone", mode: 0o700, id: mine},
		{name: "others can write to it", mode: 0o777, id: mine, want: true},
		{name: "sticky, as /tmp is", mode: 0o777 | os.ModeSticky, id: mine},
		{name: "your own group can write to it", mode: 0o770, id: mine},
		{name: "another group can write to it", mode: 0o770, id: func(gid int) identity {
			id := mine(gid)
			id.privateGroup = func(int, int) string { return "it is staff, which others may be in" }
			return id
		}, want: true},
		{name: "another user's, which they can write to", mode: 0o755, id: func(gid int) identity {
			id := mine(gid)
			id.uid++
			return id
		}, want: true},
		{name: "another user's, which no one can write to", mode: 0o555, id: func(gid int) identity {
			id := mine(gid)
			id.uid++
			return id
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, tc.mode))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			info, err := os.Stat(dir)
			require.NoError(t, err)
			gid := int(info.Sys().(*syscall.Stat_t).Gid) // a new directory's group is its parent's, on BSD
			assert.Equal(t, tc.want, sharedDirFor(dir, tc.id(gid)))
		})
	}
	assert.True(t, sharedDirFor(filepath.Join(t.TempDir(), "missing"), mine(os.Getegid())),
		"a directory it can't stat")
}
