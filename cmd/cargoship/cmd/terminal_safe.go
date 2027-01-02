package cmd

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// terminalSafe is s with each character that doesn't print but a space,
// such as a terminal escape or a newline, written as Go escapes it
// (strconv.QuoteRune), and each byte no character starts with as %q writes
// it, so a refusal that names a key or an upload ID that anyone who may
// store objects under the prefix wrote can't act on the terminal (the #2774
// review, finding 2). What a refusal quotes is safe already; this is for
// what it names as it is, such as an upload ID.
func terminalSafe(s string) string {
	var b strings.Builder
	changed := false
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1: // a byte no character starts with, as %q writes it
			_, _ = fmt.Fprintf(&b, `\x%02x`, s[i])
			changed = true
		case r == ' ' || unicode.IsPrint(r):
			b.WriteString(s[i : i+n])
		default:
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			changed = true
		}
		i += n
	}
	if !changed {
		return s
	}
	return b.String()
}

// counted is n, then one for n of 1, else many: "1 object", "2 objects".
func counted(n int, one, many string) string {
	return fmt.Sprintf("%d %s", n, plural(n, one, many))
}
