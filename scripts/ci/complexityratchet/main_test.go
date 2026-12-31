package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fixture's functions and the lines their func keywords are on.
const (
	plainLine   = 14
	handleLine  = 21
	addLine     = 26
	initLine    = 30
	init2Line   = 77 // a second init
	countedLine = 37
	countedIf   = 38               // counted's if
	countedFor  = 44               // a line inside counted, for a second nestif finding
	fixtureName = "src/fixture.go" // under testdata
	windowsName = "src/fixture_windows.go"
	windowsLine = 9 // its plain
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
func writeReport(t *testing.T, dir, name string, findings []finding) string {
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
	return writeFile(t, dir, name, string(data))
}

// config is a .golangci.yml with the given limits, laid out as the real one is.
func config(cognitive, nesting, lines, statements string) string {
	return `version: "2"
linters:
  default: none
  enable:
    - errcheck
  settings:
    gocognit:
      min-complexity: ` + cognitive + `
    nestif:
      min-complexity: ` + nesting + `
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

// nestifText is nestif's message for an if of the given complexity.
func nestifText(n string) string {
	return "`if c` has complex nested blocks (complexity: " + n + ")"
}

func TestReadThresholds(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    thresholds
		wantErr string
	}{
		{name: "the real layout", content: config("30", "5", "100", "60"), want: thresholds{30, 5, 100, 60}},
		{name: "quoted, with a comment", content: config(`"25" # tighter`, "4", "'80'", "50"), want: thresholds{25, 4, 80, 50}},
		{name: "a limit missing", content: strings.Replace(config("30", "5", "100", "60"), "      statements: 60\n", "", 1),
			wantErr: "linters.settings.funlen.statements is \"\""},
		{name: "nestif's limit missing", content: strings.Replace(config("30", "5", "100", "60"), "    nestif:\n      min-complexity: 5\n", "", 1),
			wantErr: "linters.settings.nestif.min-complexity is \"\""},
		{name: "not a number", content: config("thirty", "5", "100", "60"), wantErr: "gocognit.min-complexity is \"thirty\""},
		{name: "zero", content: config("30", "5", "0", "60"), wantErr: "funlen.lines is \"0\""},
		{name: "under another key", content: strings.Replace(config("30", "5", "100", "60"), "  settings:", "  other:", 1),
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

// TestThresholds checks that nestif's limit counts as over, as nestif
// reports it, and the others' don't.
func TestThresholds(t *testing.T) {
	limits := thresholds{30, 5, 100, 60}
	tests := []struct {
		metric, n int
		want      bool
		bound     string
	}{
		{cognitive, 30, false, "> 30"},
		{cognitive, 31, true, "> 30"},
		{nesting, 4, false, "a chain >= 5"},
		{nesting, 5, true, "a chain >= 5"},
		{lines, 100, false, "> 100"},
		{statements, 61, true, "> 60"},
	}
	for _, tt := range tests {
		if got := limits.isOver(tt.metric, tt.n); got != tt.want {
			t.Errorf("isOver(%s, %d) = %v, want %v", metricDefs[tt.metric].name, tt.n, got, tt.want)
		}
		if got := limits.bound(tt.metric); got != tt.bound {
			t.Errorf("bound(%s) = %q, want %q", metricDefs[tt.metric].name, got, tt.bound)
		}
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
		fd := src.byLine[tt.line]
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
	limits := thresholds{1, 1, 1, 1}
	findings := []finding{
		{"gocognit", "cognitive complexity 7 of func `plain` is high (> 1)", fixtureName, plainLine},
		{"funlen", "Function 'plain' has too many statements (2 > 1)", fixtureName, plainLine},
		{"funlen", "Function 'plain' has too many statements (3 > 1)", windowsName, windowsLine},
		{"funlen", "Function 'counted' has too many statements (23 > 1)", fixtureName, countedLine},
		{"gocognit", "cognitive complexity 9 of func `counted` is high (> 1)", fixtureName, countedLine},
		{"nestif", nestifText("4"), fixtureName, countedIf},
		{"nestif", nestifText("6"), fixtureName, countedFor},
		{"nestif", nestifText("2"), fixtureName, countedFor + 2},
		// A condition written over two lines, as go/printer prints it.
		{"nestif", "`if a &&\n\tb` has complex nested blocks (complexity: 1)", fixtureName, countedFor + 4},
		{"gocognit", "cognitive complexity 2 of func `(*Server).Handle` is high (> 1)", fixtureName, handleLine},
		{"gocognit", "cognitive complexity 3 of func `(*Set[T]).Add` is high (> 1)", fixtureName, addLine},
		{"gocognit", "cognitive complexity 4 of func `init` is high (> 1)", fixtureName, initLine},
		{"gocognit", "cognitive complexity 5 of func `init` is high (> 1)", fixtureName, init2Line},
	}
	got, err := measure("testdata", findings, limits)
	if err != nil {
		t.Fatal(err)
	}
	want := map[key]metrics{
		"src/fixture.go:plain":         {7, 0, 2, 2}, // two declarations, two entries
		"src/fixture_windows.go:plain": {0, 0, 3, 3},
		"src/fixture.go:counted":       {9, 13, 32, 23}, // nestif: 4 + 6 + 2 + 1, every chain
		"src/fixture.go:Server.Handle": {2, 0, 1, 1},
		"src/fixture.go:Set.Add":       {3, 0, 1, 1},
		"src/fixture.go:init#1":        {4, 0, 1, 1},
		"src/fixture.go:init#2":        {5, 0, 1, 1}, // a second init is its own entry
	}
	if len(got) != len(want) {
		t.Fatalf("measure() found %d functions, want %d: %v", len(got), len(want), got)
	}
	for k, m := range want {
		if got[k] == nil || got[k].m != m {
			t.Errorf("measure()[%v] = %v, want %v", k, got[k], m)
		}
	}
	if line := got["src/fixture.go:counted"].line; line != countedLine {
		t.Errorf("counted is at line %d, want %d", line, countedLine)
	}
	if line := got["src/fixture_windows.go:plain"].line; line != windowsLine {
		t.Errorf("the windows plain is at line %d, want %d", line, windowsLine)
	}
}

func TestMeasureErrors(t *testing.T) {
	limits := thresholds{1, 3, 1, 1}
	tests := []struct {
		name    string
		f       finding
		wantErr string
	}{
		{"no func there", finding{"funlen", "Function 'plain' has too many statements (2 > 1)", fixtureName, 5}, "no func there"},
		{"another name", finding{"funlen", "Function 'other' has too many statements (2 > 1)", fixtureName, plainLine}, "reports other"},
		{"another limit", finding{"funlen", "Function 'plain' has too many statements (2 > 9)", fixtureName, plainLine}, "limit for statements is 9"},
		{"another count", finding{"funlen", "Function 'plain' is too long (3 > 1)", fixtureName, plainLine}, "no longer matches funlen's"},
		{"the other linter's message", finding{"funlen", "cognitive complexity 2 of func `plain` is high (> 1)", fixtureName, plainLine},
			"wrote a message of gocognit's"},
		{"nestif's message from gocognit", finding{"gocognit", nestifText("4"), fixtureName, countedLine}, "wrote a message of nestif's"},
		{"an if outside every func", finding{"nestif", nestifText("4"), fixtureName, 1}, "outside every func"},
		{"nestif under the ratchet's limit", finding{"nestif", nestifText("0"), fixtureName, countedIf}, "under the ratchet's config's limit 1"},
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

func TestReadReports(t *testing.T) {
	dir := t.TempDir()
	a := finding{"gocognit", "cognitive complexity 31 of func `f` is high (> 30)", "b.go", 3}
	b := finding{"nestif", nestifText("5"), "a.go", 9}
	c := finding{"funlen", "Function 'g' is too long (101 > 100)", "a.go", 2}
	linux := writeReport(t, dir, "linux.json", []finding{a, b})
	windows := writeReport(t, dir, "windows.json", []finding{b, c}) // b in both: one finding
	got, err := readReports([]string{linux, windows})
	if err != nil || !slices.Equal(got, []finding{c, b, a}) {
		t.Fatalf("readReports() = %v, %v; want %v, sorted and deduped", got, err, []finding{c, b, a})
	}
	empty := writeFile(t, dir, "empty.json", `{"Issues":null}`)
	if got, err := readReports([]string{empty}); err != nil || len(got) != 0 {
		t.Errorf("readReports() of no issues = %v, %v; want none", got, err)
	}
	if got, err := readReports(nil); err != nil || len(got) != 0 {
		t.Errorf("readReports() of no reports = %v, %v; want none", got, err)
	}
	other := writeFile(t, dir, "other.json", `{"Issues":[{"FromLinter":"typecheck","Text":"undefined: x","Pos":{"Filename":"a.go","Line":1}}]}`)
	if _, err := readReports([]string{linux, other}); err == nil || !strings.Contains(err.Error(), "didn't measure the whole tree") {
		t.Errorf("readReports() of a typecheck finding: error = %v", err)
	}
	bad := writeFile(t, dir, "bad.json", `{"Issues":`)
	if _, err := readReports([]string{bad}); err == nil {
		t.Error("readReports() of broken JSON: no error")
	}
	if _, err := readReports([]string{filepath.Join(dir, "missing.json")}); err == nil {
		t.Error("readReports() of a missing file: no error")
	}
}

func TestReadBaseline(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{"too few fields", "pkg/a.go:f 1 2 3\n", "want <file>:<func>"},
		{"the old two-column key", "pkg f 1 - - -\n", "want <file>:<func>"},
		{"not a count", "pkg/a.go:f 1 - x -\n", "lines of pkg/a.go:f is \"x\""},
		{"a zero", "pkg/a.go:f 0 - - -\n", "not a count or -"},
		{"all within", "pkg/a.go:f - - - -\n", "doesn't belong in the baseline"},
		{"not a file and func", "pkg.f 31 - - -\n", "is not <file>:<func>"},
		{"no func", "pkg/a.go: 31 - - -\n", "is not <file>:<func>"},
		{"twice", "pkg/a.go:f 31 - - -\npkg/a.go:f 32 - - -\n", "listed twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, t.TempDir(), "baseline", tt.content)
			if _, _, err := readBaseline(path); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("readBaseline() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
	path := writeFile(t, t.TempDir(), "baseline", "# one\n# two\n\npkg/a.go:A.f 31 6 - 70\n# later\nother/b.go:init#2 - - 120 -\n")
	header, base, err := readBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(header, "|") != "# one|# two|" {
		t.Errorf("header = %q", header)
	}
	want := map[key]metrics{"pkg/a.go:A.f": {31, 6, 0, 70}, "other/b.go:init#2": {0, 0, 120, 0}}
	if len(base) != 2 || base["pkg/a.go:A.f"] != want["pkg/a.go:A.f"] || base["other/b.go:init#2"] != want["other/b.go:init#2"] {
		t.Errorf("readBaseline() = %v, want %v", base, want)
	}
}

func TestCompareAndLower(t *testing.T) {
	limits := thresholds{30, 5, 100, 60}
	k := key("pkg/f.go:f")
	tests := []struct {
		name      string
		now       metrics // what was measured; a zero cognitive or nestif is the linter's silence
		deepest   int     // the deepest if chain; 0 is now's nestif total, as for one chain
		base      map[key]metrics
		wantFails []string
		wantNotes []string
		wantLower map[key]metrics
	}{
		{name: "a chain flattened under the threshold and another deepened", now: metrics{40, 47, 120, 50}, deepest: 43,
			base:      map[key]metrics{k: {40, 45, 120, 0}}, // chains of 5 and 40, now 4 and 43
			wantFails: []string{"nestif total rose to 47 from its baseline 45"},
			wantLower: map[key]metrics{k: {40, 45, 120, 0}}},
		{name: "every chain under the threshold", now: metrics{40, 12, 120, 50}, deepest: 4,
			base:      map[key]metrics{k: {40, 10, 120, 0}},
			wantNotes: []string{"went down (cognitive complexity 40 (> 30), lines 120 (> 100))"},
			wantLower: map[key]metrics{k: {40, 0, 120, 0}}},
		{name: "unchanged", now: metrics{40, 6, 120, 50}, base: map[key]metrics{k: {40, 6, 120, 0}},
			wantLower: map[key]metrics{k: {40, 6, 120, 0}}},
		{name: "grew", now: metrics{41, 6, 120, 50}, base: map[key]metrics{k: {40, 6, 120, 0}},
			wantFails: []string{"cognitive complexity rose to 41 from its baseline 40"},
			wantLower: map[key]metrics{k: {40, 6, 120, 0}}},
		{name: "nested deeper", now: metrics{40, 8, 120, 50}, base: map[key]metrics{k: {40, 6, 120, 0}},
			wantFails: []string{"nestif total rose to 8 from its baseline 6"},
			wantLower: map[key]metrics{k: {40, 6, 120, 0}}},
		{name: "nested to the limit", now: metrics{40, 5, 120, 50}, base: map[key]metrics{k: {40, 0, 120, 0}},
			wantFails: []string{"nestif total is 5 (a chain >= 5), and it was within the threshold"},
			wantLower: map[key]metrics{k: {40, 0, 120, 0}}},
		{name: "grew past a threshold", now: metrics{40, 0, 120, 61}, base: map[key]metrics{k: {40, 0, 120, 0}},
			wantFails: []string{"statements is 61 (> 60), and it was within the threshold"},
			wantLower: map[key]metrics{k: {40, 0, 120, 0}}},
		{name: "new", now: metrics{0, 5, 101, 10}, base: map[key]metrics{},
			wantFails: []string{"isn't in the baseline: nestif total 5 (a chain >= 5), lines 101 (> 100)"},
			wantLower: map[key]metrics{}},
		{name: "went down", now: metrics{35, 0, 90, 10}, base: map[key]metrics{k: {40, 7, 120, 0}},
			wantNotes: []string{"went down (cognitive complexity 35 (> 30))"},
			wantLower: map[key]metrics{k: {35, 0, 0, 0}}},
		{name: "gone", now: metrics{}, base: map[key]metrics{k: {40, 6, 120, 0}},
			wantNotes: []string{"within every threshold now, or gone"},
			wantLower: map[key]metrics{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cur := map[key]*function{}
			if tt.now != (metrics{}) {
				cur[k] = &function{line: 1, m: tt.now, deepest: cmp.Or(tt.deepest, tt.now[nesting])}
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

// checkout is a tree for run: the fixture, a config whose limits only
// counted is over (cognitive 9 > 5, nestif 4 >= 3, 32 lines > 10, 23
// statements > 10), the reports golangci-lint writes for it, one a build
// configuration, and the list of its sources. It returns the arguments to run
// the ratchet on it.
func checkout(t *testing.T) (dir string, args []string) {
	t.Helper()
	dir = t.TempDir()
	src, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(fixtureName)))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, fixtureName, string(src))
	cfg := writeFile(t, dir, ".golangci.yml", config("5", "3", "10", "10"))
	gocognit := finding{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, countedLine}
	linux := writeReport(t, dir, "linux.json", []finding{
		gocognit,
		{"nestif", nestifText("4"), fixtureName, countedIf},
	})
	windows := writeReport(t, dir, "windows.json", []finding{
		gocognit,
		{"funlen", "Function 'counted' has too many statements (23 > 10)", fixtureName, countedLine},
	})
	sources := writeFile(t, dir, "sources.list", fixtureName+"\n")
	built := writeFile(t, dir, "built.list", filepath.Join(dir, fixtureName)+"\n")
	return dir, []string{
		"-lint", linux, "-lint", windows, "-built", built,
		"-sources", sources, "-allowlist", filepath.Join(dir, "allowlist"),
		"-config", cfg, "-root", dir, "-baseline", filepath.Join(dir, "baseline"),
	}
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
		extra      func(t *testing.T, dir string) []string
		wantCode   int
		wantOut    string
		wantErr    string
		errLacks   string
		fileHolds  string // what the baseline holds after the run, if it is checked
		fileLacks  string
		noBaseline bool
	}{
		{name: "within its baseline", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			wantOut: "Complexity ratchet OK: 1 functions over the thresholds"},
		{name: "grew", baseline: "src/fixture.go:counted 8 4 32 23\n", wantCode: 1,
			wantErr: "src/fixture.go:counted (line 37): cognitive complexity rose to 9 from its baseline 8"},
		{name: "nested deeper", baseline: "src/fixture.go:counted 9 3 32 23\n", wantCode: 1,
			wantErr: "src/fixture.go:counted (line 37): nestif total rose to 4 from its baseline 3"},
		{name: "grew past a threshold", baseline: "src/fixture.go:counted 9 4 32 -\n", wantCode: 1,
			wantErr: "statements is 23 (> 10), and it was within the threshold"},
		{name: "new", baseline: "src/fixture.go:other 40 - - -\n", wantCode: 1,
			wantErr: "src/fixture.go:counted (line 37) is over the thresholds and isn't in the baseline: " +
				"cognitive complexity 9 (> 5), nestif total 4 (a chain >= 3), lines 32 (> 10), statements 23 (> 10)",
			wantOut: "src/fixture.go:other is within every threshold now, or gone"},
		{name: "went down", baseline: "src/fixture.go:counted 12 5 40 23\n", wantCode: 0,
			wantOut: "NOTE: src/fixture.go:counted went down"},
		{name: "new code in a new function", baseline: "src/fixture.go:other 40 - - -\n", wantCode: 1,
			extra:   newCode(finding{"nestif", nestifText("4"), fixtureName, countedIf}),
			wantErr: "FAIL: new or changed code is over a threshold: src/fixture.go:38: `if c` has complex nested blocks (complexity: 4) (nestif)"},
		{name: "a new chain under the threshold in a function within every threshold", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra: func(t *testing.T, dir string) []string {
				chain := finding{"nestif", nestifText("2"), fixtureName, plainLine + 1}
				return append(newCode(chain)(t, dir), "-lint", writeReport(t, dir, "chain.json", []finding{chain}))
			},
			wantOut: "Complexity ratchet OK: 1 functions over the thresholds", errLacks: "plain"},
		{name: "an if chain's head edited in a grandfathered function, nothing grown", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   newCode(finding{"nestif", nestifText("4"), fixtureName, countedIf}),
			wantOut: "Complexity ratchet OK", errLacks: "new or changed code"},
		{name: "a new if chain in a grandfathered function", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 1,
			extra: func(t *testing.T, dir string) []string {
				chain := finding{"nestif", nestifText("3"), fixtureName, countedFor}
				return append(newCode(chain)(t, dir), "-lint", writeReport(t, dir, "chain.json", []finding{chain}))
			},
			wantErr: "src/fixture.go:counted (line 37): nestif total rose to 7 from its baseline 4", errLacks: "new or changed code"},
		{name: "a changed signature in a grandfathered function, within its baseline", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   newCode(finding{"funlen", "Function 'counted' has too many statements (23 > 10)", fixtureName, countedLine}),
			wantOut: "Complexity ratchet OK"},
		{name: "a package error", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 2,
			extra: func(t *testing.T, dir string) []string {
				return []string{"-built", writeFile(t, dir, "broken.list", "error example.com/x \"x.go:1:1: expected 'package'\"\n")}
			},
			wantErr: "go list reports these package errors, and golangci-lint would skip the packages:\n  example.com/x: x.go:1:1: expected 'package'"},
		{name: "a package that builds nothing here", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra: func(t *testing.T, dir string) []string {
				return []string{"-built", writeFile(t, dir, "nogo.list", "error example.com/w \"build constraints exclude all Go files in /w\"\n")}
			},
			wantOut: "Complexity ratchet OK"},
		{name: "renamed, its baseline line edited", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   newCode(finding{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, countedLine}),
			wantOut: "Complexity ratchet OK"},
		{name: "renamed and grown", baseline: "src/fixture.go:counted 8 4 32 23\n", wantCode: 1,
			extra:   newCode(finding{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, countedLine}),
			wantErr: "FAIL: new or changed code is over a threshold: src/fixture.go:37: cognitive complexity 9"},
		{name: "renamed, its baseline line not edited", baseline: "src/fixture.go:old 9 4 32 23\n", wantCode: 1,
			extra:   newCode(finding{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, countedLine}),
			wantErr: "isn't in the baseline"},
		{name: "a new-code finding outside a func", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 2,
			extra:   newCode(finding{"gocognit", "cognitive complexity 9 of func `counted` is high (> 5)", fixtureName, 5}),
			wantErr: "no func there"},
		{name: "new code within", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   newCode(),
			wantOut: "Complexity ratchet OK"},
		{name: "a nolint", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 1,
			extra:   nolintArgs("//nolint:errcheck, funlen // too long\n"),
			wantErr: "hides the function from the ratchet: src/hidden.go:3: //nolint:errcheck, funlen // too long"},
		{name: "a nolint of another linter", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   nolintArgs("//nolint:errcheck // fine\n"),
			wantOut: "Complexity ratchet OK"},
		{name: "a stale allowlist entry", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 1,
			extra: func(t *testing.T, dir string) []string {
				writeFile(t, dir, "allowlist", "src/fixture.go a reason\n")
				return nil
			},
			wantErr: "lists src/fixture.go, which the ratchet measures now (or which is gone): remove it"},
		{name: "a file no configuration builds", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 2,
			extra:   unbuilt(""),
			wantErr: "can't measure these files, and " /* the allowlist path follows */},
		{name: "a file no configuration builds, allowlisted", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 0,
			extra:   unbuilt("src/fixture_plan9.go plan9 only\n"),
			wantOut: "Complexity ratchet OK"},
		{name: "update lowers", baseline: "# kept\nsrc/fixture.go:counted 12 5 40 23\nsrc/fixture.go:other 40 - - -\n", wantCode: 0,
			extra:   flags("-update"),
			wantOut: "Updated", fileHolds: "# kept\nsrc/fixture.go:counted 9 4 32 23\n", fileLacks: "other"},
		{name: "update never raises", baseline: "src/fixture.go:counted 8 4 32 23\n", wantCode: 1,
			extra:   flags("-update"),
			wantErr: "rose to 9 from its baseline 8", fileHolds: "src/fixture.go:counted 8 4 32 23\n"},
		{name: "update never adds", baseline: "src/fixture.go:other 40 - - -\n", wantCode: 1,
			extra:   flags("-update"),
			wantErr: "isn't in the baseline", fileLacks: "counted"},
		{name: "update refuses under a nolint", baseline: "src/fixture.go:counted 12 5 40 23\n", wantCode: 1,
			extra: func(t *testing.T, dir string) []string {
				return append(nolintArgs("// nolint: GOCOGNIT\n")(t, dir), "-update")
			},
			wantErr: "not writing the baseline while a //nolint hides functions", fileHolds: "src/fixture.go:counted 12 5 40 23\n"},
		{name: "update refuses a file no configuration builds", baseline: "src/fixture.go:counted 12 5 40 23\n", wantCode: 2,
			extra: func(t *testing.T, dir string) []string {
				return append(unbuilt("")(t, dir), "-update")
			},
			wantErr: "can't measure these files", fileHolds: "src/fixture.go:counted 12 5 40 23\n"},
		{name: "init refuses an existing baseline", baseline: "src/fixture.go:counted 9 4 32 23\n", wantCode: 2,
			extra:   flags("-init"),
			wantErr: "-init writes only a first baseline"},
		{name: "init writes a first one", noBaseline: true, wantCode: 0,
			extra:   flags("-init"),
			wantOut: "Wrote", fileHolds: "# CargoShip complexity ratchet baseline (#3114)", fileLacks: "other"},
		{name: "init refuses under a nolint", noBaseline: true, wantCode: 1,
			extra: func(t *testing.T, dir string) []string {
				return append(nolintArgs("//nolint\n")(t, dir), "-init")
			},
			wantErr: "not writing the baseline"},
		{name: "no baseline", noBaseline: true, wantCode: 2, wantErr: "read baseline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, args := checkout(t)
			path := filepath.Join(dir, "baseline")
			if !tt.noBaseline {
				writeFile(t, dir, "baseline", tt.baseline)
			}
			if tt.extra != nil {
				args = append(args, tt.extra(t, dir)...)
			}
			code, stdout, stderr := runIn(args...)
			if code != tt.wantCode {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.wantCode, stdout, stderr)
			}
			if !strings.Contains(stdout, tt.wantOut) {
				t.Errorf("stdout = %q, want it to hold %q", stdout, tt.wantOut)
			}
			if !strings.Contains(stderr, tt.wantErr) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, tt.wantErr)
			}
			if tt.errLacks != "" && strings.Contains(stderr, tt.errLacks) {
				t.Errorf("stderr = %q, want it to lack %q", stderr, tt.errLacks)
			}
			if tt.noBaseline && tt.fileHolds == "" {
				if _, err := os.Stat(path); err == nil {
					t.Error("the run wrote a baseline")
				}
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

// flags returns fixed extra arguments.
func flags(args ...string) func(*testing.T, string) []string {
	return func(*testing.T, string) []string { return args }
}

// newCode writes a new-code report of findings and returns its -new
// argument.
func newCode(findings ...finding) func(*testing.T, string) []string {
	return func(t *testing.T, dir string) []string {
		return []string{"-new", writeReport(t, dir, "new.json", findings)}
	}
}

// nolintArgs writes src/hidden.go, with comment on its third line, and a
// list naming it, and returns the -nolint argument.
func nolintArgs(comment string) func(*testing.T, string) []string {
	return func(t *testing.T, dir string) []string {
		writeFile(t, dir, "src/hidden.go", "package fixture\n\n"+comment+"func hidden() {}\n")
		return []string{"-nolint", writeFile(t, dir, "nolint.list", "src/hidden.go\n")}
	}
}

// unbuilt adds src/fixture_plan9.go, which neither configuration builds, to
// the sources, and writes the allowlist.
func unbuilt(allowlist string) func(*testing.T, string) []string {
	return func(t *testing.T, dir string) []string {
		writeFile(t, dir, "src/fixture_plan9.go", "package fixture\n\nfunc plan9() {}\n")
		writeFile(t, dir, "allowlist", allowlist)
		return []string{"-sources", writeFile(t, dir, "sources2.list", fixtureName+"\nsrc/fixture_plan9.go\n")}
	}
}

func TestRunUsage(t *testing.T) {
	_, args := checkout(t)
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no report", []string{"-baseline", "x"}, "-lint is required"},
		{"no sources", []string{"-lint", "x.json", "-built", "x.list"}, "-sources and -built are required"},
		{"no built list", []string{"-lint", "x.json", "-sources", "x.list"}, "-sources and -built are required"},
		{"a missing built list", append(args, "-built", "missing.list"), "read a built list"},
		{"an argument", append(args, "extra"), `unexpected argument "extra"`},
		{"update and init", append(args, "-update", "-init"), "don't combine"},
		{"an unknown flag", []string{"-nope"}, "flag provided but not defined"},
		{"help", []string{"-h"}, "Usage of complexityratchet"},
		{"a missing config", append(args, "-config", "missing.yml"), "read thresholds"},
		{"a missing report", append(args, "-lint", "missing.json"), "read report"},
		{"a missing new-code report", append(args, "-new", "missing.json"), "read report"},
		{"a missing nolint list", append(args, "-nolint", "missing.list"), "read the //nolint file list"},
		{"a missing source list", append(args, "-sources", "missing.list"), "read the source file list"},
		{"another root", append(args, "-root", t.TempDir()), "is not a file under"},
		{"write-config with a missing config", []string{"-write-config", filepath.Join(t.TempDir(), "x.yml"), "-config", "missing.yml"}, "read thresholds"},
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

func TestWriteConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := writeFile(t, dir, ".golangci.yml", config("31", "6", "101", "61"))
	out := filepath.Join(dir, "ratchet.yml")
	if code, _, stderr := runIn("-write-config", out, "-config", cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"gocognit:\n      min-complexity: 31\n",
		"nestif:\n      min-complexity: 1\n", // every chain; complexityratchet applies the 6
		"lines: 101\n      statements: 61\n",
		"relative-path-mode: wd\n",
		"generated: strict\n",
		"- path: _test\\.go\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the config lacks %q:\n%s", want, data)
		}
	}
	// The ratchet's config takes nothing but the thresholds: no other rule,
	// and no path, can hide a function.
	if strings.Count(string(data), "- path:") != 1 || strings.Contains(string(data), "paths:") {
		t.Errorf("the config has an exclusion besides _test.go:\n%s", data)
	}
	if err := writeLintConfig(filepath.Join(dir, "missing", "x.yml"), thresholds{1, 1, 1, 1}); err == nil {
		t.Error("writeLintConfig() into a missing directory: no error")
	}
}
