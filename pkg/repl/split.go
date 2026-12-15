package repl

import (
	"errors"
	"strings"
)

// SplitLine splits a shell command line into words as a POSIX shell does
// (#2366), for the archive shell (cargoship shell S3_URL) and this REPL. Both
// split on white space alone, so no path with a space could be named.
//
// White space separates words; '…' keeps everything in it as written; "…"
// does too, but for \" and \\, which stand for " and \; and outside quotes a
// backslash keeps the character after it as written. Quotes join what they
// hold to the word around them, and "" is an empty word. Nothing is
// expanded: no variables, ~ or globs. An unterminated quote, or a backslash
// with nothing after it, is an error.
func SplitLine(line string) ([]string, error) {
	var words []string
	var w strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			if inWord {
				words = append(words, w.String())
				w.Reset()
				inWord = false
			}
		case '\\':
			if i+1 == len(line) {
				return nil, errors.New("the line ends with a backslash, which escapes nothing: put \\\\ for one")
			}
			i++
			w.WriteByte(line[i])
			inWord = true
		case '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated ' quote: close it with another '")
			}
			w.WriteString(line[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case '"':
			closed := false
			for i++; i < len(line); i++ {
				if line[i] == '"' {
					closed = true
					break
				}
				if line[i] == '\\' && i+1 < len(line) && (line[i+1] == '"' || line[i+1] == '\\') {
					i++
				}
				w.WriteByte(line[i])
			}
			if !closed {
				return nil, errors.New(`unterminated " quote: close it with another "`)
			}
			inWord = true
		default:
			w.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, w.String())
	}
	return words, nil
}
