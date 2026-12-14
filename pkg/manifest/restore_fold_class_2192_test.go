package manifest

import (
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// TestFoldClass_StandsForItsClass checks foldClass for every character: it
// is a member of the character's class under simple folding, the same for
// each member, and a character that isn't a combining mark, in NFD where the
// character is, so that NFC, which fullFold's key is taken in, doesn't
// reorder or compose it.
func TestFoldClass_StandsForItsClass(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		rep := foldClass(r)
		inClass := rep == r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			inClass = inClass || f == rep
			if got := foldClass(f); got != rep {
				t.Fatalf("%U stands for %U, but %U, of its class, for %U", r, rep, f, got)
			}
		}
		if !inClass {
			t.Fatalf("%U stands for %U, not of its class", r, rep)
		}
		if rep != r && unicode.In(rep, unicode.M) {
			t.Fatalf("%U stands for %U, a mark", r, rep)
		}
		if s := string(r); norm.NFD.String(s) == s && norm.NFD.String(string(rep)) != string(rep) {
			t.Fatalf("%U, in NFD, stands for %U, which isn't", r, rep)
		}
	}
}
