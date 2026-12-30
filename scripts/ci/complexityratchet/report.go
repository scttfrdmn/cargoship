package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
)

// finding is one issue in golangci-lint's report.
type finding struct {
	linter, text, file string
	line               int
}

// messages are the messages gocognit and funlen write, by the number each
// reports. Each names the function, its number and the limit it is over.
var messages = [3]*regexp.Regexp{
	cognitive:  regexp.MustCompile("^cognitive complexity (?P<n>[0-9]+) of func `(?P<name>[^`]+)` is high \\(> (?P<of>[0-9]+)\\)$"),
	lines:      regexp.MustCompile(`^Function '(?P<name>[^']+)' is too long \((?P<n>[0-9]+) > (?P<of>[0-9]+)\)$`),
	statements: regexp.MustCompile(`^Function '(?P<name>[^']+)' has too many statements \((?P<n>[0-9]+) > (?P<of>[0-9]+)\)$`),
}

// readReport reads golangci-lint's JSON report. Anything in it but gocognit
// and funlen findings is an error: a typecheck finding, say, means a package
// wasn't measured, and its functions would look fixed.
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
		if f.linter != "gocognit" && f.linter != "funlen" {
			return nil, fmt.Errorf("%s:%d: %s (%s): the report should hold only gocognit and funlen findings; "+
				"anything else means golangci-lint didn't measure the whole tree", f.file, f.line, f.text, f.linter)
		}
		out = append(out, f)
	}
	return out, nil
}

// reported is what one finding says: the function's name, which number it
// reports, the number and the limit.
type reported struct {
	name          string
	metric, n, of int
}

// parseFinding reads a gocognit or funlen message.
func parseFinding(f finding) (reported, error) {
	for metric, re := range messages {
		m := re.FindStringSubmatch(f.text)
		if m == nil {
			continue
		}
		n, errN := strconv.Atoi(m[re.SubexpIndex("n")])
		of, errOf := strconv.Atoi(m[re.SubexpIndex("of")])
		if errN != nil || errOf != nil {
			break
		}
		return reported{name: m[re.SubexpIndex("name")], metric: metric, n: n, of: of}, nil
	}
	return reported{}, fmt.Errorf("%s:%d: can't read %s's message %q", f.file, f.line, f.linter, f.text)
}
