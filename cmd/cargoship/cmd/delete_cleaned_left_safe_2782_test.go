package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCleanedLeftPrint_EscapesWhatAWriterChose pins the #2782 review, round
// 6, 1. What delete says it leaves in the upload's root under the prefix
// cleaned names keys anyone who may PutObject there chose, and the error of
// a listing that failed, which may quote them, and it went to stdout as
// they are: a key holding an ESC byte drove the terminal. Each is written
// as terminalSafe writes it now, as printNamed writes the IDs and
// locations it names.
func TestCleanedLeftPrint_EscapesWhatAWriterChose(t *testing.T) {
	const root = "x/y/uploads/V/"
	for _, tc := range []struct {
		name string
		l    cleanedLeft
		want string
	}{
		{name: "a key left there",
			l:    cleanedLeft{root: root, stored: true, keys: []string{root + "files/\x1b[2Jcleared.txt"}},
			want: `     - s3://b/x/y/uploads/V/files/\x1b[2Jcleared.txt` + "\n"},
		{name: "a listing that failed",
			l:    cleanedLeft{root: root, stored: true, failed: errors.New("api error: \x1b]0;titled\x07")},
			want: `(api error: \x1b]0;titled\a)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			tc.l.print(&b, "b", "x//y")
			assert.NotContains(t, b.String(), "\x1b", "a control byte reached the terminal:\n%q", b.String())
			assert.NotContains(t, b.String(), "\x07")
			assert.Contains(t, b.String(), tc.want)
		})
	}
}
