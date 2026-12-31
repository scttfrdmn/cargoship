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
		// #2709 review round 10, 2: setup and config --edit write neither
		// it nor a new ~/.cargoship.yaml in its place.
		_, err = WriteTarget("")
		require.ErrorIs(t, err, ErrSkippedConfig, "setup and config --edit write another file")
		got, err := WriteTarget(filepath.Join(home, ".cargoship.yaml"))
		require.NoError(t, err, "the home file, named")
		assert.Equal(t, filepath.Join(home, ".cargoship.yaml"), got)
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
	// #2709 review rounds 7 and 8, 3: the user database's answer, as
	// user.Current found the user; the number only without a group.
	want := gid == uid && uid != 0
	if g, err := user.LookupGroupId(u.Gid); err == nil {
		want = g.Name == u.Username && otherInGroup(gid, u.Username, os.ReadFile) == "" // round 11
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
// and group of the one it replaces, before the rename, and its mode. Run as
// anyone else, for a new file, or over a file root owns, nothing is chowned.
//
// Round 8, 2: a chown the filesystem refuses (EPERM or ENOTSUP, as FAT,
// exFAT and root_squash NFS refuse root's) failed the write. The file is
// written root's now, with a warning that says so and gives the chown that
// gives it back. Any other chown failure fails the write, leaving the file.
func TestWriteFileAtomic_KeepsTheOwnerOfTheFileItReplaces(t *testing.T) {
	type chowned struct {
		name     string
		uid, gid int
	}
	p := filepath.Join(t.TempDir(), ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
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
	w, err := writeFileAtomicAs(p, []byte(floored("aws:\n  region: ap-south-1\n")), 0o640, prior, 0, record(&got))
	require.NoError(t, err)
	assert.Empty(t, w)
	require.Len(t, got, 1, "run as root, the file renamed into place isn't given the old one's owner")
	assert.Equal(t, filepath.Dir(p), filepath.Dir(got[0].name))
	assert.NotEqual(t, p, got[0].name, "chowned the file at the path, not the temporary file before the rename")
	assert.Equal(t, int(st.Uid), got[0].uid)
	assert.Equal(t, int(st.Gid), got[0].gid)
	info, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	got = nil
	_, err = writeFileAtomicAs(p, []byte("a: 1\n"), 0o600, prior, 1000, record(&got))
	require.NoError(t, err)
	_, err = writeFileAtomicAs(p+".new", []byte("a: 1\n"), 0o600, nil, 0, record(&got))
	require.NoError(t, err)
	_, err = writeFileAtomicAs(p, []byte("a: 1\n"), 0o600, rootsFile{prior}, 0, record(&got))
	require.NoError(t, err)
	assert.Empty(t, got, "chowned as a user that isn't root, for a file that replaces none, or over root's own")

	for _, refused := range []error{syscall.EPERM, syscall.ENOTSUP} {
		w, err := writeFileAtomicAs(p, []byte("b: 2\n"), 0o600, prior, 0, func(name string, _, _ int) error {
			return &os.PathError{Op: "lchown", Path: name, Err: refused}
		})
		require.NoError(t, err, "a chown the filesystem refuses failed the write")
		assert.Contains(t, w, p+" is owned by root now")
		assert.Contains(t, w, "a run without sudo skips it")
		assert.Contains(t, w, "run sudo chown "+strconv.Itoa(int(st.Uid))+":"+strconv.Itoa(int(st.Gid))+" "+p)
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, "b: 2\n", string(data))
	}

	before, err := os.ReadFile(p)
	require.NoError(t, err)
	_, err = writeFileAtomicAs(p, []byte("c: 3\n"), 0o600, prior, 0, func(string, int, int) error {
		return syscall.EIO
	})
	require.ErrorIs(t, err, syscall.EIO)
	assert.Contains(t, err.Error(), "give it the owner, uid ")
	after, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a write whose chown failed replaced the file")
	left, err := filepath.Glob(filepath.Join(filepath.Dir(p), ".*.tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, left, "the temporary file was left behind")
}

// rootsFile is an os.FileInfo of a file root owns.
type rootsFile struct{ os.FileInfo }

// Sys is the file's stat, root's.
func (rootsFile) Sys() any { return &syscall.Stat_t{} }

// TestConfigEdit_SaysOfALinkPutWhereItEditedInPlace pins #2709 review rounds
// 7 and 8, 1: config --edit's editor edits ./.cargoship.yaml itself, so if
// it is a link once the editor returns, the editor's save may have gone
// into the file it links to, and the command says so, loudly.
func TestConfigEdit_SaysOfALinkPutWhereItEditedInPlace(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(victim, p string) error
		want string
	}{
		{name: "a symbolic link", link: os.Symlink, want: "is a symbolic link"},
		{name: "a hard link", link: os.Link, want: "hard links"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cwd := isolate(t)
			t.Cleanup(UnpinConfigFile)
			p := filepath.Join(cwd, ".cargoship.yaml")
			require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
			victim := filepath.Join(t.TempDir(), "victim.yaml")
			require.NoError(t, os.WriteFile(victim, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))

			e, err := StartConfigEdit("", "")
			require.NoError(t, err)
			require.NoError(t, os.Remove(p))
			require.NoError(t, tc.link(victim, p))

			_, err = e.Finish(time.Minute)
			require.ErrorIs(t, err, ErrLinkedConfig)
			assert.Contains(t, err.Error(), "became a link while you edited it, so your editor may have saved into the "+
				"file it links to")
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	// Elsewhere, a symbolic link where there was none.
	home, _ := isolate(t)
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(home, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
	victim := filepath.Join(t.TempDir(), "victim.yaml")
	require.NoError(t, os.WriteFile(victim, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
	e, err := StartConfigEdit("", "")
	require.NoError(t, err)
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink(victim, p))
	_, err = e.Finish(time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), p+" became a symbolic link while you edited it")
}

// TestConfigEdit_SaysWhenCommandsWillSkipTheSave pins #2709 review round 9,
// 3: config --edit checked what the editor saved with CheckConfigFile, which
// reads the path as named, without the working directory's checks. So a
// ./.cargoship.yaml the editor saved where others, or a group not the
// user's own, can write to it was "saved and validated", and every command
// run there then skipped it. Now the edit fails, saying why, and what to
// run, as the search says it.
func TestConfigEdit_SaysWhenCommandsWillSkipTheSave(t *testing.T) {
	_, cwd := isolate(t)
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
	e, err := StartConfigEdit("", "")
	require.NoError(t, err)

	// The editor saves it so that others can write to it.
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: eu-west-1\n")), 0o600))
	require.NoError(t, os.Chmod(p, 0o646))
	_, err = e.Finish(time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), e.Path+" was saved, but commands run in this directory will skip it: others "+
		"can write to it (mode 0646)")
	assert.Contains(t, err.Error(), "run chmod o-w ./.cargoship.yaml to have it read")

	// Its group can write to it: as the search judges the group.
	require.NoError(t, os.Chmod(p, 0o664))
	_, why, found := theCwdSearch().candidate(e.Path, false)
	require.True(t, found)
	_, err = e.Finish(time.Minute)
	if why == "" {
		assert.NoError(t, err, "the user's own private group")
	} else {
		require.Error(t, err)
		assert.Contains(t, err.Error(), why)
	}

	// As the search reads it: saved and checked.
	require.NoError(t, os.Chmod(p, 0o600))
	_, err = e.Finish(time.Minute)
	assert.NoError(t, err)
}

// ownedFile is a file's Lstat, of which Sys says uid and gid own it.
type ownedFile struct {
	os.FileInfo
	uid, gid uint32
}

// Sys is the file's stat.
func (f ownedFile) Sys() any { return &syscall.Stat_t{Uid: f.uid, Gid: f.gid} }

// TestRootTookReason pins #2709 review round 9, 3, under sudo: an editor
// that saves a new file and renames it over the old leaves the user's
// ./.cargoship.yaml root's, and a run without sudo then skips it. The edit
// says so, with the chown that gives it back.
func TestRootTookReason(t *testing.T) {
	users, roots := ownedFile{uid: 1000, gid: 1001}, ownedFile{}
	assert.Equal(t, "your editor left it owned by root, not by uid 1000, as it was, so a run without sudo skips it; "+
		"run sudo chown 1000:1001 .cargoship.yaml to give it back", rootTookReason(".cargoship.yaml", users, roots, 0))
	assert.Empty(t, rootTookReason(".cargoship.yaml", users, roots, 1000), "not root")
	assert.Empty(t, rootTookReason(".cargoship.yaml", users, users, 0), "still the user's")
	assert.Empty(t, rootTookReason(".cargoship.yaml", roots, roots, 0), "root's before")
}

// TestStartConfigEdit_ADanglingLinkAtFile pins #2709 review round 10, 1:
// os.WriteFile followed a link at the path config --edit creates, so a
// dangling one at --file had the example written where it points. Nothing
// is created through it now.
func TestStartConfigEdit_ADanglingLinkAtFile(t *testing.T) {
	isolate(t)
	t.Cleanup(UnpinConfigFile)
	dir := t.TempDir()
	target, link := filepath.Join(dir, "elsewhere.yaml"), filepath.Join(dir, "c.yaml")
	require.NoError(t, os.Symlink(target, link))
	_, err := StartConfigEdit(link, "# example\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), link+" is a symbolic link to a file that isn't there, so it was left unchanged")
	_, err = os.Lstat(target)
	assert.True(t, os.IsNotExist(err), "nothing is written where it links: %v", err)
}

// TestSkippedCwdConfig pins #2709 review round 10, 2: when the search
// skipped a config file in the working directory, and found none before it,
// setup and config --edit dropped the warning and wrote a new
// ~/.cargoship.yaml, which every later search finds first. They refuse now,
// naming the file and why. Named, the home file is written.
func TestSkippedCwdConfig(t *testing.T) {
	t.Run("a link someone else owns", func(t *testing.T) {
		home, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		target := filepath.Join(home, "victim.yaml")
		require.NoError(t, os.WriteFile(target, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(cwd, ".cargoship.yaml")))
		planted := theCwdSearch()
		planted.linkReason = func(string, os.FileInfo) string { return linkOwnerReason(1001, identity{uid: 1000}) }

		err := skippedCwdConfig(planted)
		require.ErrorIs(t, err, ErrSkippedConfig)
		assert.Contains(t, err.Error(), "skipping "+filepath.Join(cwd, ".cargoship.yaml")+": ")
		assert.Contains(t, err.Error(), "owned by uid 1001")
		assert.Contains(t, err.Error(), "name the file to write with --output (setup) or --file (config --edit)")
		assert.NoError(t, skippedCwdConfig(theCwdSearch()), "the user's own link isn't skipped")
	})

	t.Run("a file others can write to", func(t *testing.T) {
		home, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		p := filepath.Join(cwd, ".cargoship.yaml")
		require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
		require.NoError(t, os.Chmod(p, 0o666))
		homeFile := filepath.Join(home, ".cargoship.yaml")

		_, _, err := LoadWriteTarget("")
		require.ErrorIs(t, err, ErrSkippedConfig)
		assert.Contains(t, err.Error(), "(mode 0666)")
		_, err = WriteTarget("")
		require.ErrorIs(t, err, ErrSkippedConfig)
		_, err = StartConfigEdit("", "# example\n")
		require.ErrorIs(t, err, ErrSkippedConfig)
		_, err = os.Stat(homeFile)
		assert.True(t, os.IsNotExist(err), "a home file was created: %v", err)

		got, cf, err := LoadWriteTarget(homeFile)
		require.NoError(t, err, "the home file, named")
		assert.Equal(t, homeFile, got)
		assert.Nil(t, cf)

		require.NoError(t, os.Chmod(p, 0o600))
		got, _, err = LoadWriteTarget("")
		require.NoError(t, err, "the file, once only you can write to it")
		assert.Equal(t, filepath.Join(".", ".cargoship.yaml"), got)
	})
}
