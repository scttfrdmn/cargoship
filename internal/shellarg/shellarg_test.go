package shellarg

import "testing"

// TestQuoteFor (#2046): an argument the platform's shell takes as it is
// stays so; any other is single-quoted, in the escaping of that shell, so
// it reads back as it was. On Windows that is PowerShell's: a single quote,
// or a typographic one, is written twice, where POSIX closes, escapes and
// reopens. Before, every platform got the POSIX form, which PowerShell
// reads as another word, or a quote left open, for a value with an
// apostrophe in it.
func TestQuoteFor(t *testing.T) {
	tests := []struct {
		name, in      string
		posix, pwshel string
	}{
		{"plain", "genomics-2026", "genomics-2026", "genomics-2026"},
		{"underscore", "dvc_cache", "dvc_cache", "dvc_cache"},
		{"url", "s3://bucket/prefix", "s3://bucket/prefix", "s3://bucket/prefix"},
		{"equals", "a=b", "a=b", "a=b"},
		{"empty", "", "''", "''"},
		{"space", "two words", "'two words'", "'two words'"},
		{"apostrophe", "it's", `'it'\''s'`, "'it''s'"},
		{"typographic apostrophe", "it’s", "'it’s'", "'it’’s'"},
		{"typographic quotes", "‘a’ ‚b‛", "'‘a’ ‚b‛'", "'‘‘a’’ ‚‚b‛‛'"},
		{"percent", "100%", "100%", "'100%'"},
		{"cmd variable", "%PATH%", "%PATH%", "'%PATH%'"},
		{"caret", "a^b", "'a^b'", "'a^b'"},
		{"ampersand", "a&b", "'a&b'", "'a&b'"},
		{"non-ASCII", "café/日本", "'café/日本'", "'café/日本'"},
		{"dollar", "$HOME", "'$HOME'", "'$HOME'"},
		{"backtick", "`id`", "'`id`'", "'`id`'"},
		{"semicolon", "a;touch injected", "'a;touch injected'", "'a;touch injected'"},
		{"comma", "a,b", "a,b", "'a,b'"},
		{"at sign", "@x", "@x", "'@x'"},
		{"hash", "#x", "'#x'", "'#x'"},
		{"parentheses", "(x)", "'(x)'", "'(x)'"},
		{"brackets", "x[1]", "'x[1]'", "'x[1]'"},
		{"braces", "{x}", "'{x}'", "'{x}'"},
		{"double quote", `a"b`, `'a"b'`, `'a"b'`},
		// #1987 review, round 3: zsh expands a word that starts with = to
		// the path of the command it names.
		{"leading equals", "=ls", "'=ls'", "=ls"},
		// A command that names a value that may start with "-" puts "--"
		// before it. PowerShell gets one with more than letters, digits and
		// dashes after its "-" quoted, since Windows PowerShell splits an
		// unquoted -a.b into two arguments for a program it runs. A flag,
		// which the budget's retry quotes with its values, stays as it is
		// (#2046 review).
		{"leading dash", "-x", "-x", "-x"},
		{"flag", "--cost-alert", "--cost-alert", "--cost-alert"},
		{"leading dash with dot", "-a.b", "-a.b", "'-a.b'"},
		{"leading dash with colon", "-a:b", "-a:b", "'-a:b'"},
		{"windows path", `C:\Users\me\data`, `'C:\Users\me\data'`, `C:\Users\me\data`},
		{"windows path with space", `C:\Program Files\x`, `'C:\Program Files\x'`, `'C:\Program Files\x'`},
		{"en dash", "–x", "'–x'", "'–x'"},
		// #2046 review: what an interactive bash or zsh expands, or a glob,
		// which the shells the tests run, under -c, pass through as it is,
		// or match against the files of their directory.
		{"bang", "!x", "'!x'", "'!x'"},
		{"question mark", "?", "'?'", "'?'"},
		{"star", "*", "'*'", "'*'"},
		{"tilde", "~", "'~'", "'~'"},
		{"tilde path", "~/x", "'~/x'", "'~/x'"},
		// #2046 review: Windows PowerShell 5.1 wraps a word with a space in
		// double quotes, where a trailing backslash escapes the closing one.
		{"drive root", `D:\`, `'D:\'`, `D:\`},
		{"share root with a space", `\\host\my share\`, `'\\host\my share\'`, `'\\host\my share\\'`},
		{"two trailing backslashes, and a tab", "a\tb\\\\", "'a\tb\\\\'", "'a\tb\\\\\\\\'"},
		{"trailing backslash, no space", `C:\x\`, `'C:\x\'`, `C:\x\`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, goos := range []string{"linux", "darwin", "freebsd"} {
				if got := QuoteFor(goos, tt.in); got != tt.posix {
					t.Errorf("QuoteFor(%s, %q) = %s, want %s", goos, tt.in, got, tt.posix)
				}
			}
			if got := QuoteFor("windows", tt.in); got != tt.pwshel {
				t.Errorf("QuoteFor(windows, %q) = %s, want %s", tt.in, got, tt.pwshel)
			}
		})
	}
}

// TestRemoveCommandFor (#2046): the command that removes a file is rm on
// Unix, and PowerShell's Remove-Item -LiteralPath on Windows, which takes
// no [ or ] for a wildcard, each with the path quoted for that shell.
// Before, the remedies printed rm on every platform, with POSIX quoting.
func TestRemoveCommandFor(t *testing.T) {
	tests := []struct {
		name, goos, path, want string
	}{
		{"plain", "linux", "/home/cargoship/.cargoship/manifest-cache/ab12.lastscan",
			"rm /home/cargoship/.cargoship/manifest-cache/ab12.lastscan"},
		{"apostrophe and space", "darwin", "/Users/o'brien/my data/ab12.lastscan",
			`rm '/Users/o'\''brien/my data/ab12.lastscan'`},
		{"leading dash", "linux", "-x", "rm -- -x"},
		{"windows plain", "windows", `C:\Users\me\.cargoship\manifest-cache\ab12.lastscan`,
			`Remove-Item -LiteralPath C:\Users\me\.cargoship\manifest-cache\ab12.lastscan`},
		{"windows apostrophe and brackets", "windows", `C:\Users\O'Brien\cache [1]\ab12.lastscan`,
			`Remove-Item -LiteralPath 'C:\Users\O''Brien\cache [1]\ab12.lastscan'`},
		{"windows percent and caret", "windows", `C:\data\100% ^done\x`,
			`Remove-Item -LiteralPath 'C:\data\100% ^done\x'`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RemoveCommandFor(tt.goos, tt.path); got != tt.want {
				t.Errorf("RemoveCommandFor(%s, %q) = %s, want %s", tt.goos, tt.path, got, tt.want)
			}
		})
	}
}
