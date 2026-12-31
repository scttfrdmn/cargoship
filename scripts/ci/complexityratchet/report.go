package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
)

// finding is one issue in golangci-lint's report.
type finding struct {
	linter, text, file string
	line               int
}

// String writes a finding as golangci-lint does.
func (f finding) String() string {
	return fmt.Sprintf("%s:%d: %s (%s)", f.file, f.line, f.text, f.linter)
}

// messages are the messages gocognit, nestif and funlen write, by the number
// each reports. Each gives the number, and all but nestif's name the function
// and the limit. nestif's quotes the if's condition as go/printer prints it,
// which for a condition written over several lines is several lines.
var messages = [4]*regexp.Regexp{
	cognitive:  regexp.MustCompile("^cognitive complexity (?P<n>[0-9]+) of func `(?P<name>[^`]+)` is high \\(> (?P<of>[0-9]+)\\)$"),
	nesting:    regexp.MustCompile("(?s)^`.+` has complex nested blocks \\(complexity: (?P<n>[0-9]+)\\)$"),
	lines:      regexp.MustCompile(`^Function '(?P<name>[^']+)' is too long \((?P<n>[0-9]+) > (?P<of>[0-9]+)\)$`),
	statements: regexp.MustCompile(`^Function '(?P<name>[^']+)' has too many statements \((?P<n>[0-9]+) > (?P<of>[0-9]+)\)$`),
}

// linterOf is the linter that writes each number's message.
var linterOf = [4]string{cognitive: "gocognit", nesting: "nestif", lines: "funlen", statements: "funlen"}

// readReports reads golangci-lint's JSON reports, one a build configuration,
// and drops the findings more than one of them holds. Anything but gocognit,
// nestif and funlen findings is an error: a typecheck finding, say, means a
// package wasn't measured, and its functions would look fixed.
func readReports(paths []string) ([]finding, error) {
	seen := map[finding]bool{}
	var out []finding
	for _, path := range paths {
		findings, err := readReport(path)
		if err != nil {
			return nil, err
		}
		for _, f := range findings {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	slices.SortFunc(out, func(a, b finding) int {
		return cmp.Or(cmp.Compare(a.file, b.file), cmp.Compare(a.line, b.line), cmp.Compare(a.linter, b.linter), cmp.Compare(a.text, b.text))
	})
	return out, nil
}

// readReport reads one report.
func readReport(path string) ([]finding, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read report: %w", err)
	}
	var r struct {
		Issues []struct {
			FromLinter string
			Text       string
			Pos        struct {
				Filename string
				Line     int
			}
		}
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("read report %s: %w", path, err)
	}
	out := make([]finding, 0, len(r.Issues))
	for _, is := range r.Issues {
		f := finding{linter: is.FromLinter, text: is.Text, file: is.Pos.Filename, line: is.Pos.Line}
		if !slices.Contains(linterOf[:], f.linter) {
			return nil, fmt.Errorf("%s: the report should hold only gocognit, nestif and funlen findings; "+
				"anything else means golangci-lint didn't measure the whole tree", f)
		}
		out = append(out, f)
	}
	return out, nil
}

// reported is what one finding says: which number it reports, the number,
// and, but for nestif, the function's name and the limit.
type reported struct {
	name          string
	metric, n, of int
}

// parseFinding reads a gocognit, nestif or funlen message.
func parseFinding(f finding) (reported, error) {
	for metric, re := range messages {
		m := re.FindStringSubmatch(f.text)
		if m == nil {
			continue
		}
		if linterOf[metric] != f.linter {
			return reported{}, fmt.Errorf("%s: %s wrote a message of %s's", f, f.linter, linterOf[metric])
		}
		r := reported{metric: metric}
		var err error
		if r.n, err = strconv.Atoi(m[re.SubexpIndex("n")]); err != nil {
			break
		}
		if i := re.SubexpIndex("of"); i >= 0 {
			if r.of, err = strconv.Atoi(m[i]); err != nil {
				break
			}
			r.name = m[re.SubexpIndex("name")]
		}
		return r, nil
	}
	return reported{}, fmt.Errorf("%s: can't read %s's message", f, f.linter)
}
