package repl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSplitLine pins the splitter #2366 item 2 adds to the archive shell, and
// the #2411 review to this REPL.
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
		{"", nil},
		{"   ", nil},
	} {
		t.Run(tc.line, func(t *testing.T) {
			got, err := SplitLine(tc.line)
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
			got, err := SplitLine(line)
			require.Error(t, err, "%q", got)
			assert.Contains(t, err.Error(), want)
		})
	}
}
