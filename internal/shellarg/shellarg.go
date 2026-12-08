// Package shellarg quotes an argument for a POSIX shell, so a command a
// message names can be pasted as it is.
package shellarg

import (
	"regexp"
	"strings"
)

// plain matches an argument a POSIX shell takes as it is.
var plain = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// Quote is s quoted for a POSIX shell when it needs it: as it is when the
// shell takes it so, else in single quotes, with each single quote in it
// closed, escaped and reopened. An empty s is a pair of single quotes.
func Quote(s string) string {
	if plain.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
