package manifest

import (
	"errors"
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
		answer error // faccessat2's answer, nil for the kernel's own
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
					faccessat2 = func(int, string, uint32, int) error { return c.answer }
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
