package main

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
)

// defaultHeader opens a baseline -init writes. -update keeps whatever header
// the file has.
var defaultHeader = []string{
	"# CargoShip complexity ratchet baseline (#3114): scripts/ci/complexity-ratchet.sh.",
	"# Format: <file>:<func> <cognitive complexity> <nestif total> <lines> <statements>,",
	"# where <func> is Recv.name for a method, and init#N or _#N for a file's Nth init or _.",
	"# Each is a function that was over a threshold in .golangci.yml when the ratchet",
	"# began, and a number is its ceiling: \"-\" means within the threshold. Its nestif",
	"# total is the sum of nestif's numbers for all its if chains; it is over the",
	"# threshold when one chain is. A function may shrink but not grow, and no function",
	"# may be added.",
	"# Lower it with: scripts/ci/complexity-ratchet.sh --update (it never raises).",
	"# A renamed or moved function, or one whose file is renamed: edit its key here by",
	"# hand, in the same change.",
}

// baselineFields is the number of fields a baseline line has.
const baselineFields = 1 + len(metrics{})

// readBaseline reads the baseline's header comment and its functions.
func readBaseline(path string) ([]string, map[key]metrics, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read baseline: %w", err)
	}
	var header []string
	base := map[key]metrics{}
	for i, raw := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") || line == "" {
			if len(base) == 0 {
				header = append(header, raw)
			}
			continue
		}
		k, m, err := parseEntry(line)
		if err != nil {
			return nil, nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		if _, dup := base[k]; dup {
			return nil, nil, fmt.Errorf("%s:%d: %s is listed twice", path, i+1, k)
		}
		base[k] = m
	}
	return header, base, nil
}

// parseEntry reads one baseline line.
func parseEntry(line string) (key, metrics, error) {
	fields := strings.Fields(line)
	if len(fields) != baselineFields {
		return "", metrics{}, fmt.Errorf("want <file>:<func> <cognitive> <nestif total> <lines> <statements>, got %q", line)
	}
	var m metrics
	for i, s := range fields[1:] {
		if s == "-" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return "", metrics{}, fmt.Errorf("%s of %s is %q, not a count or -", metricDefs[i].name, fields[0], s)
		}
		m[i] = n
	}
	if m == (metrics{}) {
		return "", metrics{}, fmt.Errorf("%s is within every threshold: it doesn't belong in the baseline", fields[0])
	}
	if file, fn, ok := strings.Cut(fields[0], ".go:"); !ok || file == "" || fn == "" {
		return "", metrics{}, fmt.Errorf("%q is not <file>:<func>", fields[0])
	}
	return key(fields[0]), m, nil
}

// writeBaseline writes the header, or the default one, and the functions in
// order.
func writeBaseline(path string, header []string, base map[key]metrics) error {
	if len(header) == 0 {
		header = defaultHeader
	}
	var b strings.Builder
	for _, h := range header {
		b.WriteString(h + "\n")
	}
	for _, k := range sortedKeys(base) {
		b.WriteString(string(k))
		for _, n := range base[k] {
			b.WriteString(" " + count(n))
		}
		b.WriteString("\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write baseline: %w", err)
	}
	return nil
}

// count writes a number of the baseline: "-" for zero.
func count(n int) string {
	if n == 0 {
		return "-"
	}
	return strconv.Itoa(n)
}

// verdict is what a check found. Failures fail the run, and notes say what
// -update would lower.
type verdict struct {
	fails, notes []string
}

// compare checks each function over a threshold against the baseline.
func compare(cur map[key]*function, base map[key]metrics, t thresholds) verdict {
	var v verdict
	for _, k := range sortedKeys(cur) {
		fn := cur[k]
		now := fn.over(t)
		was, known := base[k]
		if !known {
			v.fails = append(v.fails, fmt.Sprintf("%s (line %d) is over the thresholds and isn't in the baseline: %s",
				k, fn.line, describe(now, t)))
			continue
		}
		for i := range now {
			switch {
			case now[i] == 0 || now[i] == was[i]:
			case was[i] == 0:
				v.fails = append(v.fails, fmt.Sprintf("%s (line %d): %s is %d (%s), and it was within the threshold",
					k, fn.line, metricDefs[i].name, now[i], t.bound(i)))
			case now[i] > was[i]:
				v.fails = append(v.fails, fmt.Sprintf("%s (line %d): %s rose to %d from its baseline %d",
					k, fn.line, metricDefs[i].name, now[i], was[i]))
			}
		}
		if lowered := minMetrics(was, now); lowered != was {
			v.notes = append(v.notes, fmt.Sprintf("%s went down (%s); --update lowers its baseline", k, describe(lowered, t)))
		}
	}
	for _, k := range sortedKeys(base) {
		if cur[k] == nil {
			v.notes = append(v.notes, fmt.Sprintf("%s is within every threshold now, or gone (renamed or moved? edit its key); --update drops it", k))
		}
	}
	return v
}

// lower is the baseline -update writes: each number lowered to today's, and
// each function now within every threshold dropped. It never adds a function
// or raises a number, so a function that grew stays at its old numbers and
// still fails.
func lower(cur map[key]*function, base map[key]metrics, t thresholds) map[key]metrics {
	out := map[key]metrics{}
	for k, was := range base {
		fn := cur[k]
		if fn == nil {
			continue
		}
		if m := minMetrics(was, fn.over(t)); m != (metrics{}) {
			out[k] = m
		}
	}
	return out
}

// minMetrics is each number's lower of a and b.
func minMetrics(a, b metrics) metrics {
	var m metrics
	for i := range m {
		m[i] = min(a[i], b[i])
	}
	return m
}

// changed counts the functions -update lowered or dropped.
func changed(was, now map[key]metrics) int {
	n := 0
	for k, m := range was {
		if now[k] != m {
			n++
		}
	}
	return n
}

// describe lists the numbers that are over their thresholds.
func describe(m metrics, t thresholds) string {
	var parts []string
	for i, n := range m {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d (%s)", metricDefs[i].name, n, t.bound(i)))
		}
	}
	if len(parts) == 0 {
		return "within every threshold"
	}
	return strings.Join(parts, ", ")
}

// sortedKeys orders a map's keys.
func sortedKeys[V any](m map[key]V) []key {
	return slices.Sorted(maps.Keys(m))
}
