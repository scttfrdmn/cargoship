package manifest

import (
	"errors"
	"os"
	"path/filepath"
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
		t.Skip("no volume is mounted read-only here")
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

// TestCanMakeIn_GivesMkdirsReasonInEachDirectoryOfAReadOnlyMount pins
// canMakeIn's own word on a read-only mount: the error os.Mkdir gives a
// directory made in dir. mkdir looks in dir before it looks at the mount's
// flag, so in a directory that can't be searched it answers EACCES, not
// EROFS: an EACCES on a read-only mount is EROFS only where dir can be
// searched (#2476). It checks each read-only mount found here, and each
// directory at its top that statfs finds on a read-only mount too, where
// os.Mkdir answers either.
func TestCanMakeIn_GivesMkdirsReasonInEachDirectoryOfAReadOnlyMount(t *testing.T) {
	var dirs []string
	for _, ro := range readOnlyDirs(t) {
		dirs = append(dirs, ro)
		entries, _ := os.ReadDir(ro)
		for _, e := range entries {
			if e.IsDir() && len(dirs) < 64 {
				dirs = append(dirs, filepath.Join(ro, e.Name()))
			}
		}
	}
	checked := 0
	for _, dir := range dirs {
		var st unix.Statfs_t
		if err := unix.Statfs(dir, &st); err != nil || st.Flags&unix.ST_RDONLY == 0 {
			continue // a writable mount on a directory of a read-only one
		}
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
		definite, err := canMakeIn(dir)
		assert.ErrorIs(t, err, want, "%s: mkdir's reason, %v", dir, mkErr)
		if want == unix.EROFS {
			assert.True(t, definite, "%s: refused whatever", dir)
		}
	}
	if checked == 0 {
		t.Skip("no directory on a read-only mount here")
	}
	t.Logf("checked %d directories", checked)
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
		locked   bool  // in a directory made 0500, with faccessat2 answering ENOSYS
	}{
		{name: "a read-only mount it can search", access: answer{unix.EACCES, nil}, rdonly: true, definite: true, want: unix.EROFS, statfses: 1},
		{name: "a writable mount", access: answer{unix.EACCES, nil}, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a statfs that fails", access: answer{unix.EACCES, nil}, statfs: unix.EACCES, rdonly: true, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a read-only mount it can't search", access: answer{unix.EACCES, unix.EACCES}, rdonly: true, definite: true, want: unix.EACCES, statfses: 1},
		{name: "a directory it can write to", access: answer{nil, nil}, rdonly: true, definite: true},
		{name: "a read-only filesystem", access: answer{unix.EROFS, nil}, rdonly: true, definite: true, want: unix.EROFS},
		{name: "access(2) on a read-only mount", locked: true, rdonly: true, definite: true, want: unix.EROFS, statfses: 1},
		{name: "access(2) on a writable mount", locked: true, want: unix.EACCES, statfses: 1},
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
				require.NoError(t, os.Mkdir(dir, 0o500))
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
