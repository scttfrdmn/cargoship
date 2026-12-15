package cmd

import (
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInterruptedError_Unsaved_2392 pins #2392 item 1's messages: an upload
// or create upload that saved no resume state isn't called resumable, and
// one that saved it still says to --resume.
func TestInterruptedError_Unsaved_2392(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		want   []string
		resume bool // says to run with --resume, which "upload without --resume" doesn't
	}{
		{"saved", &InterruptedError{Signal: syscall.SIGINT, UploadID: "u1", Started: true},
			[]string{"the chunks stored so far and the resume state are kept"}, true},
		{"before its first write", &InterruptedError{Signal: syscall.SIGTERM, UploadID: "u1", Unsaved: true},
			[]string{"upload u1 interrupted by SIGTERM before it stored anything: nothing is kept and no resume state " +
				"was saved, so running the same command again is all it takes"}, false},
		{"its state not saved", &InterruptedError{Signal: syscall.SIGINT, UploadID: "u1", Unsaved: true, Started: true},
			[]string{"upload u1 interrupted by SIGINT: what it stored so far is kept, but no resume state was saved, " +
				"so --resume can't continue it", "`cargoship delete` upload u1 removes what this one stored"}, false},
		{"one of several directories, before its first write", &createInterruptedError{InterruptedError: &InterruptedError{
			Signal: syscall.SIGTERM, UploadID: "u1", Unsaved: true}, dir: "b", done: []string{"a"}, left: []string{"c"}},
			[]string{"upload u1 of b interrupted by SIGTERM before it stored anything: nothing is kept and no resume " +
				"state was saved, so uploading b again is all it takes. Completed: a. Not started (upload without " +
				"--resume): c"}, false},
		{"one of several directories, its state not saved", &createInterruptedError{InterruptedError: &InterruptedError{
			Signal: syscall.SIGTERM, UploadID: "u1", Unsaved: true, Started: true}, dir: "b", left: []string{"c"}},
			[]string{"upload u1 of b interrupted by SIGTERM: what it stored so far is kept, but no resume state was " +
				"saved, so --resume can't continue it. Uploading b again uploads it as a new upload, and " +
				"`cargoship delete` upload u1 removes what this one stored"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.want {
				assert.ErrorContains(t, tc.err, w)
			}
			assert.Equal(t, tc.resume, strings.Contains(tc.err.Error(), "with --resume"), "%v", tc.err)
		})
	}
}
