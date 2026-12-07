package cmd

import (
	"errors"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInterruptedDir pins #1898's message for a create upload a signal
// stopped: one directory's is upload's, and a run of several names the
// directory to resume alone, since --resume takes one SOURCE_DIR, and the
// directories it completed and didn't start. Either exits 128 plus the signal.
func TestInterruptedDir(t *testing.T) {
	const id = "20261207-0123456789abcdef"
	for _, tc := range []struct {
		name string
		args []string
		i    int
		want []string // in the message
		not  []string // not in it
	}{
		{"one directory", []string{"a"}, 0,
			[]string{"upload " + id + " interrupted by SIGTERM", "run the same command with --resume to continue it"},
			[]string{"SOURCE_DIR", "Completed", "Not started"}},
		{"the first of several", []string{"a", "b", "c"}, 0,
			[]string{"upload " + id + " of a interrupted by SIGTERM",
				"run the same command with --resume and a as its only SOURCE_DIR to continue it. Not started (upload without --resume): b, c"},
			[]string{"Completed", "with --resume to continue it"}},
		{"one in the middle", []string{"a", "b", "c", "d"}, 2,
			[]string{"upload " + id + " of c interrupted by SIGTERM",
				"--resume and c as its only SOURCE_DIR to continue it. Completed: a, b. Not started (upload without --resume): d"},
			nil},
		{"the last of several", []string{"a", "b"}, 1,
			[]string{"--resume and b as its only SOURCE_DIR to continue it. Completed: a"},
			[]string{"Not started"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := interruptedDir(&InterruptedError{Signal: syscall.SIGTERM, UploadID: id}, tc.args, tc.i)
			require.Error(t, err)
			for _, s := range tc.want {
				assert.Contains(t, err.Error(), s)
			}
			for _, s := range tc.not {
				assert.NotContains(t, err.Error(), s)
			}
			assert.Equal(t, ExitTerminated, ExitCode(err))
			var interrupted *InterruptedError
			require.True(t, errors.As(err, &interrupted))
			assert.Equal(t, id, interrupted.UploadID, "a --json error names the upload")
		})
	}
}
