//go:build unix

package config

import (
	"os"
	"os/user"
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
			// #2709 review round 10, 2: nor do setup and config --edit write
			// another file in its place.
			_, err = WriteTarget("")
			require.ErrorIs(t, err, ErrSkippedConfig, "setup and config --edit write another file")
			assert.Contains(t, err.Error(), "skipping "+abs+": ")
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
	const uid, upg, staff, name = 1000, 1000, 20, ".cargoship.yaml"
	own := identity{uid: uid, gid: upg, privateGroup: func(u, g int) string {
		if u == uid && g == upg {
			return ""
		}
		return "it isn't private"
	}}
	shared := identity{uid: uid, gid: staff, privateGroup: func(int, int) string {
		return "it is staff, which others may be in"
	}}

	assert.Empty(t, modeReason(name, 0o644, uid, staff, shared))
	assert.Empty(t, modeReason(name, 0o600, 0, 0, identity{privateGroup: own.privateGroup}))
	assert.Equal(t, "it is owned by uid 1001, not by you (uid 1000): its owner may have set its AWS profile and "+
		"region, storage.default_storage_class, storage.kms_key_id, "+
		"storage.sse_encryption, security.*, magika.binary_path and cost_control.* settings, so check them, then "+
		"move its settings to ~/.cargoship.yaml if you trust them", modeReason(name, 0o600, 1001, upg, own))
	assert.Contains(t, modeReason(name, 0o600, 0, 0, own), "owned by uid 0", "root's file, read by another user")

	// A group of the reader's own can write to it: read.
	assert.Empty(t, modeReason(name, 0o664, uid, upg, own), "0664 with the user's own group")
	assert.Empty(t, modeReason(name, 0o620, uid, upg, own))
	// Another group, or the reader's primary group shared with others: the
	// warning says which, and what to run (#2709 review round 7, 3).
	assert.Equal(t, "its group, gid 20, can write to it (mode 0664), and that isn't your primary group, gid 1000, "+
		"so others in it can write to the file: none of its settings apply; anyone in the group may have changed "+
		"them, so check its AWS profile and region, storage.default_storage_class, storage.kms_key_id, "+
		"storage.sse_encryption, security.*, magika.binary_path and "+
		"cost_control.* settings, then run chmod g-w ./.cargoship.yaml to have it read",
		modeReason(name, 0o664, uid, staff, own))
	assert.Equal(t, "its group, gid 20, can write to it (mode 0664), and it is staff, which others may be in: none "+
		"of its settings apply; anyone in the group may have changed them, so check its AWS profile and region, "+
		"storage.default_storage_class, storage.kms_key_id, "+
		"storage.sse_encryption, security.*, magika.binary_path and cost_control.* settings, then run chmod g-w "+
		"./.cargoship.yml to have it read",
		modeReason(".cargoship.yml", 0o664, uid, staff, shared), "macOS's staff, every user's group")
	// Others can write to it: never read, nor on a mount that shows 0777.
	for _, perm := range []os.FileMode{0o666, 0o602, 0o777} {
		assert.Equal(t, "others can write to it (mode "+octal(perm)+"), as every file on a FAT, exFAT or SMB mount "+
			"shows: none of its settings apply; anyone who can write to it may have changed them, so check its "+
			"AWS profile and region, storage.default_storage_class, storage.kms_key_id, "+
			"storage.sse_encryption, security.*, magika.binary_path and cost_control.* "+
			"settings, then run chmod o-w ./.cargoship.yaml to have it read, or move its settings to "+
			"~/.cargoship.yaml", modeReason(name, perm, uid, upg, own))
	}
}

// TestPrivateGroupReason pins #2709 review rounds 7 and 8, 3. A build
// without cgo, as CargoShip's releases are, can't look up an LDAP, SSSD or
// AD user, so no group was a group of theirs alone, and their own 0664 file
// was skipped. Where a lookup fails, a group numbered as its user is one
// now, as useradd and SSSD's auto_private_groups make it; root's group 0
// isn't. Where the lookups work, their answer is taken: round 7 took the
// number first, so a group "devs" that others are in, numbered as one of
// them, was theirs alone. The reason says why a group isn't one.
func TestPrivateGroupReason(t *testing.T) {
	noUser := func(uid string) (*user.User, error) { return nil, user.UnknownUserIdError(1000) }
	noGroup := func(gid string) (*user.Group, error) { return nil, user.UnknownGroupIdError(gid) }
	noFiles := func(p string) ([]byte, error) { return nil, os.ErrNotExist }
	named := func(name, gid string) func(string) (*user.User, error) {
		return func(uid string) (*user.User, error) { return &user.User{Uid: uid, Gid: gid, Username: name}, nil }
	}
	group := func(name string) func(string) (*user.Group, error) {
		return func(gid string) (*user.Group, error) { return &user.Group{Gid: gid, Name: name}, nil }
	}

	// No lookup: the number.
	assert.Empty(t, privateGroupReason(1000, 1000, noUser, noGroup, noFiles), "a group numbered as its user, no lookup")
	why := privateGroupReason(1000, 5000, noUser, noGroup, noFiles)
	for _, want := range []string{"it isn't numbered as your uid, 1000, is", "can't look you up", "LDAP, SSSD or AD"} {
		assert.Contains(t, why, want)
	}
	assert.Contains(t, privateGroupReason(0, 0, noUser, noGroup, noFiles), "numbered", "root's group 0, BSD's wheel")
	assert.Empty(t, privateGroupReason(1000, 1000, named("ana", "1000"), noGroup, noFiles), "no group lookup: the number")
	assert.Contains(t, privateGroupReason(1000, 5000, named("ana", "5000"), noGroup, noFiles), "can't look the group up")

	// A lookup: its answer, whatever the number.
	assert.Contains(t, privateGroupReason(1000, 1000, named("ana", "1000"), group("devs"), noFiles),
		"it is devs, not a group named as you (ana) are, so others may be in it", "a shared group numbered as you")
	assert.Empty(t, privateGroupReason(1000, 5000, named("ana", "5000"), group("ana"), noFiles), "named as its user")
	assert.Contains(t, privateGroupReason(501, 20, named("ana", "20"), group("staff"), noFiles), "it is staff, not a group named as you")
	assert.Contains(t, privateGroupReason(1000, 1000, named("ana", "100"), group("ana"), noFiles), "gives you primary group 100")
}

// TestLoadConfigFile_AFileItsOwnGroupCanWrite pins #2709 review round 6, 1
// through the search: a 0664 ./.cargoship.yaml whose group is the user's
// own is read, its security.require_encryption with it; one whose group is
// another is skipped, and none of its settings apply.
func TestLoadConfigFile_AFileItsOwnGroupCanWrite(t *testing.T) {
	_, cwd := isolate(t)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("security:\n  require_encryption: true\n")), 0o600))
	require.NoError(t, os.Chmod(p, 0o664))
	info, err := os.Stat(p)
	require.NoError(t, err)
	gid := int(info.Sys().(*syscall.Stat_t).Gid)
	search := func(ownGroup bool) cwdSearch {
		s := theCwdSearch()
		id := identity{uid: os.Geteuid(), gid: gid, privateGroup: func(int, int) string {
			if ownGroup {
				return ""
			}
			return "it is staff, which others may be in"
		}}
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
	assert.Contains(t, w, "its group, gid "+strconv.Itoa(gid)+", can write to it (mode 0664), and it is staff")
	assert.Contains(t, w, "none of its settings apply; anyone in the group may have changed them, so check its "+
		"AWS profile and region, storage.default_storage_class, storage.kms_key_id, "+
		"storage.sse_encryption, security.*, magika.binary_path and cost_control.* settings, "+
		"then run chmod g-w ./.cargoship.yaml to have it read")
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

// TestIdentityOf pins #2709 review round 6, 5: run as root under sudo, the
// search reads for the user who ran sudo too, as SUDO_UID and SUDO_GID name
// them; a uid that isn't one, root's, and SUDO_UID for a process that isn't
// root's, which anyone can set, name no one (0).
func TestIdentityOf(t *testing.T) {
	env := func(uid, gid string) func(string) string {
		return func(k string) string { return map[string]string{"SUDO_UID": uid, "SUDO_GID": gid}[k] }
	}
	for _, tc := range []struct {
		name             string
		euid             int
		uid, gid         string
		sudoUID, sudoGID int
	}{
		{name: "sudo", euid: 0, uid: "1000", gid: "1000", sudoUID: 1000, sudoGID: 1000},
		{name: "no SUDO_GID", euid: 0, uid: "501", sudoUID: 501},
		{name: "not sudo", euid: 0},
		{name: "not root", euid: 1000, uid: "501", gid: "20"},
		{name: "root's own sudo", euid: 0, uid: "0", gid: "0"},
		{name: "-1 as a uid_t", euid: 0, uid: "4294967295", gid: "4294967295"},
		{name: "not a uid", euid: 0, uid: "-5", gid: "x"},
		{name: "above a uid_t", euid: 0, uid: "4294967296"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := identityOf(tc.euid, 7, env(tc.uid, tc.gid))
			assert.Equal(t, tc.euid, id.uid)
			assert.Equal(t, 7, id.gid)
			assert.Equal(t, tc.sudoUID, id.sudoUID)
			assert.Equal(t, tc.sudoGID, id.sudoGID)
		})
	}
}

// TestPrivateGroupReason_OthersInTheGroup pins #2709 review round 11: a
// group named as its user was taken as theirs alone, though it can have
// members (usermod -aG alice bob, to share a project directory), and bob
// could then change alice's 0664 ./.cargoship.yaml: its endpoint, bucket or
// KMS key, or its security.require_encryption. A member /etc/group lists,
// or a user /etc/passwd gives it as their primary group, makes it not hers.
// The files are read through a seam; members only a directory service
// knows of aren't seen, nor any where the group's number is taken.
func TestPrivateGroupReason_OthersInTheGroup(t *testing.T) {
	alice := func(uid string) (*user.User, error) { return &user.User{Uid: uid, Gid: "1000", Username: "alice"}, nil }
	hers := func(gid string) (*user.Group, error) { return &user.Group{Gid: gid, Name: "alice"}, nil }
	files := func(group, passwd string) func(string) ([]byte, error) {
		return func(p string) ([]byte, error) {
			switch {
			case p == "/etc/group" && group != "":
				return []byte(group), nil
			case p == "/etc/passwd" && passwd != "":
				return []byte(passwd), nil
			}
			return nil, os.ErrNotExist
		}
	}
	reason := func(read func(string) ([]byte, error)) string {
		return privateGroupReason(1000, 1000, alice, hers, read)
	}

	assert.Equal(t, "it is named as you (alice) are, but /etc/group lists bob in it, so they can write to the file",
		reason(files("root:x:0:\nalice:x:1000:alice,bob\n", "")))
	assert.Equal(t, "it is named as you (alice) are, but /etc/passwd makes it bob's primary group too, so they can "+
		"write to the file", reason(files("alice:x:1000:\n", "alice:x:1000:1000::/home/alice:/bin/sh\n"+
		"bob:x:1001:1000::/home/bob:/bin/sh\n")))
	assert.Empty(t, reason(files("# groups\nalice:x:1000:alice\n+devs::1000:bob\n",
		"alice:x:1000:1000::/home/alice:/bin/sh\n+bob::1001:1000::\n")), "only her, and NIS entries aren't read")
	assert.Empty(t, reason(files("", "")), "files it can't read: the group as the user database gives it")
	noUser := func(uid string) (*user.User, error) { return nil, user.UnknownUserIdError(1000) }
	noGroup := func(gid string) (*user.Group, error) { return nil, user.UnknownGroupIdError(gid) }
	assert.Empty(t, privateGroupReason(1000, 1000, noUser, noGroup, files("alice:x:1000:bob\n", "")),
		"the number, where a lookup fails, as before")

	// The skip says so, and what to run.
	id := identity{uid: 1000, gid: 1000, privateGroup: func(u, g int) string {
		return privateGroupReason(u, g, alice, hers, files("alice:x:1000:bob\n", ""))
	}}
	why := modeReason(".cargoship.yaml", 0o664, 1000, 1000, id)
	assert.Contains(t, why, "/etc/group lists bob in it")
	assert.Contains(t, why, "run chmod g-w ./.cargoship.yaml to have it read")
}

// TestModeReason_RunAsAnotherGroup pins #2709 review round 9, 1: the
// primary group was the one CargoShip runs as, its egid. After newgrp or
// sg, or under a setgid wrapper, that is another group, so the user's own
// 0664 file, of their private group, was skipped, and its
// security.require_encryption with it. The group the user database gives
// the user is theirs too, and, where it can't be looked up, a group
// numbered as the user is.
func TestModeReason_RunAsAnotherGroup(t *testing.T) {
	const uid, upg, devs, staff, name = 1000, 1000, 3000, 20, ".cargoship.yaml"
	private := func(u, g int) string {
		if u == uid && g == upg {
			return ""
		}
		return "it isn't private"
	}
	login := func(gid int) func(int) (int, error) { return func(int) (int, error) { return gid, nil } }
	noLookup := func(u int) (int, error) { return 0, user.UnknownUserIdError(u) }
	// newgrp devs: the process runs as devs, egid 3000.
	asDevs := identity{uid: uid, gid: devs, privateGroup: private, loginGroup: login(upg)}

	assert.Empty(t, modeReason(name, 0o664, uid, upg, asDevs), "the user's own group, from the user database")
	assert.Contains(t, modeReason(name, 0o664, uid, devs, asDevs), "it isn't private",
		"the group it runs as, which others are in")
	assert.Contains(t, modeReason(name, 0o664, uid, staff, asDevs),
		"that is neither your primary group, gid 1000, nor the group you run as, gid 3000")

	// No lookup, as for an LDAP, SSSD or AD user with a build without cgo:
	// a group numbered as the user is theirs, as privateGroupReason takes it.
	noUser := identity{uid: uid, gid: devs, privateGroup: private, loginGroup: noLookup}
	assert.Empty(t, modeReason(name, 0o664, uid, upg, noUser), "a group numbered as the user")
	assert.Contains(t, modeReason(name, 0o664, uid, staff, noUser), "that isn't your primary group, gid 3000")
	root := identity{uid: 0, gid: devs, privateGroup: private, loginGroup: noLookup}
	assert.Contains(t, modeReason(name, 0o664, 0, 0, root), "that isn't your primary group, gid 3000",
		"root's group 0 isn't numbered as a user's")

	// Under sudo with no SUDO_GID, the user database tells the primary group.
	sudo := identity{uid: 0, gid: 0, sudoUID: uid, privateGroup: private, loginGroup: login(upg)}
	assert.Empty(t, modeReason(name, 0o664, uid, upg, sudo))
	sudo.loginGroup = noLookup
	assert.Contains(t, modeReason(name, 0o664, uid, upg, sudo), "sudo set no SUDO_GID")

	// The process's identity looks the user up, and the lookup is the user
	// database's.
	assert.NotNil(t, identityOf(os.Geteuid(), devs, func(string) string { return "" }).loginGroup)
	u, err := user.Current()
	require.NoError(t, err)
	me, err := strconv.Atoi(u.Uid)
	require.NoError(t, err)
	got, err := userLoginGroup(me)
	require.NoError(t, err)
	assert.Equal(t, u.Gid, strconv.Itoa(got))
	_, err = userLoginGroup(2147480000)
	assert.Error(t, err, "a user the database doesn't know")
}

// TestModeReason_UnderSudo pins #2709 review round 6, 5: under sudo, a file
// owned by the user who ran it is read, and one its own group can write to
// when that group is theirs; one owned by anyone else isn't, and the
// warning names both users. A link the user who ran sudo owns is followed.
func TestModeReason_UnderSudo(t *testing.T) {
	const user = 1000
	const name = ".cargoship.yaml"
	privateGroup := func(u, g int) string {
		if u == user && g == user {
			return ""
		}
		return "it isn't private"
	}
	sudo := identity{uid: 0, gid: 0, sudoUID: user, sudoGID: user, privateGroup: privateGroup}
	root := identity{uid: 0, gid: 0, privateGroup: privateGroup}

	assert.Empty(t, modeReason(name, 0o644, user, user, sudo), "the user's own file under sudo")
	assert.Empty(t, modeReason(name, 0o664, user, user, sudo), "and their own group's")
	assert.Contains(t, modeReason(name, 0o664, user, 20, sudo), "its group, gid 20")
	assert.Contains(t, modeReason(name, 0o664, user, user, identity{sudoUID: user, privateGroup: privateGroup}),
		"sudo set no SUDO_GID, so CargoShip can't tell the primary group of uid 1000")
	assert.Contains(t, modeReason(name, 0o666, user, user, sudo), "others can write to it")
	assert.Empty(t, modeReason(name, 0o644, 0, 0, sudo), "root's own file")
	assert.Equal(t, "it is owned by uid 1001, not by you (uid 0, run by uid 1000 with sudo): "+ownerCheck,
		modeReason(name, 0o644, 1001, 1001, sudo))
	assert.Equal(t, "it is owned by uid 1000, not by you (uid 0): "+ownerCheck, modeReason(name, 0o644, user, user, root),
		"root without sudo")

	assert.Empty(t, linkOwnerReason(user, sudo))
	assert.Empty(t, linkOwnerReason(0, sudo))
	assert.Contains(t, linkOwnerReason(1001, sudo), "owned by uid 1001, not by you (uid 0, run by uid 1000 with sudo)")
	assert.Contains(t, linkOwnerReason(user, root), "owned by uid 1000, not by you (uid 0)")
}

// TestLoadConfigFile_UnderSudo pins #2709 review round 6, 5 through the
// search: "sudo cargoship …" run in a project of the user's read none of
// its ./.cargoship.yaml, owned by the user, not root. It is read now, as
// git's safe.directory reads a repository the user who ran sudo owns.
func TestLoadConfigFile_UnderSudo(t *testing.T) {
	_, cwd := isolate(t)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored("security:\n  require_encryption: true\n")), 0o600))
	me := os.Geteuid()
	search := func(id identity) cwdSearch {
		s := theCwdSearch()
		s.untrusted = func(_ *os.File, info os.FileInfo) string { return untrustedFor(info, id) }
		return s
	}
	asRoot := func(getenv func(string) string) identity { return identityOf(0, 0, getenv) }

	cf, w, err := findConfigFile("", search(asRoot(func(k string) string {
		return map[string]string{"SUDO_UID": strconv.Itoa(me)}[k]
	})), true)
	require.NoError(t, err)
	require.NotNil(t, cf, "the file of the user who ran sudo is skipped: %s", w)
	assert.Empty(t, w)
	s, err := cf.Settings()
	require.NoError(t, err)
	assert.True(t, s.RequireEncryption)

	if me == 0 {
		return // root's own file is read without sudo too
	}
	cf, w, err = findConfigFile("", search(asRoot(func(string) string { return "" })), true)
	require.NoError(t, err)
	assert.Nil(t, cf, "another user's file is read by root without sudo")
	assert.Contains(t, w, "owned by uid "+strconv.Itoa(me)+", not by you (uid 0)")
}
