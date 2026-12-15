package repl

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSplitLine pins the splitter #2366 item 2 adds to the archive shell, and
// the #2411 review to this REPL, as a POSIX shell splits a line. The #2411
// review's round 2: any Unicode white space outside quotes separates words,
// as strings.Fields did, so a pasted no-break space at the end of a line
// isn't part of its last word.
func TestSplitLine(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"ls", []string{"ls"}},
		{"  get  a.txt \t dest  ", []string{"get", "a.txt", "dest"}},
		{`cat "my file.txt"`, []string{"cat", "my file.txt"}},
		{`cat 'my file.txt'`, []string{"cat", "my file.txt"}},
		{`cat my\ file.txt`, []string{"cat", "my file.txt"}},
		{`cat a"b c"d`, []string{"cat", "ab cd"}},
		{`cat 'a'"b"\c`, []string{"cat", "abc"}},
		{`cat "say \"hi\".txt"`, []string{"cat", `say "hi".txt`}},
		{`cat "back\\slash"`, []string{"cat", `back\slash`}},
		{`cat "C:\data\x.txt"`, []string{"cat", `C:\data\x.txt`}},
		{`cat 'it\''s'`, []string{"cat", `it\s`}},
		{`cat "it's"`, []string{"cat", "it's"}},
		{`cat 'say "hi"'`, []string{"cat", `say "hi"`}},
		{`cat ""`, []string{"cat", ""}},
		{`cat '' x`, []string{"cat", "", "x"}},
		{`cat \\`, []string{"cat", `\`}},
		{`find *.csv`, []string{"find", "*.csv"}},
		{`find \*.csv`, []string{"find", "*.csv"}},
		{"cat données/été.txt", []string{"cat", "données/été.txt"}},
		{`cat "données/é té.txt"`, []string{"cat", "données/é té.txt"}},
		{`cat \é.txt`, []string{"cat", "é.txt"}},
		{"", nil},
		{"   ", nil},
		// Unicode white space separates, unless quoted or escaped.
		{"cat a.txt\u00a0", []string{"cat", "a.txt"}},
		{"cat\u3000a.txt\u2003b.txt", []string{"cat", "a.txt", "b.txt"}},
		{"cat \"a\u00a0b\"", []string{"cat", "a\u00a0b"}},
		{"cat 'a\u00a0b'", []string{"cat", "a\u00a0b"}},
		{"cat a\\\u00a0b", []string{"cat", "a\u00a0b"}},
		{"\u00a0\u00a0", nil},
	} {
		t.Run(tc.line, func(t *testing.T) {
			got, err := splitLine(tc.line, false)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	for line, want := range map[string]string{
		`cat "open`:   `unterminated " quote`,
		`cat 'open`:   `unterminated ' quote`,
		`cat "a\"`:    `unterminated " quote`,
		`cat trail\`:  "the line ends with a backslash",
		`cat 'a' "b`:  `unterminated " quote`,
		`cat "a" 'b"`: `unterminated ' quote`,
	} {
		t.Run("refused: "+line, func(t *testing.T) {
			got, err := splitLine(line, false)
			require.Error(t, err, "%q", got)
			assert.Contains(t, err.Error(), want)
		})
	}
}

// TestSplitLine_Windows pins the #2411 review's round 2: the POSIX escape
// took the backslashes out of every unquoted Windows path, so in the REPL
// `restore s3://… C:\restore` restored into the drive-relative C:restore, under
// the working directory, and the archive shell's `get FILE C:\dest` did the
// same. On Windows a backslash is a path separator: it is kept as written,
// except before a double quote, as CommandLineToArgvW reads one. Quotes
// still group words.
func TestSplitLine_Windows(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{`restore s3://b/uploads/ID C:\restore`, []string{"restore", "s3://b/uploads/ID", `C:\restore`}},
		{`upload C:\Users\me\data s3://b/p`, []string{"upload", `C:\Users\me\data`, "s3://b/p"}},
		{`upload \\nas\share\data s3://b/p`, []string{"upload", `\\nas\share\data`, "s3://b/p"}},
		{`get a.txt C:\dest\`, []string{"get", "a.txt", `C:\dest\`}},
		{`get a.txt "C:\my dest\x.txt"`, []string{"get", "a.txt", `C:\my dest\x.txt`}},
		{`get a.txt 'C:\my dest'`, []string{"get", "a.txt", `C:\my dest`}},
		{`get a.txt "C:\my dest\\"`, []string{"get", "a.txt", `C:\my dest\`}},
		{`cat "say \"hi\".txt"`, []string{"cat", `say "hi".txt`}},
		{`cat a\"b`, []string{"cat", `a"b`}},
		{`cat a\\\"b`, []string{"cat", `a\"b`}},
		{`cat "a b"c`, []string{"cat", "a bc"}},
		{`cat my\ file.txt`, []string{"cat", `my\`, "file.txt"}},
		{`cat ""`, []string{"cat", ""}},
		{"cat C:\\data\\a.txt\u00a0", []string{"cat", `C:\data\a.txt`}},
		{"", nil},
	} {
		t.Run(tc.line, func(t *testing.T) {
			got, err := splitLine(tc.line, true)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	for line, want := range map[string]string{
		`cat "open`:           `unterminated " quote`,
		`cat 'open`:           `unterminated ' quote`,
		`get a "C:\my dest\"`: `unterminated " quote`,
	} {
		t.Run("refused: "+line, func(t *testing.T) {
			got, err := splitLine(line, true)
			require.Error(t, err, "%q", got)
			assert.Contains(t, err.Error(), want)
		})
	}
}

// TestSplitLine_ByOS: SplitLine reads a backslash as this OS does.
func TestSplitLine_ByOS(t *testing.T) {
	got, err := SplitLine(`get a.txt C:\dest`)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		assert.Equal(t, []string{"get", "a.txt", `C:\dest`}, got)
	} else {
		assert.Equal(t, []string{"get", "a.txt", "C:dest"}, got)
	}
}
