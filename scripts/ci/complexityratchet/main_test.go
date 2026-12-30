package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixture's functions and the lines their func keywords are on.
const (
	plainLine   = 14
	handleLine  = 21
	addLine     = 26
	initLine    = 30
	countedLine = 37
	fixtureName = "src/fixture.go" // under testdata
)

// writeFile writes a file under dir and returns its path.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeReport writes findings as golangci-lint's JSON report.
func writeReport(t *testing.T, dir string, findings []finding) string {
	t.Helper()
	type pos struct {
		Filename string
		Line     int
	}
	type issue struct {
		FromLinter string
		Text       string
		Pos        pos
	}
	var r struct{ Issues []issue }
	for _, f := range findings {
		r.Issues = append(r.Issues, issue{FromLinter: f.linter, Text: f.text, Pos: pos{f.file, f.line}})
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, dir, "report.json", string(data))
}

// config is a .golangci.yml with the given limits, laid out as the real one is.
func config(cognitive, lines, statements string) string {
	return `version: "2"
linters:
  default: none
  enable:
    - gocognit
    - funlen
  settings:
    gocognit:
      min-complexity: ` + cognitive + `
    nestif:
      min-complexity: 99 # not one the ratchet reads
    funlen:
      lines: ` + lines + `
      statements: ` + statements + `
  exclusions:
    rules:
      - path: _test\.go
        linters:
          - funlen
issues:
  max-issues-per-linter: 0
`
}

func TestReadThresholds(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    thresholds
		wantErr string
	}{
		{name: "the real layout", content: config("30", "100", "60"), want: thresholds{30, 100, 60}},
		{name: "quoted, with a comment", content: config(`"25" # tighter`, "'80'", "50"), want: thresholds{25, 80, 50}},
		{name: "a limit missing", content: strings.Replace(config("30", "100", "60"), "      statements: 60\n", "", 1),
			wantErr: "linters.settings.funlen.statements is \"\""},
		{name: "not a number", content: config("thirty", "100", "60"), wantErr: "min-complexity is \"thirty\""},
		{name: "zero", content: config("30", "0", "60"), wantErr: "funlen.lines is \"0\""},
		{name: "under another key", content: strings.Replace(config("30", "100", "60"), "  settings:", "  other:", 1),
			wantErr: "not a positive limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, t.TempDir(), ".golangci.yml", tt.content)
			got, err := readThresholds(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("readThresholds() error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("readThresholds() = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
	if _, err := readThresholds(filepath.Join(t.TempDir(), "missing.yml")); err == nil {
		t.Error("readThresholds() of a missing file: no error")
	}
}

// TestCounting checks the counts against what funlen v0.2.0 reported for the
// fixture, with its limits set to 1.
func TestCounting(t *testing.T) {
	src, err := parseSource("testdata", fixtureName)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		line              int
		lines, statements int
	}{
		{plainLine, 2, 2},
		{handleLine, 1, 1},
		{addLine, 1, 1},
		{initLine, 1, 1},
		{countedLine, 32, 23},
		{75, -1, 1}, // a one-line func: funlen subtracts the func line from the brace line, less one
	}
	for _, tt := range tests {
		fd := src.funcs[tt.line]
		if fd == nil {
			t.Fatalf("no func at line %d", tt.line)
		}
		if got := src.lines(fd); got != tt.lines {
			t.Errorf("%s: lines = %d, want %d", fd.Name.Name, got, tt.lines)
		}
		if got := countStatements(fd.Body.List); got != tt.statements {
			t.Errorf("%s: statements = %d, want %d", fd.Name.Name, got, tt.statements)
		}
	}
}

func TestMeasure(t *testing.T) {
	limits := thresholds{1, 1, 1}
	findings := []finding{
		{"funlen", "Function 'plain' has too many statements (2 > 1)", fixtureName, plainLine},
		{"funlen", "Function 'counted' has too many statements (23 > 1)", fixtureName, countedLine},
		{"gocognit", "cognitive complexity 9 of func `counted` is high (> 1)", fixtureName, countedLine},
		{"gocognit", "cognitive complexity 2 of func `(*Server).Handle` is high (> 1)", fixtureName, handleLine},
		{"gocognit", "cognitive complexity 3 of func `(*Set[T]).Add` is high (> 1)", fixtureName, addLine},
		{"gocognit", "cognitive complexity 4 of func `init` is high (> 1)", fixtureName, initLine},
	}
	got, err := measure("testdata", findings, limits)
	if err != nil {
		t.Fatal(err)
	}
	want := map[key]metrics{
		{"src", "plain"}:           {0, 2, 2},
		{"src", "counted"}:         {9, 32, 23},
		{"src", "Server.Handle"}:   {2, 1, 1},
		{"src", "Set.Add"}:         {3, 1, 1},
		{"src", "init@fixture.go"}: {4, 1, 1},
	}
	if len(got) != len(want) {
		t.Fatalf("measure() found %d functions, want %d: %v", len(got), len(want), got)
	}
	for k, m := range want {
		if got[k] == nil || got[k].m != m {
			t.Errorf("measure()[%v] = %v, want %v", k, got[k], m)
		}
	}
	if at := got[key{"src", "counted"}].at; at != "src/fixture.go:37" {
		t.Errorf("counted is at %q, want src/fixture.go:37", at)
	}
}

func TestMeasureErrors(t *testing.T) {
	limits := thresholds{1, 1, 1}
	tests := []struct {
		name    string
		f       finding
		wantErr string
	}{
		{"no func there", finding{"funlen", "Function 'plain' has too many statements (2 > 1)", fixtureName, 5}, "no func there"},
		{"another name", finding{"funlen", "Function 'other' has too many statements (2 > 1)", fixtureName, plainLine}, "reports other"},
		{"another limit", finding{"funlen", "Function 'plain' has too many statements (2 > 9)", fixtureName, plainLine}, "limit for statements is 9"},
		{"another count", finding{"funlen", "Function 'plain' is too long (3 > 1)", fixtureName, plainLine}, "no longer matches funlen's"},
		{"the other linter's message", finding{"funlen", "cognitive complexity 2 of func `plain` is high (> 1)", fixtureName, plainLine}, "other linter's"},
		{"an unknown message", finding{"gocognit", "something else", fixtureName, plainLine}, "can't read"},
		{"a missing file", finding{"funlen", "Function 'x' is too long (2 > 1)", "src/missing.go", 1}, "parse src/missing.go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := measure("testdata", []finding{tt.f}, limits)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("measure() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestReadReport(t *testing.T) {
	dir := t.TempDir()
	good := writeReport(t, dir, []finding{{"gocognit", "cognitive complexity 31 of func `f` is high (> 30)", "a.go", 3}})
	got, err := readReport(good)
	if err != nil || len(got) != 1 || got[0] != (finding{"gocognit", "cognitive complexity 31 of func `f` is high (> 30)", "a.go", 3}) {
		t.Fatalf("readReport() = %v, %v", got, err)
	}
	empty := writeFile(t, dir, "empty.json", `{"Issues":null}`)
	if got, err := readReport(empty); err != nil || len(got) != 0 {
		t.Errorf("readReport() of no issues = %v, %v; want none", got, err)
	}
	other := writeFile(t, dir, "other.json", `{"Issues":[{"FromLinter":"typecheck","Text":"undefined: x","Pos":{"Filename":"a.go","Line":1}}]}`)
	if _, err := readReport(other); err == nil || !strings.Contains(err.Error(), "didn't measure the whole tree") {
		t.Errorf("readReport() of a typecheck finding: error = %v", err)
	}
	bad := writeFile(t, dir, "bad.json", `{"Issues":`)
	if _, err := readReport(bad); err == nil {
		t.Error("readReport() of broken JSON: no error")
	}
	if _, err := readReport(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("readReport() of a missing file: no error")
	}
}

func TestReadBaseline(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{"too few fields", "pkg f 1 2\n", "want <package dir>"},
		{"not a count", "pkg f 1 x -\n", "lines of f is \"x\""},
		{"a zero", "pkg f 0 - -\n", "not a count or -"},
		{"all within", "pkg f - - -\n", "doesn't belong in the baseline"},
		{"twice", "pkg f 31 - -\npkg f 32 - -\n", "listed twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, t.TempDir(), "baseline", tt.content)
			if _, _, err := readBaseline(path); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("readBaseline() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
	path := writeFile(t, t.TempDir(), "baseline", "# one\n# two\n\npkg A.f 31 - 70\n# later\nother g - 120 -\n")
	header, base, err := readBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(header, "|") != "# one|# two|" {
		t.Errorf("header = %q", header)
	}
	want := map[key]metrics{{"pkg", "A.f"}: {31, 0, 70}, {"other", "g"}: {0, 120, 0}}
	if len(base) != 2 || base[key{"pkg", "A.f"}] != want[key{"pkg", "A.f"}] || base[key{"other", "g"}] != want[key{"other", "g"}] {
		t.Errorf("readBaseline() = %v, want %v", base, want)
	}
}

func TestCompareAndLower(t *testing.T) {
	limits := thresholds{30, 100, 60}
	k := key{"pkg", "f"}
	tests := []struct {
		name      string
		now       metrics // what was measured; a zero cognitive is gocognit's silence
		base      map[key]metrics
		wantFails []string
		wantNotes []string
		wantLower map[key]metrics
	}{
		{name: "unchanged", now: metrics{40, 120, 50}, base: map[key]metrics{k: {40, 120, 0}},
			wantLower: map[key]metrics{k: {40, 120, 0}}},
		{name: "grew", now: metrics{41, 120, 50}, base: map[key]metrics{k: {40, 120, 0}},
			wantFails: []string{"cognitive complexity rose to 41 from its baseline 40"},
			wantLower: map[key]metrics{k: {40, 120, 0}}},
		{name: "grew past a threshold", now: metrics{40, 120, 61}, base: map[key]metrics{k: {40, 120, 0}},
			wantFails: []string{"statements is 61, over its threshold 60, and it was within it"},
			wantLower: map[key]metrics{k: {40, 120, 0}}},
		{name: "new", now: metrics{0, 101, 10}, base: map[key]metrics{},
			wantFails: []string{"isn't in the baseline: lines 101 (> 100)"},
			wantLower: map[key]metrics{}},
		{name: "went down", now: metrics{35, 90, 10}, base: map[key]metrics{k: {40, 120, 0}},
			wantNotes: []string{"went down (cognitive complexity 35 (> 30))"},
			wantLower: map[key]metrics{k: {35, 0, 0}}},
		{name: "gone", now: metrics{}, base: map[key]metrics{k: {40, 120, 0}},
			wantNotes: []string{"within every threshold now, or gone"},
			wantLower: map[key]metrics{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cur := map[key]*function{}
			if tt.now != (metrics{}) {
				cur[k] = &function{at: "f.go:1", m: tt.now}
			}
			v := compare(cur, tt.base, limits)
			matchAll(t, "fails", v.fails, tt.wantFails)
			matchAll(t, "notes", v.notes, tt.wantNotes)
			got := lower(cur, tt.base, limits)
			if len(got) != len(tt.wantLower) || got[k] != tt.wantLower[k] {
				t.Errorf("lower() = %v, want %v", got, tt.wantLower)
			}
		})
	}
}

// matchAll checks that each got message holds the matching want text.
func matchAll(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %q, want %d holding %q", what, got, len(want), want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("%s[%d] = %q, want it to hold %q", what, i, got[i], want[i])
		}
	}
}

// tree is a checkout for run: the fixture, a config whose limits only
// counted is over (cognitive 9 > 5, 32 lines > 10, 23 statements > 10), and
// the report golangci-lint writes for it.
func tree(t *testing.T) (dir string, args []string) {
	t.Helper()
	dir = t.TempDir()
	src, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(fixtureName)))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, fixtureName, string(src))
	cfg := writeFile(t, dir, ".golangci.yml", config("5", "10", "10"))
	report := writeReport(t, dir, []finding{
		{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, countedLine},
		{"funlen", "Function 'counted' has too many statements (23 > 10)", fixtureName, countedLine},
	})
	return dir, []string{"-lint", report, "-config", cfg, "-root", dir, "-baseline", filepath.Join(dir, "baseline")}
}

// runIn runs the command with args and returns its exit status and output.
func runIn(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		baseline   string // "" writes none
		extra      []string
		wantCode   int
		wantOut    string
		wantErr    string
		wantFile   string // the baseline after the run, if it is checked
		fileHolds  string
		fileLacks  string
		noBaseline bool
	}{
		{name: "within its baseline", baseline: "src counted 9 32 23\n", wantCode: 0,
			wantOut: "Complexity ratchet OK: 1 functions over the thresholds"},
		{name: "grew", baseline: "src counted 8 32 23\n", wantCode: 1,
			wantErr: "src counted (src/fixture.go:37): cognitive complexity rose to 9 from its baseline 8"},
		{name: "grew past a threshold", baseline: "src counted 9 32 -\n", wantCode: 1,
			wantErr: "statements is 23, over its threshold 10, and it was within it"},
		{name: "new", baseline: "src other 40 - -\n", wantCode: 1,
			wantErr: "src counted (src/fixture.go:37) is over the thresholds and isn't in the baseline: cognitive complexity 9 (> 5), lines 32 (> 10), statements 23 (> 10)",
			wantOut: "src other is within every threshold now, or gone"},
		{name: "went down", baseline: "src counted 12 40 23\n", wantCode: 0,
			wantOut: "NOTE: src counted went down"},
		{name: "update lowers", baseline: "# kept\nsrc counted 12 40 23\nsrc other 40 - -\n", extra: []string{"-update"}, wantCode: 0,
			wantOut: "Updated", fileHolds: "# kept\nsrc counted 9 32 23\n", fileLacks: "other"},
		{name: "update never raises", baseline: "src counted 8 32 23\n", extra: []string{"-update"}, wantCode: 1,
			wantErr: "rose to 9 from its baseline 8", fileHolds: "src counted 8 32 23\n"},
		{name: "update never adds", baseline: "src other 40 - -\n", extra: []string{"-update"}, wantCode: 1,
			wantErr: "isn't in the baseline", fileLacks: "counted"},
		{name: "init refuses an existing baseline", baseline: "src counted 9 32 23\n", extra: []string{"-init"}, wantCode: 2,
			wantErr: "-init writes only a first baseline"},
		{name: "init writes a first one", noBaseline: true, extra: []string{"-init"}, wantCode: 0,
			wantOut: "Wrote", fileHolds: "# CargoShip complexity ratchet baseline (#3114)", fileLacks: "other"},
		{name: "no baseline", noBaseline: true, wantCode: 2, wantErr: "read baseline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, args := tree(t)
			path := filepath.Join(dir, "baseline")
			if !tt.noBaseline {
				writeFile(t, dir, "baseline", tt.baseline)
			}
			code, stdout, stderr := runIn(append(args, tt.extra...)...)
			if code != tt.wantCode {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.wantCode, stdout, stderr)
			}
			if !strings.Contains(stdout, tt.wantOut) {
				t.Errorf("stdout = %q, want it to hold %q", stdout, tt.wantOut)
			}
			if !strings.Contains(stderr, tt.wantErr) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, tt.wantErr)
			}
			if tt.fileHolds == "" && tt.fileLacks == "" {
				return
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), tt.fileHolds) || (tt.fileLacks != "" && strings.Contains(string(data), tt.fileLacks)) {
				t.Errorf("baseline = %q, want it to hold %q and not %q", data, tt.fileHolds, tt.fileLacks)
			}
		})
	}
}

func TestRunUsage(t *testing.T) {
	_, args := tree(t)
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no report", []string{"-baseline", "x"}, "-lint is required"},
		{"an argument", append(args, "extra"), `unexpected argument "extra"`},
		{"update and init", append(args, "-update", "-init"), "don't combine"},
		{"an unknown flag", []string{"-nope"}, "flag provided but not defined"},
		{"help", []string{"-h"}, "Usage of complexityratchet"},
		{"a missing config", append(args, "-config", "missing.yml"), "read thresholds"},
		{"a missing report", append(args, "-lint", "missing.json"), "read report"},
		{"a missing source", append(args, "-root", t.TempDir()), "parse src/fixture.go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := runIn(tt.args...)
			if code != 2 || !strings.Contains(stderr, tt.wantErr) {
				t.Fatalf("exit %d, stderr %q; want 2 and %q", code, stderr, tt.wantErr)
			}
		})
	}
}
