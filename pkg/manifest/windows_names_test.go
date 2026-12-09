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
		{`a\b`, "holds a backslash, which Windows reads as a separator between names"},
		{"a\x01b", "holds a control character (U+0001), which Windows doesn't allow in a name"},
		{"a\x1fb", "holds a control character (U+001F), which Windows doesn't allow in a name"},
		{"a\tb", "holds a control character (U+0009), which Windows doesn't allow in a name"},
	} {
		assert.Equal(t, c.want, windowsCharRule(c.name), "%q", c.name)
	}
}

// TestWindowsDeviceName pins the device names Windows reserves, on every
// platform (#2092 review, L3): on every version, a device name alone, with
// any spaces or dots after it; before Windows 11, one with an extension
// too. A name that only holds one, or a number Windows doesn't count, is
// left alone.
func TestWindowsDeviceName(t *testing.T) {
	const (
		none = iota
		always
		withExt
	)
	for _, c := range []struct {
		name string
		want int
	}{
		{"CON", always}, {"con", always}, {"Prn", always}, {"AUX", always}, {"NUL", always},
		{"COM1", always}, {"com9", always}, {"LPT1", always}, {"LPT9", always},
		{"COM¹", always}, {"COM²", always}, {"COM³", always}, {"LPT¹", always}, {"LPT²", always}, {"lpt³", always},
		{"CONIN$", always}, {"conout$", always}, {"CONIN$ ", always}, {"CONOUT$.", always},
		{"CON ", always}, {"CON.", always}, {"CON . ", always}, {"NUL  ", always},
		{"aux.c", withExt}, {"CON.txt", withExt}, {"CON .txt", withExt}, {"COM¹.log", withExt},
		{"CONIN$.x", withExt}, {"nul.tar.gz", withExt},
		{"COM0", none}, {"COM10", none}, {"LPT0", none}, {"COM⁴", none}, {"COM", none}, {"LPT", none},
		{"CONX", none}, {"CON1", none}, {"CONIN", none}, {"CONIN$$", none}, {"AUXI", none},
		{"CONTRACT.txt", none}, {"falcon", none}, {"icon.txt", none}, {"xcon", none}, {"a.con", none},
		{" CON", none}, {"", none},
	} {
		a, e := windowsDeviceName(c.name)
		got := none
		switch {
		case a && e:
			t.Fatalf("%q: both always and with an extension", c.name)
		case a:
			got = always
		case e:
			got = withExt
		}
		assert.Equal(t, c.want, got, "%q", c.name)
	}
}

// TestWindowsDirTrailRule pins, on every platform, the directory names
// Windows makes one way and opens a file under another, with the names it
// gives each (#2092 review, L2). A single final dot is dropped both ways, so
// it is left alone; two or more are kept when a file under it is opened, as
// TestWindowsDirTrailRule_AsRootNameReadsIt found on Windows.
func TestWindowsDirTrailRule(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"d", ""},
		{"d.", ""},
		{"d.x", ""},
		{"a.b.", ""},
		{" d", ""},
		{"d ", `ends in " ": Windows makes it as "d", but looks for a file under it in "d "`},
		{"d  ", `ends in "  ": Windows makes it as "d", but looks for a file under it in "d  "`},
		{"d..", `ends in "..": Windows makes it as "d", but looks for a file under it in "d.."`},
		{"d...", `ends in "...": Windows makes it as "d", but looks for a file under it in "d..."`},
		{"d .", `ends in " .": Windows makes it as "d", but looks for a file under it in "d "`},
		{"d. ", `ends in ". ": Windows makes it as "d", but looks for a file under it in "d. "`},
		{"d. .", `ends in ". .": Windows makes it as "d", but looks for a file under it in "d. "`},
		{"d ..", `ends in " ..": Windows makes it as "d", but looks for a file under it in "d .."`},
		{"d.. ", `ends in ".. ": Windows makes it as "d", but looks for a file under it in "d.. "`},
		{"...", "is only dots and spaces, which Windows drops when it makes a directory"},
		{". .", "is only dots and spaces, which Windows drops when it makes a directory"},
		{" ", "is only dots and spaces, which Windows drops when it makes a directory"},
	} {
		assert.Equal(t, c.want, windowsDirTrailRule(c.name), "%q", c.name)
	}
}

// TestBackslashName pins, on every platform, which name of a Linux or macOS
// path that a restore writes holds a backslash (#2092 review, L1): one of
// the names restored, the last of the path, not one of its root.
func TestBackslashName(t *testing.T) {
	for _, c := range []struct {
		path     string
		restored int
		want     string
		dir      bool
	}{
		{"/src/a.txt", 1, "", false},
		{`/src/a\b.txt`, 2, `a\b.txt`, false},
		{`/src/x\y/f.txt`, 3, `x\y`, true},
		{`/src/d/x\y/f.txt`, 4, `x\y`, true},
		{`/sr\c/f.txt`, 1, "", false},                // the root's own name
		{`/src/x\y/f.txt`, 1, "", false},             // --flatten, of a directory's
		{`/src/a\b.txt`, 1, `a\b.txt`, false},        // --flatten, of the file's
		{`/src/./d/../a\b.txt`, 3, `a\b.txt`, false}, // dot names aren't restored
		{`/src/a\b.txt/`, 2, `a\b.txt`, false},       // nor empty ones
		{`rel\x/f.txt`, 3, `rel\x`, true},
	} {
		name, dir := backslashName(c.path, c.restored)
		assert.Equal(t, c.want, name, "%q", c.path)
		assert.Equal(t, c.dir, dir, "%q", c.path)
	}
}

// TestWindowsUnwritable pins the error's form: the path, the name, the rule,
// and a way to restore it, which offers --flatten only for a directory's
// name, and only to a restore that has --flatten.
func TestWindowsUnwritable(t *testing.T) {
	rule := windowsDirTrailRule("d ")
	err := windowsUnwritable("/src/d /f.txt", "d ", rule, true, true)
	assert.EqualError(t, err, `refusing to restore "/src/d /f.txt": Windows can't create it: the directory name "d " `+
		`ends in " ": Windows makes it as "d", but looks for a file under it in "d "; `+
		`restore it with --flatten, which leaves its directories out, or on Linux or macOS`)
	err = windowsUnwritable("/src/d /f.txt", "d ", rule, true, false)
	assert.EqualError(t, err, `refusing to restore "/src/d /f.txt": Windows can't create it: the directory name "d " `+
		`ends in " ": Windows makes it as "d", but looks for a file under it in "d "; restore it on Linux or macOS`,
		"shell and browse have no --flatten")
	err = windowsUnwritable("/src/CON", "CON", windowsDeviceRule, false, true)
	assert.EqualError(t, err, `refusing to restore "/src/CON": Windows can't create it: the file name "CON" is one `+
		`Windows reserves for a device (CON, PRN, AUX, NUL, COM1-9, COM¹-³, LPT1-9, LPT¹-³, CONIN$ or CONOUT$, with `+
		`any spaces or dots after it, and before Windows 11 with an extension too); restore it on Linux or macOS`)
	assert.NotContains(t, err.Error(), "--flatten", "--flatten doesn't change a file's own name")
}
