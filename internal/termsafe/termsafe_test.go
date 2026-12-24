package termsafe

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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

// TestLine_WritesANameAsOneLine pins Line, for a value shown on one line
// (#2815's TUI review): String's rule, and the newline and tab escaped too,
// so a name can't start a line that passes for another entry.
func TestLine_WritesANameAsOneLine(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "data/a.txt", "data/a.txt"},
		{"a forged entry", "a.txt\n  · /home/u/.ssh/authorized_keys", `a.txt\n  · /home/u/.ssh/authorized_keys`},
		{"a tab", "a\tb", `a\tb`},
		{"a line's end", "a\r\n", `a\r\n`},
		{"String's escapes", "id\x1b[2J\u202e\n", `id\x1b[2J\u202e\n`},
		{"a backslash is kept", `C:\n`, `C:\n`},
		{"printable runes", "日本 🚢", "日本 🚢"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Line(tt.in))
		})
	}
}

// TestLineFor_WritesANameAsOneLineOnATerminal pins LineFor (#2879): Line's
// rule for a Writer, which is what a terminal is written through, and the
// name as it is for any other writer, as piped stdout is.
func TestLineFor_WritesANameAsOneLineOnATerminal(t *testing.T) {
	const name = "a.txt\n  - s3://b/evil\tx\x1b[2J"
	var buf bytes.Buffer
	w := Writer(&buf)
	assert.Equal(t, Line(name), LineFor(w, name), "a Writer")
	assert.Equal(t, `a.txt\n  - s3://b/evil\tx\x1b[2J`, LineFor(w, name))
	assert.Equal(t, name, LineFor(&buf, name), "another writer")
	assert.Equal(t, name, LineFor(Raw(w), name), "the writer under a Writer")
	assert.Equal(t, "plain", LineFor(w, "plain"))
}

// TestWriter_WritesWhatStringReturns checks that the Writer writes what
// String returns for all the bytes it was given, however they were split:
// a character a Write ends partway through is held, written whole once the
// next Write completes it, as \xNN when it doesn't, and by Flush at the end.
func TestWriter_WritesWhatStringReturns(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{"whole writes", []string{"plain\n", "id\x1b[2J\n"}, "plain\n" + `id\x1b[2J` + "\n"},
		{"a character split", []string{"a\xe2", "\x82\xac\n"}, "a€\n"},
		{"split in three", []string{"\xf0\x9f", "\x9a", "\xa2"}, "🚢"},
		{"a split C1 control", []string{"\xc2", "\x9b2J"}, `\u009b2J`},
		{"a split bidi override", []string{"\xe2\x80", "\xae"}, `\u202e`},
		{"not completed", []string{"\xe2\x82", "A"}, `\xe2\x82A`},
		{"not completed by a write that starts another", []string{"\xe2", "\xe2\x82\xac"}, `\xe2€`},
		{"held across an empty write", []string{"\xe2", "", "\x82\xac"}, "€"},
		{"held to the end", []string{"ok\xe2\x82"}, `ok\xe2\x82`},
		{"a byte no character starts with isn't held", []string{"\x82", "\xac"}, `\x82\xac`},
		{"nor a start no byte can complete", []string{"\xe0\x80", "\x80"}, `\xe0\x80\x80`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := Writer(&buf)
			all := ""
			for _, p := range tt.writes {
				n, err := w.Write([]byte(p))
				require.NoError(t, err)
				assert.Equal(t, len(p), n, "%q", p)
				all += p
			}
			require.NoError(t, Flush(w))
			assert.Equal(t, tt.want, buf.String())
			assert.Equal(t, String(all), buf.String())
			require.NoError(t, Flush(w))
			assert.Equal(t, tt.want, buf.String(), "a second Flush writes nothing")
		})
	}

	var buf bytes.Buffer
	w := Writer(&buf)
	assert.Same(t, w, Writer(w), "a Writer isn't wrapped again")
	assert.Same(t, &buf, Raw(w), "Raw unwraps a Writer")
	assert.Same(t, &buf, Raw(&buf), "and returns any other writer as it is")
	assert.NoError(t, Flush(&buf), "Flush does nothing to any other writer")
}

// TestWriter_IsSafeFromSeveralGoroutines writes one Writer from several
// goroutines at once, for the race detector.
func TestWriter_IsSafeFromSeveralGoroutines(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	w := Writer(lockedBuffer{&mu, &buf})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_, _ = w.Write([]byte("\x1b"))
			}
		}()
	}
	wg.Wait()
	require.NoError(t, Flush(w))
	assert.Equal(t, strings.Repeat(`\x1b`, 800), buf.String())
}

// lockedBuffer is a bytes.Buffer written under mu.
type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (l lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) {
	return 0, errors.New("cargoship-test 2815: write failed")
}

// TestWriter_ReturnsTheWritersError checks that a failed write returns the
// error, and no count of what it took, on both paths, and that the bytes a
// Writer held are held still, so the write can be made again.
func TestWriter_ReturnsTheWritersError(t *testing.T) {
	for _, p := range []string{"plain", "id\x1b[2J"} {
		n, err := Writer(failWriter{}).Write([]byte(p))
		assert.Error(t, err, "%q", p)
		assert.Zero(t, n, "%q", p)
	}

	fw := &failingAfter{}
	w := Writer(fw)
	_, err := w.Write([]byte("a\xe2"))
	require.NoError(t, err)
	fw.fail = true
	_, err = w.Write([]byte("\x82\xac"))
	require.Error(t, err)
	assert.Error(t, Flush(w), "Flush returns the writer's error")
	fw.fail = false
	_, err = w.Write([]byte("\x82\xac"))
	require.NoError(t, err)
	assert.Equal(t, "a€", fw.buf.String())
}

// failingAfter is a bytes.Buffer whose writes fail while fail is set.
type failingAfter struct {
	buf  bytes.Buffer
	fail bool
}

func (f *failingAfter) Write(p []byte) (int, error) {
	if f.fail {
		return 0, errors.New("cargoship-test 2815: write failed")
	}
	return f.buf.Write(p)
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
// it is s itself when s needs no escape, and that the Writer writes the same;
// and that Line returns no newline or tab either.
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
		line := Line(s)
		if !safeOutput(line) || strings.ContainsAny(line, "\n\t") {
			t.Fatalf("Line(%q) = %q, which holds a character it escapes", s, line)
		}
		if safeOutput(s) && !strings.ContainsAny(s, "\n\t") && line != s {
			t.Fatalf("Line(%q) = %q, though it needs no escape", s, line)
		}
		var buf bytes.Buffer
		w := Writer(&buf)
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
		if err := Flush(w); err != nil {
			t.Fatal(err)
		}
		if buf.String() != got {
			t.Fatalf("the Writer wrote %q for %q, String %q", buf.String(), s, got)
		}
	})
}

// FuzzWriter_KeepsJSON checks the package's promise for --json: a document
// encoding/json writes, split across Writes where cuts says, as a buffer's
// boundary may split it, stays valid JSON through the Writer, decodes to the
// same strings, and is what String returns for it.
func FuzzWriter_KeepsJSON(f *testing.F) {
	for _, s := range []string{"", "plain", "id\x1b[2J", "\u009b", "\u202e\u2066", "\x7f", "\xff", "a\U000E0001b",
		"\u2028", "日本"} {
		f.Add(s, []byte{})
		f.Add(s, []byte{9, 1, 1, 1})
	}
	f.Fuzz(func(t *testing.T, s string, cuts []byte) {
		doc, err := json.Marshal(map[string]any{"key": s, "keys": []string{s, s + "x"}})
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		w := Writer(&buf)
		rest := doc
		for _, c := range cuts {
			n := min(int(c), len(rest))
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if _, err := w.Write(rest); err != nil {
			t.Fatal(err)
		}
		if err := Flush(w); err != nil {
			t.Fatal(err)
		}
		if buf.String() != String(string(doc)) {
			t.Fatalf("split at %v, the Writer wrote %q for %s, String %q", cuts, buf.Bytes(), doc, String(string(doc)))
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
