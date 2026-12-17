package manifest

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// mkdirCheckIsDefinite reports whether a dry run's check that a directory
// can be made in dir is mkdir's own (the #2448 review, round 3, N1b): on
// Linux it is when the kernel has faccessat2, and a seccomp filter lets the
// process call it. Before 5.8, or under a filter that predates it, the
// check is access(2)'s, by the real IDs, which can be stricter.
func mkdirCheckIsDefinite(t *testing.T, dir string) bool {
	t.Helper()
	err := unix.Faccessat2(unix.AT_FDCWD, dir, unix.W_OK|unix.X_OK, unix.AT_EACCESS)
	return !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM)
}

// readOnlyDir returns a directory on a volume mounted read-only that a
// process can look in, as /sys in a container, or a snap's squashfs, from
// /proc/self/mountinfo; "" when there is none.
func readOnlyDir(t *testing.T) string {
	t.Helper()
	if dirs := readOnlyDirs(t); len(dirs) > 0 {
		return dirs[0]
	}
	return ""
}

// readOnlyDirs returns each directory mounted read-only that a process can
// look in, from /proc/self/mountinfo: one whose mount, or filesystem, is
// read-only there (#2476), and that statfs reports as on a read-only mount
// (ST_RDONLY), as the dry run's check finds it. Only those mountinfo lists
// as read-only are asked statfs, which would mount an automount, or hang on
// a stale NFS one (the #2499 review, N3). Each is one in which os.Mkdir, as
// the restore makes its destination, fails for "read-only file system":
// procfs's mounts, which a container mounts read-only over parts of /proc,
// give ENOENT.
func readOnlyDirs(t *testing.T) []string {
	t.Helper()
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var dirs []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// ID parent major:minor root mountpoint options [optional...] - fstype source super-options
		fields := strings.Fields(sc.Text())
		sep := slices.Index(fields, "-")
		if len(fields) < 6 || sep < 6 || sep+3 >= len(fields) {
			continue
		}
		if !slices.Contains(strings.Split(fields[5], ","), "ro") && !slices.Contains(strings.Split(fields[sep+3], ","), "ro") {
			continue
		}
		dir := strings.ReplaceAll(fields[4], `\040`, " ")
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err != nil || st.Flags&unix.ST_RDONLY == 0 {
			continue
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		out := filepath.Join(dir, "cargoship-2146-out")
		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.Mkdir(out, 0o700); !errors.Is(err, unix.EROFS) {
			if err == nil {
				_ = os.Remove(out)
			}
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

// skipWithoutReadOnlyMount skips t, for why, unless CARGOSHIP_REQUIRE_RO_MOUNT
// is set, as the CI job that makes read-only mounts for these tests sets it
// (the #2499 review, I4): then it fails, as a test that would otherwise skip
// unseen.
func skipWithoutReadOnlyMount(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("CARGOSHIP_REQUIRE_RO_MOUNT") != "" {
		t.Fatalf("%s, and CARGOSHIP_REQUIRE_RO_MOUNT is set", why)
	}
	t.Skip(why)
}

// TestDestDirRefusal_ARestoreToAReadOnlyVolume pins N2 of the #2448
// review, round 3. Where Linux has no faccessat2 (before 5.8, as RHEL 8's
// 4.18 and Amazon Linux 2's 4.14, or under a seccomp filter that predates
// it), x/sys's Faccessat checked the mode bits alone for AT_EACCESS, which
// leave out the mount's flags: a destination on a read-only volume wasn't
// found, or was only one the restore may refuse, and the restore was
// refused for "read-only file system". It is a refusal the restore makes
// whatever, with that reason, whether or not the kernel has faccessat2.
func TestDestDirRefusal_ARestoreToAReadOnlyVolume(t *testing.T) {
	ro := readOnlyDir(t)
	if ro == "" {
		skipWithoutReadOnlyMount(t, "no volume is mounted read-only here")
	}
	dest := filepath.Join(ro, "cargoship-2146-out")
	err := destDirRefusal(dest)
	require.Error(t, err, "a restore can't make %s", dest)
	var cond *ConditionalRefusal
	assert.False(t, errors.As(err, &cond), "refused whatever: %v", err)
	assert.ErrorIs(t, err, unix.EROFS)
	assert.EqualError(t, err, "create destination directory: mkdir "+dest+": read-only file system")
}

// TestCanMakeIn_WithoutFaccessat2 pins the Linux fallback of the #2448
// review, round 3, N2, by making faccessat2 answer as a kernel before 5.8
// does (ENOSYS), or a seccomp filter that predates it (EPERM): canMakeIn
// asks access(2), which finds a read-only volume, as x/sys's fallback, the
// mode bits alone, didn't, and whose EACCES the restore may get past.
func TestCanMakeIn_WithoutFaccessat2(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root makes a directory in one without write permission")
	}
	for _, missing := range []error{unix.ENOSYS, unix.EPERM} {
		t.Run(missing.Error(), func(t *testing.T) {
			orig := faccessat2
			t.Cleanup(func() { faccessat2 = orig })
			calls := 0
			faccessat2 = func(int, string, uint32, int) error { calls++; return missing }

			locked := filepath.Join(t.TempDir(), "locked")
			require.NoError(t, os.Mkdir(locked, 0o500))
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
			err := destDirRefusal(filepath.Join(locked, "out"))
			var cond *ConditionalRefusal
			require.ErrorAs(t, err, &cond, "access(2) asks it of the real IDs")
			assert.ErrorIs(t, cond.Err, unix.EACCES)
			assert.Positive(t, calls, "it asked faccessat2 first")

			if ro := readOnlyDir(t); ro != "" {
				dest := filepath.Join(ro, "cargoship-2146-out")
				err := destDirRefusal(dest)
				assert.False(t, errors.As(err, &cond), "refused whatever: %v", err)
				assert.EqualError(t, err, "create destination directory: mkdir "+dest+": read-only file system")
			}
		})
	}
}
