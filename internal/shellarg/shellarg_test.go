package shellarg

import "testing"

// TestQuote: an argument the shell takes as it is stays so; any other is
// single-quoted, a single quote in it escaped, so the shell reads it back
// as it was.
func TestQuote(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"genomics-2026", "genomics-2026"},
		{"dvc_cache", "dvc_cache"},
		{"s3://bucket/prefix", "s3://bucket/prefix"},
		{"a@b%c+d=e:f,g.h", "a@b%c+d=e:f,g.h"},
		{"", "''"},
		{"two words", "'two words'"},
		{"$HOME", "'$HOME'"},
		{"it's", `'it'\''s'`},
		{"a;rm -rf /", "'a;rm -rf /'"},
		{"`id`", "'`id`'"},
		// #1987 review, round 3: zsh expands a word that starts with = to
		// the path of the command it names.
		{"=ls", "'=ls'"},
		{"a=b", "a=b"},
	}
	for _, tt := range tests {
		if got := Quote(tt.in); got != tt.want {
			t.Errorf("Quote(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}
