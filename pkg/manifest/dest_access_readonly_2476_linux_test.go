package manifest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestDestDirRefusal_GivesMkdirsReasonOnAReadOnlyMount pins #2476. On a
// read-only mount over a writable filesystem (a :ro bind mount or volume, a
// Kubernetes readOnly volume), faccessat2 and access(2) both answer EACCES
// for a user who can't write the directory, before they look at the
// mount's flag, where mkdir looks at it first and answers EROFS. So
// restore --dry-run said "Would refuse: … permission denied", and the
// restore "read-only file system". The dry run now gives mkdir's reason on
// each read-only mount found here, as the kernel's faccessat2 answers, as
// it answers for a user who can't write there (EACCES), and without
// faccessat2, as access(2) answers.
func TestDestDirRefusal_GivesMkdirsReasonOnAReadOnlyMount(t *testing.T) {
	dirs := readOnlyDirs(t)
	if len(dirs) == 0 {
		skipWithoutReadOnlyMount(t, "no volume is mounted read-only here")
	}
	checks := []struct {
		name   string
		answer error // faccessat2's answer to a check of W_OK, nil for the kernel's own
	}{
		{"the kernel's faccessat2", nil},
		{"faccessat2 for a user who can't write there", unix.EACCES},
		{"without faccessat2", unix.ENOSYS},
	}
	for _, dir := range dirs {
		// readOnlyDirs found that os.Mkdir, as the restore makes it, fails
		// there for "read-only file system".
		dest := filepath.Join(dir, "cargoship-2146-out")
		for _, c := range checks {
			t.Run(dir+"/"+c.name, func(t *testing.T) {
				if c.answer != nil {
					orig := faccessat2
					t.Cleanup(func() { faccessat2 = orig })
					faccessat2 = func(fd int, path string, mode uint32, flags int) error {
						if mode&unix.W_OK != 0 || errors.Is(c.answer, unix.ENOSYS) {
							return c.answer
						}
						return orig(fd, path, mode, flags) // it can search there
					}
				}
				err := destDirRefusal(dest)
				require.Error(t, err, "a restore can't make %s", dest)
				var cond *ConditionalRefusal
				assert.False(t, errors.As(err, &cond), "the restore is refused whatever: %v", err)
				assert.ErrorIs(t, err, unix.EROFS, "mkdir's reason")
				assert.EqualError(t, err, "create destination directory: mkdir "+dest+": read-only file system")
			})
		}
	}
}

// readOnlyTopDirs returns each read-only mount found here (readOnlyDirs),
// and each directory at its top that statfs finds on a read-only mount too:
// not a writable mount over a directory of one. A read-only mount's
// directories can't be written in, so a restore that tries makes nothing.
func readOnlyTopDirs(t *testing.T) []string {
	t.Helper()
	var dirs []string
	for _, ro := range readOnlyDirs(t) {
		dirs = append(dirs, ro)
		entries, _ := os.ReadDir(ro)
		for _, e := range entries {
			if !e.IsDir() || len(dirs) >= 64 {
				continue
			}
			dir := filepath.Join(ro, e.Name())
			var st unix.Statfs_t
			if err := unix.Statfs(dir, &st); err == nil && st.Flags&unix.ST_RDONLY != 0 {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// withoutFaccessat2 makes faccessat2 answer ENOSYS, as a kernel before 5.8
// does, until t ends, when without is set.
func withoutFaccessat2(t *testing.T, without bool) {
	t.Helper()
	if !without {
		return
	}
	orig := faccessat2
	t.Cleanup(func() { faccessat2 = orig })
	faccessat2 = func(int, string, uint32, int) error { return unix.ENOSYS }
}

// TestCanMakeIn_GivesMkdirsReasonInEachDirectoryOfAReadOnlyMount pins
// canMakeIn's own word on a read-only mount: the error os.Mkdir gives a
// directory made in dir, a refusal made whatever. mkdir looks in dir
// before it looks at the mount's flag, or the filesystem's, so in a
// directory that can't be searched it answers EACCES, not EROFS (#2476).
// The kernel's check of write permission looks at the filesystem's flag
// before dir's mode bits, and at the mount's after them, so it answers
// EROFS in such a directory on a read-only filesystem, as an Ubuntu snap's
// squashfs, whose root is 0700, and EACCES on a read-only mount over a
// writable one (the #2499 review, I2). Without faccessat2, access(2) checks
// as the real IDs, and its answer is a refusal made whatever on a read-only
// mount all the same (N1). It checks each directory readOnlyTopDirs finds
// where os.Mkdir answers either.
func TestCanMakeIn_GivesMkdirsReasonInEachDirectoryOfAReadOnlyMount(t *testing.T) {
	checked := 0
	for _, dir := range readOnlyTopDirs(t) {
		dest := filepath.Join(dir, "cargoship-2146-out")
		if _, err := os.Lstat(dest); err == nil {
			continue
		}
		mkErr := os.Mkdir(dest, 0o700)
		if mkErr == nil {
			require.NoError(t, os.Remove(dest))
			t.Fatalf("made %s on a read-only mount", dest)
		}
		var want unix.Errno
		if !errors.As(mkErr, &want) || (want != unix.EROFS && want != unix.EACCES) {
			continue // procfs's ENOENT
		}
		checked++
		for _, without := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/without faccessat2 %t", dir, without), func(t *testing.T) {
				withoutFaccessat2(t, without)
				definite, err := canMakeIn(dir)
				assert.ErrorIs(t, err, want, "mkdir's reason, %v", mkErr)
				assert.True(t, definite, "refused whatever on a read-only mount")
			})
		}
	}
	if checked == 0 {
		skipWithoutReadOnlyMount(t, "no directory on a read-only mount here")
	}
	t.Logf("checked %d directories", checked)
}

// roRestore is a restore of files to dest, in a test of a read-only mount.
type roRestore struct {
	dest  string
	files []FileEntry
}

// TestDryRunRetrievalRefusal_GivesTheRestoresReasonOnAReadOnlyMount pins the
// #2499 review's I1: #2459's dry run gives RestoreRefusal's refusal, word for
// word, of a restore to a read-only mount, made whatever. The restore writes
// through os.Root, which opens each directory on the way for reading, so a
// directory it can search but not read (0311) is "permission denied", not
// "read-only file system", as is one it can't search. It restores a file to
// each read-only mount found here, one to each directory at its top
// (readOnlyTopDirs), and one to a directory it makes in each, with
// faccessat2 and without.
func TestDryRunRetrievalRefusal_GivesTheRestoresReasonOnAReadOnlyMount(t *testing.T) {
	var cases []roRestore
	tops := readOnlyTopDirs(t)
	for _, ro := range readOnlyDirs(t) {
		cases = append(cases, roRestore{ro, []FileEntry{{Path: "/src/cargoship-2476.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}})
		for _, dir := range tops {
			if filepath.Dir(dir) != ro {
				continue
			}
			name := filepath.Base(dir)
			cases = append(cases,
				roRestore{ro, []FileEntry{{Path: "/src/" + name + "/cargoship-2476.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}},
				roRestore{ro, []FileEntry{{Path: "/src/" + name + "/cargoship-2476-new/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}})
		}
	}
	if len(cases) == 0 {
		skipWithoutReadOnlyMount(t, "no volume is mounted read-only here")
	}
	for _, tc := range cases {
		for _, without := range []bool{false, true} {
			name := fmt.Sprintf("%s%s/without faccessat2 %t", tc.dest, strings.TrimPrefix(tc.files[0].Path, "/src"), without)
			t.Run(name, func(t *testing.T) {
				c := refusalCase{files: tc.files}
				se, targets := c.extractor()
				want := se.RestoreRefusal(t.Context(), targets, tc.dest)
				require.Error(t, want, "a restore can't write on a read-only mount")
				withoutFaccessat2(t, without)
				se, targets = c.extractor()
				got := se.DryRunRetrievalRefusal(targets, tc.dest)
				var cond *ConditionalRefusal
				assert.False(t, errors.As(got, &cond), "refused whatever on a read-only mount: %v", got)
				assert.EqualError(t, got, want.Error(), "as RestoreRefusal refuses it")
			})
		}
	}
}

// TestCanMakeIn_AnEACCESOnAReadOnlyMount pins how canMakeIn takes an EACCES
// on a read-only mount (#2476), with faccessat2 and statfs answering as a
// test makes them, and access(2) as the kernel does in a directory the
// test makes that can be searched but not written to.
func TestCanMakeIn_AnEACCESOnAReadOnlyMount(t *testing.T) {
	type answer struct {
		wx, x error // faccessat2's answer to W_OK|X_OK and to X_OK
	}
	cases := []struct {
		name     string
		access   answer
		statfs   error // statfs's error
		rdonly   bool  // statfs's ST_RDONLY
		definite bool  // canMakeIn's
		want     error // canMakeIn's error
		statfses int   // statfs calls
		locked   bool  // in a directory made 0500, or mode, with faccessat2 answering ENOSYS
		mode     os.FileMode
	}{
		{name: "a read-only mount it can search", access: answer{unix.EACCES, nil}, rdonly: true, definite: true, want: unix.EROFS, statfses: 1},
		{name: "a writable mount", access: answer{unix.EACCES, nil}, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a statfs that fails", access: answer{unix.EACCES, nil}, statfs: unix.EACCES, rdonly: true, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a read-only mount it can't search", access: answer{unix.EACCES, unix.EACCES}, rdonly: true, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a directory it can write to", access: answer{nil, nil}, rdonly: true, definite: true},
		{name: "a read-only filesystem", access: answer{unix.EROFS, nil}, rdonly: true, definite: true, want: unix.EROFS},
		{name: "a read-only filesystem it can't search", access: answer{unix.EROFS, unix.EACCES}, rdonly: true, definite: true, want: unix.EACCES},
		{name: "access(2) on a read-only mount", locked: true, rdonly: true, definite: true, want: unix.EROFS, statfses: 1},
		{name: "access(2) on a writable mount", locked: true, want: unix.EACCES, statfses: 1},
		{name: "access(2) on a read-only mount it can't search", locked: true, mode: 0o600, rdonly: true, definite: true, want: unix.EACCES, statfses: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			origAccess, origStatfs := faccessat2, statfs
			t.Cleanup(func() { faccessat2, statfs = origAccess, origStatfs })
			if c.locked {
				if os.Geteuid() == 0 {
					t.Skip("root makes a directory in one without write permission")
				}
				dir = filepath.Join(dir, "locked")
				mode := c.mode
				if mode == 0 {
					mode = 0o500
				}
				require.NoError(t, os.Mkdir(dir, 0o700))
				require.NoError(t, os.Chmod(dir, mode))
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				faccessat2 = func(int, string, uint32, int) error { return unix.ENOSYS }
			} else {
				faccessat2 = func(_ int, path string, mode uint32, _ int) error {
					require.Equal(t, dir, path)
					if mode == unix.X_OK {
						return c.access.x
					}
					require.Equal(t, uint32(unix.W_OK|unix.X_OK), mode)
					return c.access.wx
				}
			}
			calls := 0
			statfs = func(path string, st *unix.Statfs_t) error {
				calls++
				require.Equal(t, dir, path)
				if c.rdonly {
					st.Flags = unix.ST_RDONLY
				}
				return c.statfs
			}
			definite, err := canMakeIn(dir)
			if c.want == nil {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, c.want)
			}
			assert.Equal(t, c.definite, definite, "definite")
			assert.Equal(t, c.statfses, calls, "statfs calls")
		})
	}
}
