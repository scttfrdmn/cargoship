package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The three numbers the ratchet compares, as indexes into metrics and
// thresholds.
const (
	cognitive = iota
	lines
	statements
)

// metricNames name the numbers in messages.
var metricNames = [3]string{"cognitive complexity", "lines", "statements"}

// thresholds are the limits .golangci.yml sets: a number above its limit is
// over it.
type thresholds [3]int

// thresholdKeys are the .golangci.yml settings each limit is read from.
var thresholdKeys = [3]string{
	"linters.settings.gocognit.min-complexity",
	"linters.settings.funlen.lines",
	"linters.settings.funlen.statements",
}

// yamlKey is one open mapping key while reading the config.
type yamlKey struct {
	indent int
	name   string
}

// readThresholds reads the three limits from .golangci.yml. It understands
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
	for i, setting := range thresholdKeys {
		n, err := strconv.Atoi(values[setting])
		if err != nil || n <= 0 {
			return thresholds{}, fmt.Errorf("%s: %s is %q, not a positive limit", path, setting, values[setting])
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
