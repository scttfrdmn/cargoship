package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A built list is what the script's go list writes for one configuration,
// one line a file or a package error:
//
//	/abs/dir/file.go
//	error import/path "the error"
//
// The go command, which golangci-lint asks, decides what each configuration
// builds: build constraints, file names, cgo, the directories ./... skips,
// and where a nested module begins.
const errorPrefix = "error "

// noGoFiles is the package error of a package that builds no file for a
// configuration, a windows-only one under linux, say. Its files are another
// configuration's, or unmeasured, so it isn't a failure of its own.
const noGoFiles = "build constraints exclude all Go files"

// readBuilt reads the built lists, and returns the files they name, relative
// to root. A package error, but for noGoFiles, is an error: golangci-lint
// would skip the package, and its functions would vanish from the reports.
func readBuilt(root string, lists []string) (map[string]bool, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("find the root: %w", err)
	}
	built := map[string]bool{}
	var broken []string
	for _, list := range lists {
		data, err := os.ReadFile(list)
		if err != nil {
			return nil, fmt.Errorf("read a built list: %w", err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			switch {
			case line == "":
			case strings.HasPrefix(line, errorPrefix):
				if !strings.Contains(line, noGoFiles) {
					broken = append(broken, unquoteError(strings.TrimPrefix(line, errorPrefix)))
				}
			default:
				rel, err := filepath.Rel(abs, line)
				if err != nil || !filepath.IsAbs(line) || strings.HasPrefix(rel, "..") {
					return nil, fmt.Errorf("%s: %q is not a file under %s", list, line, abs)
				}
				built[filepath.ToSlash(rel)] = true
			}
		}
	}
	if len(broken) > 0 {
		slices.Sort(broken)
		return nil, fmt.Errorf("go list reports these package errors, and golangci-lint would skip the packages:\n  %s",
			strings.Join(slices.Compact(broken), "\n  "))
	}
	return built, nil
}

// unquoteError writes a package error line, `path "error"`, as "path: error".
func unquoteError(s string) string {
	path, quoted, _ := strings.Cut(s, " ")
	if msg, err := strconv.Unquote(quoted); err == nil {
		return path + ": " + msg
	}
	return s
}

// findHidden lists the files the reports can't hold, each with the reason:
// the files no configuration builds, and those golangci-lint skips as
// generated. The sources list names the tree's non-test Go files, one a line.
func findHidden(root, sources string, built map[string]bool) (map[string]string, error) {
	data, err := os.ReadFile(sources)
	if err != nil {
		return nil, fmt.Errorf("read the source file list: %w", err)
	}
	hidden := map[string]string{}
	for _, name := range strings.Fields(string(data)) {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, filepath.FromSlash(name)), nil,
			parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		switch {
		case ast.IsGenerated(file): // golangci-lint's exclusions.generated: strict
			hidden[name] = "it has a generated-code header, so golangci-lint skips it"
		case !built[name]:
			hidden[name] = "no configuration the ratchet measures builds it"
		}
	}
	return hidden, nil
}

// readAllowlist reads the files the ratchet may leave unmeasured, each with
// the reason: "<file> <reason...>", "#" comments.
func readAllowlist(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the allowlist: %w", err)
	}
	allow := map[string]string{}
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, reason, _ := strings.Cut(line, " ")
		if strings.TrimSpace(reason) == "" {
			return nil, fmt.Errorf("%s:%d: %s has no reason", file, i+1, name)
		}
		if _, dup := allow[name]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", file, i+1, name)
		}
		allow[name] = strings.TrimSpace(reason)
	}
	return allow, nil
}

// unlisted are the hidden files the allowlist doesn't name, as
// "file: reason", in order.
func unlisted(hidden, allow map[string]string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(hidden)) {
		if _, ok := allow[name]; !ok {
			out = append(out, name+": "+hidden[name])
		}
	}
	return out
}

// stale are the allowlist's files that aren't hidden any more.
func stale(hidden, allow map[string]string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(allow)) {
		if _, ok := hidden[name]; !ok {
			out = append(out, name)
		}
	}
	return out
}
