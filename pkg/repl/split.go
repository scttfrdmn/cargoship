package repl

import (
	"errors"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SplitLine splits a shell command line into words (#2366), for the archive
// shell (cargoship shell S3_URL) and this REPL. Both split on white space
// alone, so no path with a space could be named.
//
// White space (any Unicode space) separates words; '…' keeps everything in
// it as written; "…" does too, but for the backslash escapes below. Quotes
// join what they hold to the word around them, and "" is an empty word.
// Nothing is expanded: no variables, ~ or globs. An unterminated quote is an
// error.
//
// A backslash is read as this OS's shell reads it. Elsewhere than on
// Windows, as a POSIX shell does: outside quotes it keeps the character after
// it as written (one with nothing after it is an error), and in "…" \" and \\
// stand for " and \. On Windows, where it separates a path (#2411 review), as
// CommandLineToArgvW does: it is kept as written, except in a run of them
// before a double quote, where each pair stands for one, and an odd one left
// makes the quote part of the word, as \" does.
func SplitLine(line string) ([]string, error) {
	return splitLine(line, runtime.GOOS == "windows")
}

// splitLine is SplitLine, reading a backslash as Windows does when windows is
// set, and as a POSIX shell does otherwise.
func splitLine(line string, windows bool) ([]string, error) {
	var words []string
	var w strings.Builder
	inWord := false
	for i := 0; i < len(line); {
		r, size := utf8.DecodeRuneInString(line[i:])
		switch {
		case r == '\\' && windows:
			i = windowsBackslashes(&w, line, i)
			inWord = true
		case r == '\\':
			if i+1 == len(line) {
				return nil, errors.New("the line ends with a backslash, which escapes nothing: put \\\\ for one")
			}
			_, n := utf8.DecodeRuneInString(line[i+1:])
			w.WriteString(line[i+1 : i+1+n])
			i += 1 + n
			inWord = true
		case unicode.IsSpace(r):
			if inWord {
				words = append(words, w.String())
				w.Reset()
				inWord = false
			}
			i += size
		case r == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated ' quote: close it with another '")
			}
			w.WriteString(line[i+1 : i+1+end])
			i += end + 2
			inWord = true
		case r == '"':
			next, err := doubleQuoted(&w, line, i+1, windows)
			if err != nil {
				return nil, err
			}
			i = next
			inWord = true
		default:
			w.WriteString(line[i : i+size])
			i += size
			inWord = true
		}
	}
	if inWord {
		words = append(words, w.String())
	}
	return words, nil
}

// doubleQuoted writes to w the "…" section of line that starts at i, just
// past its opening quote, and returns the index just past its closing one.
func doubleQuoted(w *strings.Builder, line string, i int, windows bool) (int, error) {
	for i < len(line) {
		switch c := line[i]; {
		case c == '"':
			return i + 1, nil
		case c == '\\' && windows:
			i = windowsBackslashes(w, line, i)
		case c == '\\' && i+1 < len(line) && (line[i+1] == '"' || line[i+1] == '\\'):
			w.WriteByte(line[i+1])
			i += 2
		default:
			w.WriteByte(c)
			i++
		}
	}
	return 0, errors.New(`unterminated " quote: close it with another "`)
}

// windowsBackslashes writes to w the run of backslashes in line that starts
// at i, as CommandLineToArgvW reads it, and returns the index of what follows
// it. A run is kept as written, unless a double quote follows it: then each
// pair stands for one backslash, and an odd one left makes the quote part of
// the word. After an even run the quote is left for the caller, to open or
// close a quoted section.
func windowsBackslashes(w *strings.Builder, line string, i int) int {
	n := 0
	for i+n < len(line) && line[i+n] == '\\' {
		n++
	}
	i += n
	if i == len(line) || line[i] != '"' {
		w.WriteString(strings.Repeat(`\`, n))
		return i
	}
	w.WriteString(strings.Repeat(`\`, n/2))
	if n%2 == 1 {
		w.WriteByte('"')
		i++
	}
	return i
}
