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

// TestAncestorModeReason pins the #2791 review, round 3, finding 2: a
// directory above one config --edit judges is refused when others can
// write to it and it isn't sticky. A sticky one, as /tmp is, is fine, and
// its group bits and owner aren't judged: on macOS staff, every local
// user's primary group, can write to a volume mounted noowners.
func TestAncestorModeReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		want string // the reason, "" for none
	}{
		{name: "root's", mode: 0o755},
		{name: "others can write", mode: 0o777,
			want: "others can rename the entries of /shared, above it (mode 0777, not sticky)"},
		{name: "others can write, not read", mode: 0o733,
			want: "others can rename the entries of /shared, above it (mode 0733, not sticky)"},
		{name: "sticky, as /tmp is", mode: os.ModeSticky | 0o777},
		{name: "its group can write, as staff can a volume mounted noowners", mode: 0o775},
		{name: "its group can write, sticky", mode: os.ModeSticky | 0o775},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ancestorModeReason("/shared", tc.mode))
		})
	}
}

// TestStartConfigEdit_RefusesAnAncestorOthersCanRenameEntriesIn pins the
// #2791 review, round 3, finding 2: only the directories holding a link
// and the file were judged, not those above them. In
// /shared/mine/cargoship.yaml, /shared 0777 and not sticky, another user
// could run mv /shared/mine /shared/old, mkdir /shared/mine and
// ln -s ~/.bashrc /shared/mine/cargoship.yaml while the editor ran, and the
// save landed in ~/.bashrc. It is refused now, naming /shared, both when
// the file is there and when a link to it is, and opens when /shared is
// sticky, or when only its group can write to it.
func TestStartConfigEdit_RefusesAnAncestorOthersCanRenameEntriesIn(t *testing.T) {
	const body = "aws:\n  region: us-west-2\n" + FloorLine + "\n"
	layout := func(t *testing.T, mode os.FileMode) (shared, path string) {
		t.Helper()
		// Without links, as the refusal names it: a TMPDIR under /var is
		// under /private/var on macOS.
		base, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		shared = filepath.Join(base, "shared")
		mine := filepath.Join(shared, "mine")
		require.NoError(t, os.MkdirAll(mine, 0o700))
		require.NoError(t, os.Chmod(mine, 0o700))
		path = filepath.Join(mine, "cargoship.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		require.NoError(t, os.Chmod(shared, mode))
		t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })
		return shared, path
	}
	link := func(t *testing.T, to string) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		l := filepath.Join(dir, "cargoship.yaml")
		require.NoError(t, os.Symlink(to, l))
		return l
	}
	for _, viaLink := range []bool{false, true} {
		shared, path := layout(t, 0o777)
		named := path
		if viaLink {
			named = link(t, path)
		}
		e, err := StartConfigEdit(named, "")
		require.Error(t, err, "link %v", viaLink)
		assert.Nil(t, e)
		assert.True(t, errors.Is(err, ErrSharedConfigDir), "link %v: %v", viaLink, err)
		assert.ErrorContains(t, err, "others can rename the entries of "+shared+", above it (mode 0777, not sticky)",
			"link %v", viaLink)
		assert.ErrorContains(t, err, "put one of theirs in its place", "link %v", viaLink)

		require.NoError(t, os.Chmod(shared, os.ModeSticky|0o777))
		e, err = StartConfigEdit(named, "")
		require.NoError(t, err, "link %v: a sticky /shared is fine", viaLink)
		assert.Equal(t, named, e.Path, "link %v", viaLink)
	}

	t.Run("its group can write to it", func(t *testing.T) {
		// Yours, 0775, of the group the directory it is in gives it: staff
		// on macOS, every local user's primary group, which isn't judged.
		shared, path := layout(t, 0o775)
		e, err := StartConfigEdit(path, "")
		require.NoError(t, err, "an ancestor its group can write to isn't judged (%s)", shared)
		assert.Equal(t, path, e.Path)
	})

	t.Run("a link held under it", func(t *testing.T) {
		shared, path := layout(t, 0o777)
		require.NoError(t, os.Chmod(shared, os.ModeSticky|0o777))
		// The file is in a private directory; the link to it is in
		// /shared/mine, under a /shared others can rename entries in.
		target := filepath.Join(t.TempDir(), "cargoship.yaml")
		require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Symlink(target, path))
		_, err := StartConfigEdit(path, "")
		require.NoError(t, err, "a sticky /shared is fine")
		require.NoError(t, os.Chmod(shared, 0o777))
		_, err = StartConfigEdit(path, "")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
		assert.ErrorContains(t, err, "resolves through the link "+path)
		assert.ErrorContains(t, err, "others can rename the entries of "+shared+", above it")
	})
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
				require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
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
		require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
		e, err := StartConfigEdit(path, "")
		require.NoError(t, err)
		assert.Equal(t, path, e.Path)
	})
}

// TestStartConfigEdit_RefusesALinkIntoASharedDirectory pins the #2791
// review, round 1, finding 1: only the directory of the path named was
// judged, the link's own, while the editor saves where the link leads. A
// link in a directory only you can write to, to a file in /tmp, passed; a
// link made at that file while the editor ran sent its save into another
// file of yours. The directory of each link in the chain, and of the file
// it ends at, is judged now, and the first others can create entries in is
// named.
func TestStartConfigEdit_RefusesALinkIntoASharedDirectory(t *testing.T) {
	const body = "aws:\n  region: us-west-2\n" + FloorLine + "\n"
	private := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		return dir
	}
	shared := func(t *testing.T) string {
		t.Helper()
		// Without links, as the refusal names it: a TMPDIR under /var is
		// under /private/var on macOS.
		dir, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.Chmod(dir, os.ModeSticky|0o777))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		return dir
	}
	for _, tc := range []struct {
		name string
		// chain makes the links and the file, and returns the path named,
		// and the directory to be refused, or "" for none.
		chain func(t *testing.T) (path, refused string)
	}{
		{name: "a link into a shared directory", chain: func(t *testing.T) (string, string) {
			from, to := private(t), shared(t)
			target := filepath.Join(to, "cargoship.yaml")
			require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
			path := filepath.Join(from, "cargoship.yaml")
			require.NoError(t, os.Symlink(target, path))
			return path, to
		}},
		{name: "a relative link through another into a shared directory", chain: func(t *testing.T) (string, string) {
			from, between, to := private(t), private(t), shared(t)
			target := filepath.Join(to, "cargoship.yaml")
			require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
			require.NoError(t, os.Symlink(target, filepath.Join(between, "next.yaml")))
			rel, err := filepath.Rel(from, filepath.Join(between, "next.yaml"))
			require.NoError(t, err)
			path := filepath.Join(from, "cargoship.yaml")
			require.NoError(t, os.Symlink(rel, path))
			return path, to
		}},
		{name: "a link to a file not there yet, in a shared directory", chain: func(t *testing.T) (string, string) {
			from, to := private(t), shared(t)
			path := filepath.Join(from, "cargoship.yaml")
			require.NoError(t, os.Symlink(filepath.Join(to, "cargoship.yaml"), path))
			return path, to
		}},
		{name: "a link into a directory only you can write to", chain: func(t *testing.T) (string, string) {
			from, to := private(t), private(t)
			target := filepath.Join(to, "cargoship.yaml")
			require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
			path := filepath.Join(from, "cargoship.yaml")
			require.NoError(t, os.Symlink(target, path))
			return path, ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, refused := tc.chain(t)
			e, err := StartConfigEdit(path, "# example\n")
			if refused == "" {
				require.NoError(t, err)
				assert.Equal(t, path, e.Path)
				return
			}
			require.Error(t, err)
			assert.Nil(t, e)
			assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
			assert.ErrorContains(t, err, "which is in "+refused+", and others can create entries in it")
			assert.ErrorContains(t, err, path+" resolves to ")
		})
	}
}

// TestStartConfigEdit_ResolvesThePathAsTheKernelDoes pins the #2791 review,
// round 2: a link the path resolves through as a directory was followed
// unjudged (os.Stat), and a relative target's ".." taken lexically, so a
// link in a shared directory went unseen. The path is resolved component by
// component now, as the kernel resolves it: the directory holding each link
// it resolves through is judged, and the one the file ends in.
func TestStartConfigEdit_ResolvesThePathAsTheKernelDoes(t *testing.T) {
	const body = "aws:\n  region: us-west-2\n" + FloorLine + "\n"
	private := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		return dir
	}
	shared := func(t *testing.T) string {
		t.Helper()
		// Without links, as the refusal names it: a TMPDIR under /var is
		// under /private/var on macOS.
		dir, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.Chmod(dir, os.ModeSticky|0o777))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		return dir
	}

	t.Run("a link in a shared directory that a directory of the path leads through", func(t *testing.T) {
		home, tmp, back := private(t), shared(t), private(t)
		require.NoError(t, os.WriteFile(filepath.Join(back, "cargoship.yaml"), []byte(body), 0o600))
		require.NoError(t, os.Symlink(back, filepath.Join(tmp, "x")))
		require.NoError(t, os.Symlink(filepath.Join(tmp, "x"), filepath.Join(home, "cfg")))
		path := filepath.Join(home, "cfg", "cargoship.yaml")
		e, err := StartConfigEdit(path, "")
		require.Error(t, err, "%+v", e)
		assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
		assert.ErrorContains(t, err, path+" resolves through the link "+filepath.Join(tmp, "x")+", which is in "+tmp+
			", and others can create entries in it")
	})

	t.Run("a .. after a link, taken in the link's target", func(t *testing.T) {
		home, tmp := private(t), shared(t)
		d := filepath.Join(tmp, "d")
		require.NoError(t, os.Mkdir(d, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "cargoship.yaml"), []byte(body), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, "cargoship.yaml"), []byte(body), 0o600))
		require.NoError(t, os.Symlink(d, filepath.Join(home, "sub")))
		rel := "sub" + string(filepath.Separator) + ".." + string(filepath.Separator) + "cargoship.yaml"
		for _, path := range []string{filepath.Join(home, "sub") + string(filepath.Separator) + ".." +
			string(filepath.Separator) + "cargoship.yaml", rel} {
			if path == rel {
				t.Chdir(home)
			}
			e, err := StartConfigEdit(path, "")
			require.Error(t, err, "%s: the kernel opens %s: %+v", path, filepath.Join(tmp, "cargoship.yaml"), e)
			assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
			assert.ErrorContains(t, err, "which is in "+tmp+", and others can create entries in it")
		}
	})

	t.Run("a dotfiles link, both directories private", func(t *testing.T) {
		home := private(t)
		dotfiles := filepath.Join(home, "dotfiles")
		require.NoError(t, os.Mkdir(dotfiles, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dotfiles, "cargoship.yaml"), []byte(body), 0o600))
		path := filepath.Join(home, ".cargoship.yaml")
		require.NoError(t, os.Symlink(filepath.Join("dotfiles", "cargoship.yaml"), path))
		e, err := StartConfigEdit(path, "")
		require.NoError(t, err)
		assert.Equal(t, path, e.Path)
	})
}

// TestStartConfigEdit_SaysWhatItCantResolve pins the #2791 review, round
// 4, finding 1: a path config --edit couldn't resolve, for a reason that
// has nothing to do with who can write where, was refused as
// ErrSharedConfigDir, with its advice to move the file to a directory only
// you can write to. It names what it can't resolve, and why, now.
func TestStartConfigEdit_SaysWhatItCantResolve(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(base, "file.txt"), []byte("not a directory\n"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(base, "loop"), filepath.Join(base, "loop")))
	locked := filepath.Join(base, "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	for _, tc := range []struct {
		name, path, want string
	}{
		{name: "a file taken for a directory", path: filepath.Join(base, "file.txt", "cargoship.yaml"),
			want: "not a directory"},
		{name: "a loop of links", path: filepath.Join(base, "loop", "cargoship.yaml"), want: "more than 40 links"},
		{name: "a directory it can't search", path: filepath.Join(locked, "cargoship.yaml"), want: "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == "permission denied" && os.Geteuid() == 0 {
				t.Skip("root searches any directory")
			}
			e, err := StartConfigEdit(tc.path, "# example\n")
			require.Error(t, err)
			assert.Nil(t, e)
			assert.False(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
			assert.ErrorContains(t, err, "config --edit can't resolve "+tc.path)
			assert.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "a directory only you can write to")
		})
	}
}

// TestStartConfigEdit_SaysTheRiskOfEachReason pins the #2791 review, round
// 4, finding 2: every refusal went on "A link made there while your editor
// runs…", which, of a directory above the file's that others can write
// to, was said of the file's own, private one. Each reason says its own
// risk now.
func TestStartConfigEdit_SaysTheRiskOfEachReason(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	shared := filepath.Join(base, "shared")
	mine := filepath.Join(shared, "mine")
	require.NoError(t, os.MkdirAll(mine, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })

	_, err = StartConfigEdit(filepath.Join(mine, "cargoship.yaml"), "")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
	assert.ErrorContains(t, err, "others can rename the entries of "+shared)
	assert.ErrorContains(t, err, "they can move the directory below it aside while your editor runs")
	assert.NotContains(t, err.Error(), "A link made there", "of a directory above the file's")

	_, err = StartConfigEdit(filepath.Join(shared, "cargoship.yaml"), "")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
	assert.ErrorContains(t, err, "others can create entries in it")
	assert.ErrorContains(t, err, "a link made there while your editor runs can send its save into another file of "+
		"yours")
}

// TestStartConfigEdit_ResolvesNoFurtherThanAMissingEntry pins the #2791
// review, round 4, finding 3: the rest of a path after an entry that isn't
// there was cleaned lexically, so in missing/../shared/cargoship.yaml the
// ".." cancelled a name the kernel never gets past, and shared, which the
// editor can't reach, was judged in its stead. Past a missing entry the
// path is resolved no further when a ".." follows, and the deepest
// directory there is judged.
func TestStartConfigEdit_ResolvesNoFurtherThanAMissingEntry(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o700))
	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })

	path := base + "/missing/../shared/cargoship.yaml"
	e, err := StartConfigEdit(path, "# example\n")
	assert.Nil(t, e)
	require.Error(t, err, "nothing can be created past a missing entry")
	assert.False(t, errors.Is(err, ErrSharedConfigDir), "shared, which the editor can't reach, isn't judged: %v", err)
	assert.NotContains(t, err.Error(), shared+",")

	require.NoError(t, os.Chmod(base, 0o777))
	t.Cleanup(func() { _ = os.Chmod(base, 0o700) })
	_, err = StartConfigEdit(path, "# example\n")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrSharedConfigDir), "%v", err)
	assert.ErrorContains(t, err, path+" goes through "+filepath.Join(base, "missing")+", which isn't there, so it "+
		"is resolved no further than "+base+", and others can create entries in it")
}
