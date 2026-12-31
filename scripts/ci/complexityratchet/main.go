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
//   - the nestif total: the sum of what nestif reports for all the
//     function's if chains (the ratchet's runs set nestif's min-complexity
//     to 1). It is over the threshold when the deepest chain is;
//   - lines, as funlen counts them: the body, less its comment lines;
//   - statements, as funlen counts them.
//
// funlen reports only one of its two counts, statements first, so this
// program counts both the way funlen does, and checks each count funlen
// reports against its own. The baseline keys each function by its
// declaration, "<file>:<func>", so a rename or a move needs a baseline edit.
//
// It also refuses:
//
//   - the new-code reports' findings, but for those in a function the
//     baseline holds that the baseline check owns: a nestif finding, which
//     the function's nestif total counts, and a gocognit or funlen finding
//     when the function is within its baseline numbers (a renamed one, or
//     one whose signature changed). A function the baseline doesn't hold
//     fails on any finding over a threshold: a nestif chain of 5 or more,
//     with .golangci.yml's threshold of 5;
//   - every //nolint that would silence gocognit, nestif or funlen;
//   - a non-test file that no configuration builds, by the go command's
//     word, or that golangci-lint skips as generated, unless the allowlist
//     names it with a reason; and a package error go list reports. Both are
//     exit 2, since the reports can't say what is in the files.
//
// The baseline holds one function a line, "<file>:<func> <cognitive>
// <nestif total> <lines> <statements>", where "-" is a number within its
// threshold.
//
// Usage:
//
//	complexityratchet -lint FILE... -built FILE... -sources LIST [-new FILE...] [-nolint LIST]
//	    [-allowlist FILE] [-baseline FILE] [-config FILE] [-root DIR] [-update | -init]
//	complexityratchet -write-config FILE [-config FILE]
//
// -lint, -new and -built are given once for each build configuration: -built
// is what go list says the configuration builds. -write-config writes the
// golangci-lint config the script's runs use.
//
// Exit status: 0 = no function grew and none is new, 1 = one did, or a
// finding or //nolint was refused, 2 = usage or input error, or a file the
// ratchet can't measure.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// options are the command line's settings.
type options struct {
	reports, newReports    []string
	builtLists             []string
	sources, nolint        string
	allowlist, writeConfig string
	baseline, config, root string
	update, init           bool
}

// inputs are what the ratchet judges: the thresholds, the functions over
// them, the findings in new and changed code, the //nolint comments that
// would silence its linters, and the allowlist's entries for files it now
// measures.
type inputs struct {
	t      thresholds
	tree   *tree
	cur    map[key]*function
	added  []finding
	hidden []string
	stale  []string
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
	if opts.writeConfig != "" {
		t, err := readThresholds(opts.config)
		if err == nil {
			err = writeLintConfig(opts.writeConfig, t)
		}
		if err != nil {
			return inputError(stderr, err)
		}
		return 0
	}
	in, err := load(opts)
	if err != nil {
		return inputError(stderr, err)
	}
	if (opts.update || opts.init) && len(in.hidden) > 0 {
		printFails(stderr, in.nolintFails())
		_, _ = fmt.Fprintln(stderr, "complexityratchet: not writing the baseline while a //nolint hides functions from it")
		return 1
	}
	if opts.init {
		return initBaseline(opts.baseline, in, stdout, stderr)
	}
	return check(opts, in, stdout, stderr)
}

// load reads the thresholds, the reports, the //nolint list and the
// allowlist, checks that the reports could see every file, and measures the
// functions they name.
func load(opts options) (inputs, error) {
	in := inputs{tree: newTree(opts.root)}
	var err error
	if in.t, err = readThresholds(opts.config); err != nil {
		return in, err
	}
	if in.stale, err = checkCoverage(opts); err != nil {
		return in, err
	}
	findings, err := readReports(opts.reports)
	if err != nil {
		return in, err
	}
	if in.cur, err = in.tree.measure(findings, in.t); err != nil {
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

// checkCoverage fails unless the reports could see every non-test file, or
// the allowlist names it, and lists the allowlist's entries for files that
// are measured now.
func checkCoverage(opts options) ([]string, error) {
	built, err := readBuilt(opts.root, opts.builtLists)
	if err != nil {
		return nil, err
	}
	hidden, err := findHidden(opts.root, opts.sources, built)
	if err != nil {
		return nil, err
	}
	allow, err := readAllowlist(opts.allowlist)
	if err != nil {
		return nil, err
	}
	if missing := unlisted(hidden, allow); len(missing) > 0 {
		return nil, fmt.Errorf("the ratchet can't measure these files, and %s doesn't list them:\n  %s\n"+
			"Build each in a configuration scripts/ci/complexity-ratchet.sh measures, or list it in %s with the reason",
			opts.allowlist, strings.Join(missing, "\n  "), opts.allowlist)
	}
	var out []string
	for _, name := range stale(hidden, allow) {
		out = append(out, fmt.Sprintf("%s lists %s, which the ratchet measures now (or which is gone): remove it", opts.allowlist, name))
	}
	return out, nil
}

// nolintFails are the //nolint comments' failures.
func (in inputs) nolintFails() []string {
	var out []string
	for _, h := range in.hidden {
		out = append(out, "a //nolint that silences gocognit, nestif or funlen hides the function from the ratchet: "+h)
	}
	return out
}

// refusals are the failures besides the baseline's: the //nolint comments,
// the allowlist's stale entries, and the findings in new and changed code.
// nestif reports every chain, so a chain under the threshold is no finding
// here. A finding in new code in a function the baseline holds is the
// baseline check's when that check sees everything the finding could: always
// for nestif, since the nestif total counts every chain, and for gocognit or
// funlen, which report at the func line, when the function is within its
// baseline numbers, as a renamed one is.
func (in inputs) refusals(base map[key]metrics) ([]string, error) {
	out := append(in.nolintFails(), in.stale...)
	for _, f := range in.added {
		k, err := in.tree.keyOf(f)
		if err != nil {
			return nil, err
		}
		was, known := base[k]
		if f.linter == "nestif" {
			r, err := parseFinding(f)
			if err != nil {
				return nil, err
			}
			if known || !in.t.isOver(nesting, r.n) {
				continue
			}
		} else if known && in.cur[k] != nil && within(in.cur[k].over(in.t), was) {
			continue
		}
		out = append(out, "new or changed code is over a threshold: "+f.String())
	}
	return out, nil
}

// within reports whether each of m's numbers is at or below was's.
func within(m, was metrics) bool {
	for i := range m {
		if m[i] > was[i] {
			return false
		}
	}
	return true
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
	fs.Func("built", "what go list says one build configuration builds: a file a line, or a package error (required; once for each)",
		func(s string) error { o.builtLists = append(o.builtLists, s); return nil })
	fs.StringVar(&o.sources, "sources", "", "a file listing the tree's non-test Go files, one a line (required)")
	fs.StringVar(&o.nolint, "nolint", "", "a file listing the Go files, one a line, to check for a //nolint that silences the ratchet's linters")
	fs.StringVar(&o.allowlist, "allowlist", ".complexity-unmeasured", "the files the ratchet may leave unmeasured, each with the reason")
	fs.StringVar(&o.writeConfig, "write-config", "", "write the golangci-lint config the ratchet's runs use, and do nothing else")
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
	case o.writeConfig != "":
		return o, nil
	case len(o.reports) == 0:
		return o, errors.New("-lint is required")
	case o.sources == "" || len(o.builtLists) == 0:
		return o, errors.New("-sources and -built are required")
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
	fails, err := in.refusals(base)
	if err != nil {
		return inputError(stderr, err)
	}
	v := compare(in.cur, base, in.t)
	fails = append(fails, v.fails...)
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
		base[k] = fn.over(in.t)
	}
	if err := writeBaseline(path, nil, base); err != nil {
		return inputError(stderr, err)
	}
	_, _ = fmt.Fprintf(stdout, "Wrote %s: %d functions.\n", path, len(base))
	return 0
}
