package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The four numbers the ratchet compares, as indexes into metrics and
// thresholds.
const (
	cognitive = iota
	nesting
	lines
	statements
)

// metricDef describes one number: its name in messages, the .golangci.yml
// setting its limit is read from, whether a number equal to the limit is over
// it (nestif's is) or only one above it, and how a message gives the limit.
type metricDef struct {
	name, setting string
	atLimit       bool
	bound         string
}

// metricDefs are the four numbers' definitions. nestif's limit is for one if
// chain, and its number is the function's total over all of them.
var metricDefs = [4]metricDef{
	cognitive:  {"cognitive complexity", "linters.settings.gocognit.min-complexity", false, "> %d"},
	nesting:    {"nestif total", "linters.settings.nestif.min-complexity", true, "a chain >= %d"},
	lines:      {"lines", "linters.settings.funlen.lines", false, "> %d"},
	statements: {"statements", "linters.settings.funlen.statements", false, "> %d"},
}

// thresholds are the limits .golangci.yml sets, as it writes them.
type thresholds [4]int

// isOver reports whether n is over metric i's threshold: at or above it for
// nestif, which reports its limit itself, and above it for the rest.
func (t thresholds) isOver(i, n int) bool {
	if metricDefs[i].atLimit {
		return n >= t[i]
	}
	return n > t[i]
}

// bound writes metric i's threshold as a message gives it: "> 30" or
// "a chain >= 5".
func (t thresholds) bound(i int) string {
	return fmt.Sprintf(metricDefs[i].bound, t[i])
}

// yamlKey is one open mapping key while reading the config.
type yamlKey struct {
	indent int
	name   string
}

// readThresholds reads the four limits from .golangci.yml. It understands
// the block mappings that file is written in and nothing more. A limit it
// can't find is an error, not a default, so a reshaped config can't loosen
// the ratchet unseen.
func readThresholds(path string) (thresholds, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return thresholds{}, fmt.Errorf("read thresholds: %w", err)
	}
	values := map[string]string{}
	var open []yamlKey
	for _, line := range strings.Split(string(data), "\n") {
		k, v, indent, ok := yamlLine(line)
		if !ok {
			continue
		}
		for len(open) > 0 && open[len(open)-1].indent >= indent {
			open = open[:len(open)-1]
		}
		if v == "" {
			open = append(open, yamlKey{indent, k})
			continue
		}
		values[keyPath(open, k)] = v
	}
	var t thresholds
	for i, def := range metricDefs {
		n, err := strconv.Atoi(values[def.setting])
		if err != nil || n <= 0 {
			return thresholds{}, fmt.Errorf("%s: %s is %q, not a positive limit", path, def.setting, values[def.setting])
		}
		t[i] = n
	}
	return t, nil
}

// yamlLine splits a "key: value" line into its key, its value and its
// indentation. Blank lines, comments and list items hold no key.
func yamlLine(line string) (key, value string, indent int, ok bool) {
	if i := strings.Index(line, " #"); i >= 0 {
		line = line[:i]
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "-") {
		return "", "", 0, false
	}
	key, value, found := strings.Cut(trimmed, ":")
	if !found {
		return "", "", 0, false
	}
	indent = len(line) - len(strings.TrimLeft(line, " \t"))
	return strings.TrimSpace(key), strings.Trim(strings.TrimSpace(value), `"'`), indent, true
}

// keyPath joins the open keys and k with dots.
func keyPath(open []yamlKey, k string) string {
	parts := make([]string, 0, len(open)+1)
	for _, o := range open {
		parts = append(parts, o.name)
	}
	return strings.Join(append(parts, k), ".")
}

// nestifMin is nestif's min-complexity in the ratchet's runs: every if chain
// with any nesting is reported, so a function's nestif total counts them all.
// complexityratchet applies .golangci.yml's threshold to the deepest chain.
const nestifMin = 1

// lintConfig is the golangci-lint config the ratchet's runs use, with
// .golangci.yml's gocognit and funlen thresholds and nestifMin to fill in. It
// takes nothing else from .golangci.yml: no exclusions.paths or
// exclusions.rules entry there can hide a function from the ratchet, as
// a //nolint would. It excludes test files only, and generated files only by
// the standard header ("strict", golangci-lint v2's default), which the
// ratchet refuses unless allowlisted. Paths are relative to the directory
// golangci-lint runs in, not to this file's.
const lintConfig = `# Written by complexityratchet -write-config for scripts/ci/complexity-ratchet.sh
# (#3114). The gocognit and funlen thresholds come from .golangci.yml. nestif
# reports every chain, and complexityratchet applies .golangci.yml's threshold.
version: "2"
run:
  tests: false
  relative-path-mode: wd
linters:
  default: none
  enable:
    - gocognit
    - nestif
    - funlen
  settings:
    gocognit:
      min-complexity: %d
    nestif:
      min-complexity: %d
    funlen:
      lines: %d
      statements: %d
      ignore-comments: true
  exclusions:
    generated: strict
    rules:
      - path: _test\.go
        linters:
          - gocognit
          - nestif
          - funlen
issues:
  max-issues-per-linter: 0
  max-same-issues: 0
  uniq-by-line: false
`

// writeLintConfig writes the ratchet's golangci-lint config.
func writeLintConfig(path string, t thresholds) error {
	data := fmt.Sprintf(lintConfig, t[cognitive], nestifMin, t[lines], t[statements])
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		return fmt.Errorf("write the lint config: %w", err)
	}
	return nil
}
