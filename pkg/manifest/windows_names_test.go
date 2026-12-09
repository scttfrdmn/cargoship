package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWindowsCharRule pins the characters #2072 refuses on Windows, as a
// clause about the name, on every platform.
func TestWindowsCharRule(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"ok.txt", ""},
		{"café ünïcode", ""},
		{"trailing. ", ""},
		{"a:b", "holds a colon, which Windows reads as a drive or a stream"},
		{"a<b", "holds '<', which Windows doesn't allow in a name"},
		{"a>b", "holds '>', which Windows doesn't allow in a name"},
		{`a"b`, `holds '"', which Windows doesn't allow in a name`},
		{"a|b", "holds '|', which Windows doesn't allow in a name"},
		{"a?b", "holds '?', which Windows doesn't allow in a name"},
		{"a*b", "holds '*', which Windows doesn't allow in a name"},
		{"a\x01b", "holds a control character (U+0001), which Windows doesn't allow in a name"},
		{"a\x1fb", "holds a control character (U+001F), which Windows doesn't allow in a name"},
		{"a\tb", "holds a control character (U+0009), which Windows doesn't allow in a name"},
	} {
		assert.Equal(t, c.want, windowsCharRule(c.name), "%q", c.name)
	}
}

// TestWindowsUnwritable pins the error's form: the path, the name, the rule,
// and a way to restore it, which offers --flatten only for a directory's
// name.
func TestWindowsUnwritable(t *testing.T) {
	err := windowsUnwritable("/src/d /f.txt", "d ", windowsSpaceRule, true)
	assert.EqualError(t, err, `refusing to restore "/src/d /f.txt": Windows can't create it: the directory name "d " `+
		`ends in a space, which Windows drops when it makes the directory and keeps when it opens a file under it; `+
		`restore it with --flatten, which leaves its directories out, or on Linux or macOS`)
	err = windowsUnwritable("/src/CON", "CON", windowsDeviceRule, false)
	assert.EqualError(t, err, `refusing to restore "/src/CON": Windows can't create it: the file name "CON" is one `+
		`Windows reserves for a device (CON, PRN, AUX, NUL, COM1-9, LPT1-9, CONIN$, CONOUT$, and before Windows 11 one `+
		`with an extension too); restore it on Linux or macOS`)
	assert.NotContains(t, err.Error(), "--flatten", "--flatten doesn't change a file's own name")
}
