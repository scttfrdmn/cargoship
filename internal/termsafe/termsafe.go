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

// Writer returns w with every Write made terminal-safe (String's rule). It
// keeps no state between writes: a character split across two writes is
// written as the bytes it is made of, each as \xNN. A Writer passed to it
// is returned as it is.
func Writer(w io.Writer) io.Writer {
	if _, ok := w.(writer); ok {
		return w
	}
	return writer{w: w}
}

// Raw returns the writer under w when w is one Writer returned, and w
// otherwise. It is for the CLI's own control sequences, as a progress
// line's \r\033[K or a style's colors, whose text must be made safe with
// String first.
func Raw(w io.Writer) io.Writer {
	if s, ok := w.(writer); ok {
		return s.w
	}
	return w
}

// writer is the io.Writer Writer returns.
type writer struct{ w io.Writer }

// Write writes p to w, made terminal-safe. It returns len(p) once w has
// taken all of it.
func (s writer) Write(p []byte) (int, error) {
	i := firstUnsafe(p)
	if i < 0 {
		return s.w.Write(p)
	}
	out := appendSafe(append(make([]byte, 0, len(p)+16), p[:i]...), p[i:])
	if _, err := s.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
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
