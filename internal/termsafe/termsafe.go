// Package termsafe makes text safe to write to a terminal: no character in
// it can act on the terminal, as a terminal escape (ESC, or the C1 CSI
// U+009B) clears the screen or rewrites what it shows, a carriage return or
// a backspace overwrites a line, and a bidi override reorders it
// (https://github.com/scttfrdmn/cargoship/issues/2815). Bucket names, keys
// and upload IDs that the CLI prints come from manifests and listings, which
// anyone who may store objects under a prefix writes.
//
// Printable characters, the space, newline and tab are kept. Each other
// character is written as an escape:
//   - the C0 controls as Go writes them (\r, \b, \a, \f, \v, and \x1b for
//     ESC);
//   - DEL, the C1 controls and every other character that doesn't print (a
//     bidi override, a zero-width character, a line separator) as \uXXXX,
//     or as two \uXXXX of its UTF-16 surrogate pair above U+FFFF;
//   - each byte no UTF-8 character starts with as \xNN.
//
// encoding/json never writes a raw C0 control or invalid UTF-8, and writes
// every other character it doesn't escape as a \uXXXX it would read back.
// So a JSON document stays valid JSON through this package, and decodes to
// the same strings.
//
// A backslash is kept as it is, since paths, help text and man pages hold
// them. So a printed \x1b may be that text, not an escape: where a value
// must be told apart from another, quote it (%q) too.
package termsafe

import (
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const hex = "0123456789abcdef"

// String returns s with each character that could act on a terminal written
// as an escape (the package's rule). It returns s itself when it holds none.
func String(s string) string {
	i := firstUnsafe([]byte(s))
	if i < 0 {
		return s
	}
	return string(appendSafe([]byte(s[:i]), []byte(s[i:])))
}

// Line returns s as String does, with the newline and the tab written as
// escapes too (\n, \t): s made safe to show as one line, as a list item, a
// table cell or a heading is. A newline String keeps would start a line of
// the name's own, which can pass for another entry: a second file in a list
// the user approves, or a row of its own in a table.
func Line(s string) string {
	s = String(s)
	if !strings.ContainsAny(s, "\n\t") {
		return s
	}
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(s)
}

// LineFor returns s as Line does when w is one Writer returned, as stdout's
// is on a terminal and stderr's always is (Filter), and s itself otherwise
// (https://github.com/scttfrdmn/cargoship/issues/2879). It is for a name or
// a key printed to w as a row of a list, a table cell or an item of a list
// the user approves, where a newline the Writer keeps would start a row of
// the name's own. Piped, stdout is data, and keeps the name's bytes, as it
// keeps all else.
func LineFor(w io.Writer, s string) string {
	if _, ok := w.(*writer); ok {
		return Line(s)
	}
	return s
}

// Writer returns w with every Write made terminal-safe (String's rule). A
// Write that ends partway through a character holds those bytes, at most
// three, and the next Write writes them with the bytes it starts with. So
// however the bytes are split across Writes, the Writer writes what String
// returns for all of them, once Flush has written what it still holds: a
// UTF-8 character, or a JSON document, cut by a buffer's boundary is written
// whole. A Writer passed to it is returned as it is, and so is the one
// Writer of a file Filter was given. It may be written from several
// goroutines at once.
func Writer(w io.Writer) io.Writer {
	if _, ok := w.(*writer); ok {
		return w
	}
	if f, ok := w.(*os.File); ok {
		if s, ok := filtered.Load(f); ok {
			return s.(*writer)
		}
	}
	return &writer{w: w}
}

// Raw returns the writer under w when w is one Writer returned, and w
// otherwise. It is for the CLI's own control sequences, as a progress
// line's \r\033[K or a style's colors, whose text must be made safe with
// String first. A write to it goes before the bytes w holds.
func Raw(w io.Writer) io.Writer {
	if s, ok := w.(*writer); ok {
		return s.w
	}
	return w
}

// Flush writes the bytes w holds, of a character no Write has completed,
// each as \xNN, when w is one Writer returned; for any other writer it does
// nothing. It is for the end of the output.
func Flush(w io.Writer) error {
	s, ok := w.(*writer)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == 0 {
		return nil
	}
	if _, err := s.w.Write(appendSafe(nil, s.held[:s.n])); err != nil {
		return err
	}
	s.n = 0
	return nil
}

// writer is the io.Writer Writer returns.
type writer struct {
	mu   sync.Mutex
	w    io.Writer
	held [utf8.UTFMax - 1]byte // the start of a character the last Write ended in
	n    int                   // the bytes of held in use
}

// Write writes p to w, made terminal-safe, after the bytes it holds, and
// holds the bytes of a character p ends partway through. It returns len(p)
// once w has taken the rest. When w fails, it holds what it held before,
// so p can be written again.
func (s *writer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := p
	if s.n > 0 {
		data = append(s.held[:s.n:s.n], p...)
	}
	end := partialStart(data)
	if end > 0 {
		out := data[:end]
		if i := firstUnsafe(out); i >= 0 {
			out = appendSafe(append(make([]byte, 0, end+16), out[:i]...), out[i:])
		}
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	s.n = copy(s.held[:], data[end:])
	return len(p), nil
}

// partialStart is the index in p where a character that p ends partway
// through starts, or len(p) when p ends with a whole character, or with a
// byte no character starts with, which appendSafe writes as \xNN.
func partialStart(p []byte) int {
	for i := len(p) - 1; i >= 0 && i >= len(p)-(utf8.UTFMax-1); i-- {
		if !utf8.RuneStart(p[i]) {
			continue
		}
		if !utf8.FullRune(p[i:]) {
			return i
		}
		break
	}
	return len(p)
}

// firstUnsafe is the index in p of the first byte that appendSafe escapes,
// or -1 when there is none.
func firstUnsafe(p []byte) int {
	for i := 0; i < len(p); {
		b := p[i]
		if b < utf8.RuneSelf {
			if !safeASCII(b) {
				return i
			}
			i++
			continue
		}
		r, n := utf8.DecodeRune(p[i:])
		if r == utf8.RuneError && n == 1 || !unicode.IsPrint(r) {
			return i
		}
		i += n
	}
	return -1
}

// safeASCII reports whether b, an ASCII byte, is written as it is: a
// printable character, the space, newline or tab.
func safeASCII(b byte) bool {
	return b >= ' ' && b < 0x7f || b == '\n' || b == '\t'
}

// appendSafe appends p to dst, made terminal-safe.
func appendSafe(dst, p []byte) []byte {
	for i := 0; i < len(p); {
		b := p[i]
		if b < utf8.RuneSelf {
			i++
			switch {
			case safeASCII(b):
				dst = append(dst, b)
			case b == 0x7f:
				dst = appendU(dst, 0x7f)
			default:
				dst = appendC0(dst, b)
			}
			continue
		}
		r, n := utf8.DecodeRune(p[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			dst = append(dst, '\\', 'x', hex[b>>4], hex[b&0xf])
		case unicode.IsPrint(r):
			dst = append(dst, p[i:i+n]...)
		case r > 0xffff:
			r1, r2 := utf16.EncodeRune(r)
			dst = appendU(appendU(dst, r1), r2)
		default:
			dst = appendU(dst, r)
		}
		i += n
	}
	return dst
}

// appendC0 appends b, a C0 control other than newline and tab, as Go
// escapes it.
func appendC0(dst []byte, b byte) []byte {
	switch b {
	case '\a':
		return append(dst, '\\', 'a')
	case '\b':
		return append(dst, '\\', 'b')
	case '\f':
		return append(dst, '\\', 'f')
	case '\r':
		return append(dst, '\\', 'r')
	case '\v':
		return append(dst, '\\', 'v')
	}
	return append(dst, '\\', 'x', hex[b>>4], hex[b&0xf])
}

// appendU appends r, at most U+FFFF, as \uXXXX.
func appendU(dst []byte, r rune) []byte {
	return append(dst, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
}
