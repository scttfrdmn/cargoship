// Command complexityratchet holds the functions that were over the
// complexity thresholds when the ratchet began (#3114) to the numbers they
// had then: they may shrink, but not grow, and no other function may join
// them.
//
// golangci-lint's gocognit and funlen report a function at its func line,
// nestif at an if, and the new-code check (--new-from-rev) keeps only the
// findings on lines a change touches. An edit inside an existing function, or
// inside an existing if, never touches those lines, so that check alone lets
// the largest functions grow. This program reads golangci-lint's JSON reports
// of gocognit, nestif and funlen over the whole tree, one for each build
// configuration, finds each function they name in the source, and compares
// four numbers with the baseline:
//
//   - cognitive complexity, as gocognit reports it;
//   - nestif complexity: the highest nestif reports for any if in the function;
//   - lines, as funlen counts them: the body, less its comment lines;
//   - statements, as funlen counts them.
//
// funlen reports only one of its two counts, statements first, so this
// program counts both the way funlen does, and checks each count funlen
// reports against its own. A function declared once for each of several
// builds (stat in stat_unix.go and stat_windows.go) takes the highest of its
// declarations' numbers.
//
// It also refuses the findings of the new-code reports, and every //nolint
// that would silence gocognit, nestif or funlen, since that would hide a
// function from both checks.
//
// The baseline holds one function a line, "<package dir> <func> <cognitive>
// <nestif> <lines> <statements>", where "-" is a number within its threshold.
//
// Usage:
//
//	complexityratchet -lint FILE... [-new FILE...] [-nolint LIST] [-baseline FILE] [-config FILE] [-root DIR] [-update | -init]
//
// -lint and -new may be given once for each build configuration.
//
// Exit status: 0 = no function grew and none is new, 1 = one did, or a
// finding or //nolint was refused, 2 = usage or input error.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// options are the command line's settings.
type options struct {
	reports, newReports    []string
	nolint                 string
	baseline, config, root string
	update, init           bool
}

// inputs are what the ratchet judges: the thresholds, the functions over
// them, the findings in new and changed code, and the //nolint comments that
// would silence its linters.
type inputs struct {
	t      thresholds
	cur    map[key]*function
	added  []finding
	hidden []string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is main without the exit, so tests can call it.
func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 2
	}
	if err != nil {
		return inputError(stderr, err)
	}
	in, err := load(opts)
	if err != nil {
		return inputError(stderr, err)
	}
	if (opts.update || opts.init) && len(in.hidden) > 0 {
		printFails(stderr, in.refusals())
		_, _ = fmt.Fprintln(stderr, "complexityratchet: not writing the baseline while a //nolint hides functions from it")
		return 1
	}
	if opts.init {
		return initBaseline(opts.baseline, in, stdout, stderr)
	}
	return check(opts, in, stdout, stderr)
}

// load reads the thresholds, the reports and the //nolint list, and measures
// the functions the reports name.
func load(opts options) (inputs, error) {
	var in inputs
	var err error
	if in.t, err = readThresholds(opts.config); err != nil {
		return in, err
	}
	findings, err := readReports(opts.reports)
	if err != nil {
		return in, err
	}
	if in.cur, err = measure(opts.root, findings, in.t); err != nil {
		return in, err
	}
	if in.added, err = readReports(opts.newReports); err != nil {
		return in, err
	}
	if opts.nolint != "" {
		in.hidden, err = findNolint(opts.root, opts.nolint)
	}
	return in, err
}

// refusals are the failures that need no baseline: the //nolint comments and
// the findings in new and changed code.
func (in inputs) refusals() []string {
	var out []string
	for _, h := range in.hidden {
		out = append(out, "a //nolint that silences gocognit, nestif or funlen hides the function from the ratchet: "+h)
	}
	for _, f := range in.added {
		out = append(out, "new or changed code is over a threshold: "+f.String())
	}
	return out
}

// inputError reports an error the ratchet can't judge past, and is exit 2.
func inputError(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "complexityratchet: %v\n", err)
	return 2
}

// printFails writes each failure to stderr.
func printFails(stderr io.Writer, fails []string) {
	for _, f := range fails {
		_, _ = fmt.Fprintf(stderr, "FAIL: %s\n", f)
	}
}

// parseFlags reads the command line.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("complexityratchet", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Func("lint", "golangci-lint's JSON report of gocognit, nestif and funlen over the whole tree (required; once for each build configuration)",
		func(s string) error { o.reports = append(o.reports, s); return nil })
	fs.Func("new", "golangci-lint's JSON report of the same linters on new and changed code (once for each build configuration)",
		func(s string) error { o.newReports = append(o.newReports, s); return nil })
	fs.StringVar(&o.nolint, "nolint", "", "a file listing the Go files, one a line, to check for a //nolint that silences the ratchet's linters")
	fs.StringVar(&o.baseline, "baseline", ".complexity-baseline", "the baseline file")
	fs.StringVar(&o.config, "config", ".golangci.yml", "the golangci-lint config to read the thresholds from")
	fs.StringVar(&o.root, "root", ".", "the directory the reports' file names are relative to")
	fs.BoolVar(&o.update, "update", false, "lower the baseline to the current numbers and drop the functions now within the thresholds (never adds a function or raises a number)")
	fs.BoolVar(&o.init, "init", false, "write a first baseline from the current numbers (refuses if the baseline exists)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case len(o.reports) == 0:
		return o, errors.New("-lint is required")
	case o.update && o.init:
		return o, errors.New("-update and -init don't combine")
	}
	return o, nil
}

// check compares the tree with the baseline, and with -update lowers it.
func check(opts options, in inputs, stdout, stderr io.Writer) int {
	header, base, err := readBaseline(opts.baseline)
	if err != nil {
		return inputError(stderr, err)
	}
	v := compare(in.cur, base, in.t)
	fails := append(in.refusals(), v.fails...)
	if opts.update {
		lowered := lower(in.cur, base, in.t)
		if err := writeBaseline(opts.baseline, header, lowered); err != nil {
			return inputError(stderr, err)
		}
		_, _ = fmt.Fprintf(stdout, "Updated %s: %d functions, from %d (%d lowered or dropped).\n",
			opts.baseline, len(lowered), len(base), changed(base, lowered))
	} else {
		for _, n := range v.notes {
			_, _ = fmt.Fprintf(stdout, "NOTE: %s\n", n)
		}
	}
	printFails(stderr, fails)
	if len(fails) > 0 {
		_, _ = fmt.Fprintf(stderr, "Complexity ratchet: %d failures. %s\n", len(fails), splitAdvice)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Complexity ratchet OK: %d functions over the thresholds, none grew, none new.\n", len(in.cur))
	return 0
}

// splitAdvice is what a failure asks for.
const splitAdvice = "Split the function, or move code out of it, until it is back within its numbers. " +
	"The baseline only ever goes down: -update lowers it and never raises it."

// initBaseline writes the first baseline.
func initBaseline(path string, in inputs, stdout, stderr io.Writer) int {
	if _, err := os.Stat(path); err == nil {
		_, _ = fmt.Fprintf(stderr, "complexityratchet: %s exists; -init writes only a first baseline (use -update to lower one)\n", path)
		return 2
	} else if !errors.Is(err, os.ErrNotExist) {
		return inputError(stderr, err)
	}
	base := make(map[key]metrics, len(in.cur))
	for k, fn := range in.cur {
		base[k] = fn.m.over(in.t)
	}
	if err := writeBaseline(path, nil, base); err != nil {
		return inputError(stderr, err)
	}
	_, _ = fmt.Fprintf(stdout, "Wrote %s: %d functions.\n", path, len(base))
	return 0
}
