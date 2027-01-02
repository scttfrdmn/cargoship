package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// esc2779 clears the screen when a terminal is sent it.
const esc2779 = "\x1b[2J"

// assertTerminalSafe2779 checks that s, a refusal or a warning, sends the
// terminal no escape, and names what holds one as Go escapes it.
func assertTerminalSafe2779(t *testing.T, s string) {
	t.Helper()
	assert.NotContains(t, s, "\x1b", "%q", s)
	assert.Contains(t, s, `\x1b[2J`, "%q", s)
}

// TestTerminalSafe_SendsTheTerminalNoEscape pins #2779's comment: a refusal
// or a warning that names a key or an upload ID that anyone who may store
// objects under the prefix wrote printed it as it is, so an upload ID of V
// and ESC [2J cleared the terminal. terminalSafe writes each character that
// doesn't print as Go escapes it, and each byte no character starts with as
// %q writes it; what prints, spaces and non-ASCII letters included, is left
// as it is. (#3168 removed the scuttle's look under the prefix cleaned,
// whose refusal and warning this pinned; the rule is terminalSafe's.)
func TestTerminalSafe_SendsTheTerminalNoEscape(t *testing.T) {
	assertTerminalSafe2779(t, terminalSafe("upload V"+esc2779+" at s3://b/x/uploads/V"+esc2779+"/"))
	for _, tc := range []struct{ in, want string }{
		{"line\nbreak\ttab\x00", `line\nbreak\ttab\x00`},
		{"bad \xff byte", `bad \xff byte`},
		{`already \n escaped`, `already \n escaped`},
		{"naïve 日本 ok", "naïve 日本 ok"},
	} {
		assert.Equal(t, tc.want, terminalSafe(tc.in), "%q", tc.in)
	}
}
