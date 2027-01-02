package cmd

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// printMode is how runAsMain wires a command's output.
type printMode int

const (
	// printsRaw is the CLI before #2815's second change: what a command
	// prints itself goes to os.Stdout and os.Stderr as it is. Only the
	// root's writers filter.
	printsRaw printMode = iota
	// printsPiped is main with stdout piped: stderr is filtered.
	printsPiped
	// printsTerminal is main with stdout a terminal: both are filtered.
	printsTerminal
)

func (m printMode) String() string {
	return [...]string{"raw", "piped", "terminal"}[m]
}

// runAsMain runs args as main does, in mode, with os.Stdout and os.Stderr
// pipes, and returns all that reached each pipe: what the root's writers
// wrote and what the command printed itself.
func runAsMain(t *testing.T, mode printMode, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	outR, outW, perr := os.Pipe()
	require.NoError(t, perr)
	errR, errW, perr := os.Pipe()
	require.NoError(t, perr)
	outC, errC := drainPipe(outR), drainPipe(errR)
	origOut, origErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	func() {
		defer func() { os.Stdout, os.Stderr = origOut, origErr }()
		if mode != printsRaw {
			defer termsafe.Filter(errW)()
		}
		if mode == printsTerminal {
			defer termsafe.Filter(outW)()
		}
		root := NewTerminalRootCmd(outW, errW, mode == printsTerminal, "test")
		root.SetArgs(args)
		err = root.Execute()
		require.NoError(t, FlushTerminal(root))
	}()
	require.NoError(t, outW.Close())
	require.NoError(t, errW.Close())
	return <-outC, <-errC, err
}

// TestDirectPrints_AreTheSameBytesForOrdinaryText pins #2815's second
// change, which moved what each command prints itself, about 1,650 calls of
// fmt.Print*, fmt.Fprint*(os.Stderr) and writers set to os.Stdout or
// os.Stderr, onto termsafe.Stdout and termsafe.Stderr. For text that holds
// nothing a terminal acts on, each command here writes the same bytes, on
// stdout and on stderr, as it did when those calls went to os.Stdout and
// os.Stderr themselves, piped and on a terminal. The set prints through each
// kind of call: termsafe.Printf (config, cost, budget, profile, estimate),
// stderr warnings (the pricing fallback; the unread-config warning went with
// #3171, which refuses the key instead), JSON
// encoders on stdout (cost history --json, cost estimate --json), and lines
// written raw (cost's headers, cost benchmark-compare's charts, estimate's
// and lifecycle's styled headers).
func TestDirectPrints_AreTheSameBytesForOrdinaryText(t *testing.T) {
	profiles := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(profiles, "cpu-1.prof"), []byte("x"), 0o600))
	stamp := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(filepath.Join(profiles, "cpu-1.prof"), stamp, stamp))
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "data.csv"), bytes.Repeat([]byte("a,b,c\n"), 500), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "notes.txt"), []byte("hello\n"), 0o600))

	commands := [][]string{
		{"config", "--show"},
		{"config", "--validate"},
		{"config", "--validate-detailed"},
		{"config", "--generate"},
		{"cost", "history"},
		{"cost", "history", "--json"},
		{"cost", "estimate", "--size", "100GB", "--region", "us-east-1"},
		{"cost", "estimate", "--size", "100GB", "--region", "us-east-1", "--json"},
		{"cost", "pricing", "--region", "us-east-1"},
		{"cost", "benchmark-compare", "--tool", "s5cmd", "--size-gb", "100", "--files", "1000", "--chart"},
		{"lifecycle", "--list-templates"},
		{"budget", "list"},
		{"budget", "status", "--global"},
		{"context", "list"},
		{"context", "show"},
		{"alerts", "config"},
		{"profile", "list", "--dir", profiles},
		{"estimate", source},
		{"info", "-v=false", "not-a-url"},
		{"--version"},
	}
	printed := 0
	for _, args := range commands {
		name := slices.Clone(args)
		for i, a := range name {
			if filepath.IsAbs(a) {
				name[i] = "DIR"
			}
		}
		t.Run(strings.Join(name, " "), func(t *testing.T) {
			configHome(t, "aws:\n  region: us-east-1\n")
			// go-homedir caches the first home the process sees, so the
			// context file was under another test's, and whether the first
			// run made the default context, and said so, and the next didn't,
			// was that test's doing (#3018's CI): under this home, and made
			// before the runs compared.
			homedir.Reset()
			t.Cleanup(homedir.Reset)
			_, _, _ = runAsMain(t, printsRaw, args...)
			out, errOut, err := runAsMain(t, printsRaw, args...)
			printed += len(out) + len(errOut)
			for _, mode := range []printMode{printsPiped, printsTerminal} {
				gotOut, gotErr, gotErrValue := runAsMain(t, mode, args...)
				assert.Equal(t, sameEachRun(out), sameEachRun(gotOut), "%v: stdout, %v", args, mode)
				assert.Equal(t, sameEachRun(errOut), sameEachRun(gotErr), "%v: stderr, %v", args, mode)
				assert.Equal(t, err == nil, gotErrValue == nil, "%v: the error, %v", args, mode)
			}
		})
	}
	assert.Greater(t, printed, 10000, "the commands printed next to nothing, so the test shows little")
}

// sameEachRun is out without what differs from one run of a command to the
// next whatever it prints through: each time of the run in it (runTimes),
// and the order of cost pricing's rows, a map's.
func sameEachRun(out string) string {
	for _, m := range runTimes {
		out = m.re.ReplaceAllString(out, m.with)
	}
	lines := strings.Split(out, "\n")
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// runTimes are the times of the run the commands here print, which two runs
// a second, a minute or a day apart print differently (#2869). Only the
// digits are masked: the zone after a time, and a date that isn't the run's,
// as the built-in pricing table's "verified 2026-12-03", are compared.
var runTimes = []struct {
	re   *regexp.Regexp
	with string
}{
	// A date and a time to the second, and any fraction: estimate's
	// Calculated (2006-01-02 15:04:05 MST), cost pricing's Last Updated
	// (RFC 3339), context show's Last Used, and cost estimate --json's
	// estimated_at (RFC 3339 with nanoseconds).
	{regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?`), "<time>"},
	// The log's time (time.Kitchen) at the start of each of its lines.
	{regexp.MustCompile(`(?m)^\d{1,2}:\d{2}(AM|PM) `), "<time> "},
	// The built-in pricing table's age, in whole days, from time.Now.
	{regexp.MustCompile(`\b\d+ days old\b`), "<n> days old"},
}

// TestSameEachRun_MasksOnlyTheTimeOfTheRun pins #2869: two runs of a command
// a second, a minute or a day apart print the time of the run differently,
// so TestDirectPrints_AreTheSameBytesForOrdinaryText failed whenever its runs
// straddled a boundary, as a slow runner's do. Here the two runs are 2 ms
// apart, across midnight UTC, which crosses all three, and each line is
// printed as the command prints it. sameEachRun makes each pair the same,
// and still tells apart what isn't the time of the run: the zone after it,
// and the pricing table's own date.
func TestSameEachRun_MasksOnlyTheTimeOfTheRun(t *testing.T) {
	before := time.Date(2026, 12, 23, 23, 59, 59, 999_000_000, time.UTC)
	after := before.Add(2 * time.Millisecond)
	lines := map[string]func(at time.Time) string{
		"estimate's Calculated": func(at time.Time) string {
			return "   Calculated: " + at.Format("2006-01-02 15:04:05 MST")
		},
		"cost pricing's Last Updated": func(at time.Time) string {
			return "   Last Updated:     " + at.Format(time.RFC3339)
		},
		"context show's Last Used": func(at time.Time) string {
			return "  Last Used:   " + at.Format("2006-01-02 15:04:05")
		},
		"cost estimate --json's estimated_at": func(at time.Time) string {
			return `  "estimated_at": "` + at.Format(time.RFC3339Nano) + `",`
		},
		"the log's time": func(at time.Time) string {
			return at.Format(time.Kitchen) + " INFO cargoship : First run detected, creating default context"
		},
		"the pricing table's age": func(at time.Time) string {
			return fmt.Sprintf("   Prices: CargoShip's built-in table (verified %s, %d days old)",
				pricingfallback.VerifiedOn, pricingfallback.AgeDays(at))
		},
	}
	for name, line := range lines {
		a, b := line(before), line(after)
		require.NotEqual(t, a, b, "%s: the two runs print it differently", name)
		assert.Equal(t, sameEachRun(a), sameEachRun(b), "%s: %q and %q", name, a, b)
	}
	assert.NotEqual(t, sameEachRun("   Calculated: 2026-12-23 23:59:59 PST"),
		sameEachRun("   Calculated: 2026-12-23 23:59:59 UTC"), "the zone is compared")
	assert.NotEqual(t, sameEachRun("(verified 2026-12-03, 20 days old)"),
		sameEachRun("(verified 2026-12-04, 20 days old)"), "a date that isn't the run's is compared")
}

// TestDirectPrints_AreTerminalSafe is the other side of
// TestDirectPrints_AreTheSameBytesForOrdinaryText: a name that could act on
// the terminal, here a profile file's, which `profile list` prints with
// termsafe.Printf, is escaped on a terminal, and written as it is piped. So
// is the source directory estimate names in its styled header, which is
// written raw so the style's own escapes reach the terminal: the name is
// escaped before it is styled.
func TestDirectPrints_AreTerminalSafe(t *testing.T) {
	profiles := t.TempDir()
	const name = "cpu-\u202egnp.prof"
	require.NoError(t, os.WriteFile(filepath.Join(profiles, name), []byte("x"), 0o600))
	configHome(t, "aws:\n  region: us-east-1\n")

	out, _, err := runAsMain(t, printsTerminal, "profile", "list", "--dir", profiles)
	require.NoError(t, err)
	assert.Contains(t, out, `cpu-\u202egnp.prof`, "the name is escaped on a terminal")
	assert.NotContains(t, out, "\u202e", "no bidi override reaches the terminal")

	out, _, err = runAsMain(t, printsPiped, "profile", "list", "--dir", profiles)
	require.NoError(t, err)
	assert.Contains(t, out, name, "piped, stdout is written as it is")

	source := filepath.Join(t.TempDir(), "src-\u202egnp")
	require.NoError(t, os.Mkdir(source, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "data.csv"), []byte("a,b,c\n"), 0o600))
	out, _, err = runAsMain(t, printsTerminal, "estimate", source)
	require.NoError(t, err)
	assert.Contains(t, out, `Cost Estimate for `+filepath.Dir(source)+string(filepath.Separator)+`src-\u202egnp`,
		"estimate's header names the source, escaped")
	assert.NotContains(t, out, "\u202e", "no bidi override reaches the terminal")
}

// TestTermsafeStd_FollowsOsStdout pins what the rewrite rests on:
// termsafe.Stdout and termsafe.Stderr are os.Stdout and os.Stderr as they
// are when called, so a test's capture and --json's run, which point
// os.Stdout elsewhere, still see what is printed; and a filtered file's
// writer is the root's, so their bytes stay in order.
func TestTermsafeStd_FollowsOsStdout(t *testing.T) {
	out := captureStdout(t, func() {
		termsafe.Printf("%s\n", "plain\x1b[2J")
	})
	assert.Equal(t, "plain\x1b[2J\n", out, "an unfiltered stdout is written as it is")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	drained := drainPipe(r)
	orig := os.Stdout
	os.Stdout = w
	func() {
		defer func() { os.Stdout = orig }()
		defer termsafe.Filter(w)()
		root := NewTerminalRootCmd(w, io.Discard, true, "test")
		assert.Same(t, root.OutOrStdout(), termsafe.Stdout(), "the root and the prints share one writer")
		_, _ = root.OutOrStdout().Write([]byte("a\xe6"))
		termsafe.Printf("\x97\xa5b\x1b\n")
	}()
	require.NoError(t, w.Close())
	assert.Equal(t, "a\u65e5b\\x1b\n", <-drained, "a character split across the two is written whole, and ESC escaped")
}
