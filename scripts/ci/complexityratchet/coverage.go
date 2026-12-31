package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// buildConfig is one build configuration the ratchet measured a module in:
// the module's directory, the platform and the build tags.
type buildConfig struct {
	dir, goos, goarch string
	tags              []string
}

// parseConfig reads a -build value: "DIR GOOS/GOARCH [TAG,TAG...]".
func parseBuild(s string) (buildConfig, error) {
	fields := strings.Fields(s)
	if len(fields) < 2 || len(fields) > 3 {
		return buildConfig{}, fmt.Errorf("-build %q: want \"DIR GOOS/GOARCH [TAGS]\"", s)
	}
	goos, goarch, ok := strings.Cut(fields[1], "/")
	if !ok || goos == "" || goarch == "" {
		return buildConfig{}, fmt.Errorf("-build %q: want GOOS/GOARCH, got %q", s, fields[1])
	}
	c := buildConfig{dir: path.Clean(fields[0]), goos: goos, goarch: goarch}
	if len(fields) == 3 {
		c.tags = strings.Split(fields[2], ",")
	}
	return c, nil
}

// context is the go/build context of a configuration: what the go command,
// and so golangci-lint, builds for it. cgo is off, as the script runs it.
func (c buildConfig) context() build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = c.goos, c.goarch
	ctx.CgoEnabled = false
	ctx.BuildTags = c.tags
	return ctx
}

// findHidden lists the files the reports can't hold, each with the reason:
// the files no configuration builds, and those golangci-lint skips as
// generated. The list file names the tree's non-test Go files, one a line.
func findHidden(root, list string, configs []buildConfig) (map[string]string, error) {
	data, err := os.ReadFile(list)
	if err != nil {
		return nil, fmt.Errorf("read the source file list: %w", err)
	}
	hidden := map[string]string{}
	for _, name := range strings.Fields(string(data)) {
		why, err := hiddenWhy(root, name, configs)
		if err != nil {
			return nil, err
		}
		if why != "" {
			hidden[name] = why
		}
	}
	return hidden, nil
}

// hiddenWhy is why golangci-lint, run as the configurations were, wouldn't
// check a file, or "" if it would.
func hiddenWhy(root, name string, configs []buildConfig) (string, error) {
	full := filepath.Join(root, filepath.FromSlash(name))
	file, err := parser.ParseFile(token.NewFileSet(), full, nil, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", name, err)
	}
	// golangci-lint's exclusions.generated: strict, which the script sets.
	if ast.IsGenerated(file) {
		return "it has a generated-code header, so golangci-lint skips it", nil
	}
	// MatchFile doesn't look at imports: the go command leaves a cgo file
	// out when cgo is off, as the script runs it.
	for _, imp := range file.Imports {
		if imp.Path.Value == `"C"` {
			return "it uses cgo, and the ratchet measures with CGO_ENABLED=0", nil
		}
	}
	dir := moduleOf(name, configs)
	if dir == "" {
		return "no module the ratchet measures holds it", nil
	}
	rel := strings.TrimPrefix(name, dir+"/")
	if dir == "." {
		rel = name
	}
	if skipped(path.Dir(rel)) {
		return "./... skips its directory", nil
	}
	for _, c := range configs {
		if c.dir != dir {
			continue
		}
		ctx := c.context()
		ok, err := ctx.MatchFile(filepath.Dir(full), filepath.Base(full))
		if err != nil {
			return "", fmt.Errorf("read the build constraints of %s: %w", name, err)
		}
		if ok {
			return "", nil
		}
	}
	return "no configuration the ratchet measures builds it", nil
}

// moduleOf is the measured module a file is in: the deepest configuration
// directory above it, or "" if none is.
func moduleOf(name string, configs []buildConfig) string {
	best, depth := "", -1
	for _, c := range configs {
		d := len(c.dir)
		if c.dir == "." {
			d = 0
		} else if !strings.HasPrefix(name, c.dir+"/") {
			continue
		}
		if d > depth {
			best, depth = c.dir, d
		}
	}
	return best
}

// skipped reports whether ./... leaves out a directory, relative to its
// module: one under a directory whose name begins with "." or "_", or is
// testdata or vendor.
func skipped(dir string) bool {
	if dir == "." {
		return false
	}
	for part := range strings.SplitSeq(dir, "/") {
		if strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") || part == "testdata" || part == "vendor" {
			return true
		}
	}
	return false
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
