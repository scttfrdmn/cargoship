// Package shellarg quotes an argument for the shell a user pastes a command
// CargoShip prints into, so the command runs as it reads: a POSIX shell on
// Unix, and PowerShell on Windows (#2046).
//
// Every remedy command CargoShip prints quotes the values it names through
// Quote, and names a file's removal through RemoveCommand.
//
// cmd.exe isn't covered. Its only quotes are double quotes, inside which
// %NAME% is still expanded and ^ escapes nothing, so a value holding both a
// space and a %NAME% can't be written for it at all, and the single quotes
// PowerShell reads are no quotes to it. A value Quote leaves as it is, the
// usual case (an upload ID, a bucket, a path without spaces), reads alike in
// cmd.exe too.
package shellarg

import (
	"regexp"
	"runtime"
	"strings"
)

// Quote is s quoted for the shell of the platform CargoShip runs on: POSIX
// on Unix, PowerShell on Windows. It is s as it is when that shell takes it
// so.
func Quote(s string) string { return QuoteFor(runtime.GOOS, s) }

// QuoteFor is Quote for the platform goos (a runtime.GOOS value).
func QuoteFor(goos, s string) string {
	if goos == "windows" {
		return PowerShell(s)
	}
	return POSIX(s)
}

// RemoveCommand is the command that removes the file at path, in the shell
// of the platform CargoShip runs on: rm on Unix, PowerShell's Remove-Item
// -LiteralPath on Windows, which takes no "[" or "]" in path for a wildcard.
func RemoveCommand(path string) string { return RemoveCommandFor(runtime.GOOS, path) }

// RemoveCommandFor is RemoveCommand for the platform goos. A path that
// starts with "-" follows "--" for rm, so it isn't read as an option, and is
// quoted for Remove-Item: a cmdlet reads a bare word that starts with "-" as
// one of its parameters, as a program PowerShell runs doesn't, so
// `Remove-Item -LiteralPath -r` failed (#2046 review, round 2).
func RemoveCommandFor(goos, path string) string {
	if goos == "windows" {
		if strings.HasPrefix(path, "-") {
			return "Remove-Item -LiteralPath " + quotePowerShell(path)
		}
		return "Remove-Item -LiteralPath " + PowerShell(path)
	}
	if strings.HasPrefix(path, "-") {
		return "rm -- " + POSIX(path)
	}
	return "rm " + POSIX(path)
}

// plainPOSIX matches an argument a POSIX shell takes as it is, but for one
// that starts with "=": zsh expands =cmd to the path of the command it names.
var plainPOSIX = regexp.MustCompile(`^[A-Za-z0-9_@%+:,./-][A-Za-z0-9_@%+=:,./-]*$`)

// POSIX is s quoted for a POSIX shell, and zsh, when it needs it: as it is
// when the shell takes it so, else in single quotes, with each single quote
// in it closed, escaped and reopened. An empty s is a pair of single quotes.
// An s that starts with "-" is left as it is, since quotes can't keep a
// program from reading it as a flag: only "--" before it can. budget set
// puts "--" before a project ID; the other values CargoShip names where a
// flag could be read are upload IDs it generates, s3:// URLs and absolute
// paths, none of which starts with "-".
func POSIX(s string) string {
	if plainPOSIX.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// plainPowerShell matches an argument PowerShell passes as it is. It leaves
// out every character PowerShell acts on in an argument: space, quotes,
// $ ` & | ; , ( ) { } < > @ # and %, as well as any character that isn't
// ASCII, since PowerShell takes the typographic quotes and dashes for its
// own. A leading "-" is left as it is only before letters, digits and
// dashes, as in a flag: PowerShell, 5.1 and 7 alike, splits an unquoted -a.b
// into two arguments for a program it runs. A program gets a quoted -x as
// it gets a bare one, so as for POSIX, only "--" keeps one from being read
// as a flag; a cmdlet tells them apart (RemoveCommandFor).
var plainPowerShell = regexp.MustCompile(`^(?:[A-Za-z0-9_./:\\=+][A-Za-z0-9_./:\\=+-]*|-[A-Za-z0-9-]*)$`)

// PowerShell is s quoted for PowerShell when it needs it: as it is when
// PowerShell takes it so, else in single quotes, inside which nothing is
// expanded and a single quote is written twice. PowerShell takes the
// typographic single quotes (U+2018 to U+201B) for single quotes too, so
// each of them is written twice as well. An empty s is a pair of single
// quotes.
//
// Windows PowerShell 5.1 passes a program an argument that holds a space or
// a tab inside double quotes, and a backslash before the closing one
// escapes it, so a share root such as \\host\my share\ (filepath.Clean
// keeps a root's separator) reached the program run on with the rest of the
// line. Such an s ending in backslashes gets each written twice, which 5.1
// passes as s, and so does PowerShell 7.0 to 7.2 on Windows, which passes
// arguments as 5.1 does. PowerShell 7.3 and later ($PSNativeCommandArgumentPassing)
// pass it as it is written: a path with one more separator at its end, the
// same directory.
func PowerShell(s string) string {
	if plainPowerShell.MatchString(s) {
		return s
	}
	return quotePowerShell(s)
}

// quotePowerShell is s in PowerShell's single quotes, as PowerShell writes
// one that needs them.
func quotePowerShell(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		if isPowerShellQuote(r) {
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	if strings.ContainsAny(s, " \t") {
		b.WriteString(s[len(strings.TrimRight(s, `\`)):])
	}
	b.WriteByte('\'')
	return b.String()
}

// isPowerShellQuote reports whether PowerShell takes r for a single quote:
// the apostrophe, and the typographic single quotes.
func isPowerShellQuote(r rune) bool {
	switch r {
	case '\'', '‘', '’', '‚', '‛':
		return true
	}
	return false
}
