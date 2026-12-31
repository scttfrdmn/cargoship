package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// floored is text, a config file a test reads, as one written for v0.58.0
// and later: with the format floor (FloorLine, #3166) appended, when text is
// a mapping that sets a key and no floor. It is appended, not put first, so
// the line a refusal names in text is the same line in the file; in text of
// more than one document, which the readers read the first of, it is put
// first. Text that sets nothing (empty, or only comments), that isn't a
// mapping, or that doesn't parse is returned as it is: what a test of such
// a file reads is the file itself.
func floored(text string) string {
	dec := yaml.NewDecoder(strings.NewReader(text))
	var doc, next yaml.Node
	if dec.Decode(&doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return text
	}
	top := doc.Content[0]
	if top.Kind != yaml.MappingNode || len(top.Content) == 0 {
		return text
	}
	for i := 0; i+1 < len(top.Content); i += 2 {
		if strings.ToLower(top.Content[i].Value) == floor.Key {
			return text
		}
	}
	if dec.Decode(&next) == nil {
		if rest, ok := strings.CutPrefix(text, "---\n"); ok {
			return "---\n" + FloorLine + "\n" + rest // in the first document, not one of its own
		}
		return FloorLine + "\n" + text
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + FloorLine + "\n"
}

// TestFloored pins the fixture helper: it marks a config that sets a key,
// once, and leaves what sets nothing, isn't a mapping or doesn't parse.
func TestFloored(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"aws:\n  region: x\n", "aws:\n  region: x\n" + FloorLine + "\n"},
		{"aws: {region: x}", "aws: {region: x}\n" + FloorLine + "\n"},
		{"", ""},
		{"# only a comment\n", "# only a comment\n"},
		{"- a\n- b\n", "- a\n- b\n"},
		{"{not yaml", "{not yaml"},
		{"Format_Floor: v0.58\naws: {}\n", "Format_Floor: v0.58\naws: {}\n"},
		{"aws: {}\n---\nother: 1\n", FloorLine + "\naws: {}\n---\nother: 1\n"},
		{"---\naws: {}\n---\nother: 1\n", "---\n" + FloorLine + "\naws: {}\n---\nother: 1\n"},
	} {
		if got := floored(tc.in); got != tc.want {
			t.Errorf("floored(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
