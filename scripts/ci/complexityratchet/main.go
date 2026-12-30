// Command complexityratchet holds the functions that were over the
// complexity thresholds when the ratchet began (#3114) to the numbers they
// had then: they may shrink, but not grow, and no other function may join
// them.
//
// golangci-lint's gocognit and funlen report a function at its func line, and
// the new-code gate (--new-from-rev) keeps only the findings on lines a change
// touches. An edit inside an existing function never touches its func line,
// so that gate alone lets the largest functions grow. This program reads
// golangci-lint's JSON report of gocognit and funlen over the whole tree,
// finds each function it names in the source, and compares three numbers
// with the baseline:
//
//   - cognitive complexity, as gocognit reports it;
//   - lines, as funlen counts them: the body, less its comment lines;
//   - statements, as funlen counts them.
//
// funlen reports only one of its two counts, statements first, so this
// program counts both the way funlen does, and checks each count funlen
// reports against its own.
//
// The baseline holds one function a line, "<package dir> <func> <cognitive>
// <lines> <statements>", where "-" is a number within its threshold.
//
// Usage:
//
//	complexityratchet -lint FILE [-baseline FILE] [-config FILE] [-root DIR] [-update | -init]
//
// Exit status: 0 = no function grew and none is new, 1 = one did, 2 = usage
// or input error.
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
	report, baseline, config, root string
	update, init                   bool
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
	cur, t, err := load(opts)
	if err != nil {
		return inputError(stderr, err)
	}
	if opts.init {
		return initBaseline(opts.baseline, cur, t, stdout, stderr)
	}
	return check(opts, cur, t, stdout, stderr)
}

// load reads the thresholds and the report, and measures the functions the
// report names.
func load(opts options) (map[key]*function, thresholds, error) {
	t, err := readThresholds(opts.config)
	if err != nil {
		return nil, t, err
	}
	findings, err := readReport(opts.report)
	if err != nil {
		return nil, t, err
	}
	cur, err := measure(opts.root, findings, t)
	return cur, t, err
}

// inputError reports an error the ratchet can't judge past, and is exit 2.
func inputError(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "complexityratchet: %v\n", err)
	return 2
}

// parseFlags reads the command line.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("complexityratchet", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.report, "lint", "", "golangci-lint's JSON report of gocognit and funlen over the whole tree (required)")
	fs.StringVar(&o.baseline, "baseline", ".complexity-baseline", "the baseline file")
	fs.StringVar(&o.config, "config", ".golangci.yml", "the golangci-lint config to read the thresholds from")
	fs.StringVar(&o.root, "root", ".", "the directory the report's file names are relative to")
	fs.BoolVar(&o.update, "update", false, "lower the baseline to the current numbers and drop the functions now within the thresholds (never adds a function or raises a number)")
	fs.BoolVar(&o.init, "init", false, "write a first baseline from the current numbers (refuses if the baseline exists)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case o.report == "":
		return o, errors.New("-lint is required")
	case o.update && o.init:
		return o, errors.New("-update and -init don't combine")
	}
	return o, nil
}

// check compares the tree with the baseline, and with -update lowers it.
func check(opts options, cur map[key]*function, t thresholds, stdout, stderr io.Writer) int {
	header, base, err := readBaseline(opts.baseline)
	if err != nil {
		return inputError(stderr, err)
	}
	v := compare(cur, base, t)
	if opts.update {
		lowered := lower(cur, base, t)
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
	for _, f := range v.fails {
		_, _ = fmt.Fprintf(stderr, "FAIL: %s\n", f)
	}
	if len(v.fails) > 0 {
		_, _ = fmt.Fprintf(stderr, "Complexity ratchet: %d failures. %s\n", len(v.fails), splitAdvice)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Complexity ratchet OK: %d functions over the thresholds, none grew, none new.\n", len(cur))
	return 0
}

// splitAdvice is what a failure asks for.
const splitAdvice = "Split the function, or move code out of it, until it is back within its numbers. " +
	"The baseline only ever goes down: -update lowers it and never raises it."

// initBaseline writes the first baseline.
func initBaseline(path string, cur map[key]*function, t thresholds, stdout, stderr io.Writer) int {
	if _, err := os.Stat(path); err == nil {
		_, _ = fmt.Fprintf(stderr, "complexityratchet: %s exists; -init writes only a first baseline (use -update to lower one)\n", path)
		return 2
	} else if !errors.Is(err, os.ErrNotExist) {
		return inputError(stderr, err)
	}
	base := make(map[key]metrics, len(cur))
	for k, fn := range cur {
		base[k] = fn.m.over(t)
	}
	if err := writeBaseline(path, nil, base); err != nil {
		return inputError(stderr, err)
	}
	_, _ = fmt.Fprintf(stdout, "Wrote %s: %d functions.\n", path, len(base))
	return 0
}
