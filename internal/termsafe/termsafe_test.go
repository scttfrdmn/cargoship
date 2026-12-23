package termsafe

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestString_EscapesWhatCanActOnATerminal pins #2815's rule: printable
// characters, the space, newline and tab are kept, and each other character
// is written as an escape.
func TestString_EscapesWhatCanActOnATerminal(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"plain", "s3://bucket/data/uploads/20261222-abc/x.txt", "s3://bucket/data/uploads/20261222-abc/x.txt"},
		{"newline and tab", "a\tb\nc", "a\tb\nc"},
		{"a clear screen", "id\x1b[2Jx", `id\x1b[2Jx`},
		{"an OSC 8 hyperlink", "\x1b]8;;http://x\x1b\\here\x1b]8;;\x1b\\", `\x1b]8;;http://x\x1b\here\x1b]8;;\x1b\`},
		{"the C1 CSI", "id\u009b2J", `id\u009b2J`},
		{"DEL", "a\x7fb", `a\u007fb`},
		{"NUL", "a\x00b", `a\x00b`},
		{"BEL, BS, CR, VT, FF", "\a\b\r\v\f", `\a\b\r\v\f`},
		{"a carriage return that overwrites the line", "evil\rOK: verified", `evil\rOK: verified`},
		{"a bidi override", "abc\u202edcba", `abc\u202edcba`},
		{"a bidi isolate", "a\u2066b\u2069", `a\u2066b\u2069`},
		{"a zero-width space", "a\u200bb", `a\u200bb`},
		{"a line separator", "a\u2028b", `a\u2028b`},
		{"a no-break space", "a\u00a0b", `a\u00a0b`},
		{"an astral format character", "a\U000E0001b", `a\udb40\udc01b`},
		{"a byte no character starts with", "a\xffb", `a\xffb`},
		{"a cut-off character", "a\xe2\x82", `a\xe2\x82`},
		{"emoji, CJK and a combining mark", "🚢 日本 é ⚠️", "🚢 日本 é ⚠️"},
		{"a backslash is kept", `C:\Users\x1b`, `C:\Users\x1b`},
		{"U+FFFD itself is kept", "a\uFFFDb", "a\uFFFDb"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, String(tc.in))
		})
	}
}

// TestWriter_WritesWhatStringReturns checks the Writer against String, and
// that it returns len(p), keeps no state between writes, isn't wrapped
// twice, and that Raw unwraps it.
func TestWriter_WritesWhatStringReturns(t *testing.T) {
	var buf bytes.Buffer
	w := Writer(&buf)
	for _, p := range []string{"plain\n", "id\x1b[2J\n", "\xe2", "\x82\xac\n"} {
		n, err := w.Write([]byte(p))
		require.NoError(t, err)
		assert.Equal(t, len(p), n, "%q", p)
	}
	assert.Equal(t, "plain\n"+`id\x1b[2J`+"\n"+`\xe2\x82\xac`+"\n", buf.String(),
		"a character split across writes is written as its bytes")

	assert.Equal(t, w, Writer(w), "a Writer isn't wrapped again")
	assert.Same(t, &buf, Raw(w), "Raw unwraps a Writer")
	assert.Same(t, &buf, Raw(&buf), "and returns any other writer as it is")
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) {
	return 0, errors.New("cargoship-test 2815: write failed")
}

// TestWriter_ReturnsTheWritersError checks that a failed write returns the
// error, and no count of what it took, on both paths.
func TestWriter_ReturnsTheWritersError(t *testing.T) {
	for _, p := range []string{"plain", "id\x1b[2J"} {
		n, err := Writer(failWriter{}).Write([]byte(p))
		assert.Error(t, err, "%q", p)
		assert.Zero(t, n, "%q", p)
	}
}

// safeOutput reports whether s, String's output, holds no character it
// escapes: every one is printable, the space, newline or tab.
func safeOutput(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r != '\n' && r != '\t' && !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// FuzzString checks that nothing String returns can act on a terminal, that
// it is s itself when s needs no escape, and that the Writer writes the same.
func FuzzString(f *testing.F) {
	for _, s := range []string{"", "plain", "id\x1b[2J", "\u009b", "\u202e", "\x7f", "\xff\xfe", "🚢\r\n", "\U000E0001"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got := String(s)
		if !safeOutput(got) {
			t.Fatalf("String(%q) = %q, which holds a character it escapes", s, got)
		}
		if safeOutput(s) && got != s {
			t.Fatalf("String(%q) = %q, though it needs no escape", s, got)
		}
		var buf bytes.Buffer
		if _, err := Writer(&buf).Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
		if buf.String() != got {
			t.Fatalf("the Writer wrote %q for %q, String %q", buf.String(), s, got)
		}
	})
}

// FuzzWriter_KeepsJSON checks the package's promise for --json: a document
// encoding/json writes stays valid JSON through the Writer, and decodes to
// the same strings.
func FuzzWriter_KeepsJSON(f *testing.F) {
	for _, s := range []string{"", "plain", "id\x1b[2J", "\u009b", "\u202e\u2066", "\x7f", "\xff", "a\U000E0001b",
		"\u2028"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		doc, err := json.Marshal(map[string]any{"key": s, "keys": []string{s, s + "x"}})
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := Writer(&buf).Write(doc); err != nil {
			t.Fatal(err)
		}
		if !json.Valid(buf.Bytes()) {
			t.Fatalf("%s is no longer JSON through the Writer: %s", doc, buf.Bytes())
		}
		var want, got any
		if err := json.Unmarshal(doc, &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !assert.ObjectsAreEqual(want, got) {
			t.Fatalf("%s decodes to %v through the Writer, %v without", doc, got, want)
		}
	})
}
