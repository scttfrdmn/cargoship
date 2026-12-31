package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSilences checks each form of //nolint that golangci-lint v2.16 honours
// for gocognit, nestif or funlen, and the ones it doesn't.
func TestSilences(t *testing.T) {
	tests := []struct {
		comment string
		want    bool
	}{
		{"//nolint", true},
		{"// nolint", true},
		{"//nolint // a reason", true},
		{"//nolint:all", true},
		{"//nolint:gocognit", true},
		{"//nolint:nestif", true},
		{"//nolint:funlen", true},
		{"//nolint: gocognit", true},
		{"//nolint:errcheck, funlen", true},
		{"//nolint:errcheck,nestif // a reason", true},
		{"//nolint:GOCOGNIT", true},
		{"//nolint:FunLen", true},
		{"//nolint:errcheck , all", true},
		{"/* nolint:funlen */", false}, // golangci-lint reads only line comments' "//" off
		{"//nolint:errcheck", false},
		{"//nolint:errcheck // not funlen", false}, // the list ends at the "//"
		{"//nolint:gocognitx", false},              // a whole name, not a prefix
		{"//nolint:xfunlen", false},
		{"//NOLINT:gocognit", false}, // golangci-lint ignores an upper-case directive
		{"//nolintx", false},
		{"// a nolint in a sentence", false},
		{"//lint:ignore funlen", false},
	}
	for _, tt := range tests {
		if got := silences(tt.comment); got != tt.want {
			t.Errorf("silences(%q) = %v, want %v", tt.comment, got, tt.want)
		}
	}
}

func TestFindNolint(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a/a.go", `package a

//nolint:errcheck
func f() {} //nolint: nestif

// A doc comment.
//
//nolint:FUNLEN // generated
func g() {}
`)
	writeFile(t, dir, "b/b_windows.go", "//go:build windows\n\npackage b\n\nfunc h() { //nolint\n}\n")
	list := writeFile(t, dir, "list", "a/a.go\nb/b_windows.go\n")
	got, err := findNolint(dir, list)
	want := []string{
		"a/a.go:4: //nolint: nestif",
		"a/a.go:8: //nolint:FUNLEN // generated",
		"b/b_windows.go:5: //nolint",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("findNolint() = %q, %v; want %q", got, err, want)
	}
	if _, err := findNolint(dir, filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "file list") {
		t.Errorf("findNolint() of a missing list: error = %v", err)
	}
	writeFile(t, dir, "bad.go", "package\n")
	bad := writeFile(t, dir, "bad.list", "bad.go\n")
	if _, err := findNolint(dir, bad); err == nil || !strings.Contains(err.Error(), "parse bad.go") {
		t.Errorf("findNolint() of a file that doesn't parse: error = %v", err)
	}
}
