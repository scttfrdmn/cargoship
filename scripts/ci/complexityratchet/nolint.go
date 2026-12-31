package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// nolintDirective is how golangci-lint recognizes a //nolint comment once
// the slashes and spaces before it are gone.
var nolintDirective = regexp.MustCompile(`^nolint( |:|$)`)

// silences reports whether a comment is a //nolint directive that would
// silence gocognit, nestif or funlen. It parses the comment the way
// golangci-lint v2.16 does (pkg/result/processors/nolint_filter.go):
//
//   - the slashes and spaces before "nolint" are dropped, so "// nolint" is a
//     directive;
//   - "nolint" with no ":" list, or with "nolint:all", silences every linter;
//   - the list runs to a following "//", its names are split at commas,
//     trimmed and lowercased, so "//nolint: gocognit",
//     "//nolint:errcheck, funlen" and "//nolint:GOCOGNIT" all count.
//
// The "nolint" itself must be lowercase: golangci-lint ignores "//NOLINT",
// and a directive it ignores hides nothing.
func silences(comment string) bool {
	text := strings.TrimLeft(comment, "/ ")
	if !nolintDirective.MatchString(text) {
		return false
	}
	if strings.HasPrefix(text, "nolint:all") || !strings.HasPrefix(text, "nolint:") {
		return true
	}
	text, _, _ = strings.Cut(text, "//")
	for item := range strings.SplitSeq(strings.TrimPrefix(text, "nolint:"), ",") {
		switch strings.ToLower(strings.TrimSpace(item)) {
		case "all", "gocognit", "nestif", "funlen":
			return true
		}
	}
	return false
}

// findNolint lists the //nolint comments in the named files that would
// silence the ratchet's linters, as "file:line: comment". The list file
// names one Go file a line, relative to root.
func findNolint(root, list string) ([]string, error) {
	data, err := os.ReadFile(list)
	if err != nil {
		return nil, fmt.Errorf("read the //nolint file list: %w", err)
	}
	var out []string
	for _, name := range strings.Fields(string(data)) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(name)), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s for //nolint: %w", name, err)
		}
		for _, g := range file.Comments {
			for _, c := range g.List {
				if silences(c.Text) {
					out = append(out, fmt.Sprintf("%s:%d: %s", filepath.ToSlash(name), fset.Position(c.Pos()).Line, c.Text))
				}
			}
		}
	}
	return out, nil
}
