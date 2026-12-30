package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// Process exit codes. These are the CLI's contract with scripts and CI (see the
// exit-code table in the command reference), so they must not drift.
const (
	// ExitOK is returned when the command succeeded.
	ExitOK = 0
	// ExitError is returned when the command ran and failed.
	ExitError = 1
	// ExitUsage is returned when the invocation itself was wrong: an unknown
	// command or flag, a bad flag value, a missing required flag, or the wrong
	// number of arguments.
	ExitUsage = 2
	// ExitPending is returned when a restore has requested a Glacier or Deep
	// Archive retrieval that hasn't finished, so nothing is restored yet; the
	// saved restore job (or the same restore, later) completes it (#979). 75
	// is EX_TEMPFAIL from sysexits.h, the conventional "try again later" code.
	ExitPending = 75
	// ExitInterrupted and ExitTerminated are returned when SIGINT or SIGTERM
	// stopped an upload, which saved its resume state first (#1244): 128 plus
	// the signal number, as a shell reports a process that a signal ended.
	ExitInterrupted = 130
	ExitTerminated  = 143
)

// ErrUsage marks an error as the caller's mistake rather than a runtime failure,
// so main can exit ExitUsage instead of ExitError.
//
// Wrap with it in any RunE that rejects its own arguments:
//
//	return fmt.Errorf("%w: --bucket is required", ErrUsage)
var ErrUsage = errors.New("usage error")

// ErrPending marks a restore that is waiting on a Glacier retrieval, so main
// exits ExitPending. Wrap it, usually together with ErrSilent once the command
// has printed its own status (#979).
var ErrPending = errors.New("restore pending: the Glacier retrieval has not finished")

// ErrSilent reports failure through the exit code alone, for commands that have
// already printed their own diagnostics.
//
// It exists so such a command can return normally — letting deferred cleanup and
// PersistentPostRun run — instead of calling os.Exit mid-RunE, without main
// logging a second, redundant error line on top of the output the command
// already produced.
var ErrSilent = errors.New("")

// IsSilent reports whether an error should be surfaced by exit code only.
func IsSilent(err error) bool {
	return errors.Is(err, ErrSilent)
}

// usagePatterns are cobra's own wordings for the malformed-invocation errors,
// for the few that no hook marks as ErrUsage where cobra raises them.
//
// markCobraUsageErrors marks the rest at the source (#2319): every command's
// Args validator, and the required-flag and flag-group checks, which it runs
// itself, in cobra's order, as it would just after the PreRunE. What it can't
// reach: the root's unknown command, which cobra raises in Find, before any
// hook; the help and completion commands, which cobra adds as it executes;
// and a command run outside the root's tree, as a test does. Cobra builds
// these with fmt.Errorf and exports no sentinel or type to test against.
//
// Each pattern is matched only at the start of the message, where cobra puts
// it. #2319: matched anywhere, a runtime error that quoted a path holding
// "accepts " or "unknown command " exited 2, telling a script to check its
// command line.
//
// Flag-parse errors are deliberately absent: attachUsageClassifier tags those at
// the source via SetFlagErrorFunc, which is exact rather than textual. Listing
// them here as well would be unreachable duplication.
//
// Every pattern is pinned by a subtest in exitcode_test.go that drives a real
// command and asserts the resulting code, so a cobra rewording fails the suite
// instead of quietly reverting that case to ExitError.
var usagePatterns = []string{
	"unknown command ",  // args.go legacyArgs / NoArgs
	"required flag(s) ", // command.go ValidateRequiredFlags
	"accepts ",          // args.go ExactArgs / MaximumNArgs / RangeArgs
	"requires at least", // args.go MinimumNArgs
	// flag_groups.go: MarkFlagsMutuallyExclusive and MarkFlagsRequiredTogether
	// ("if any flags in the group [...] are set ..."), and MarkFlagsOneRequired.
	// No command puts a boolean flag in one of these groups, which count
	// --x=false as a use of x: markExclusive does instead (#3026).
	"if any flags in the group [",
	"at least one of the flags in the group [",
}

// ExitCode maps an error returned by command execution to a process exit code.
//
// Anything not recognised as a usage problem is ExitError: a command that ran
// and failed is the common case, and misreporting it as a usage error would tell
// a caller to check its command line when the real problem was elsewhere.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var interrupted *InterruptedError // #1244: 130 for SIGINT, 143 for SIGTERM
	if errors.As(err, &interrupted) {
		return interrupted.ExitCode()
	}
	if errors.Is(err, ErrPending) {
		return ExitPending
	}
	if errors.Is(err, ErrUsage) {
		return ExitUsage
	}
	// #1766: a run that left files out ran, and names them: a path in its
	// message mustn't read as one of cobra's usage errors.
	var left *pipeline.SkippedFilesError
	if errors.As(err, &left) {
		return ExitError
	}
	msg := err.Error()
	for _, p := range usagePatterns {
		if strings.HasPrefix(msg, p) { // #2319: cobra's message, not a path in one
			return ExitUsage
		}
	}
	return ExitError
}

// usageError marks err as a usage error (ErrUsage) and keeps its message, so
// cobra's wording is what the user still reads.
type usageError struct{ err error }

func (e usageError) Error() string   { return e.err.Error() }
func (e usageError) Unwrap() []error { return []error{ErrUsage, e.err} }

// asUsage returns err marked as a usage error; nil, pflag.ErrHelp and an
// error already marked are returned as they are.
func asUsage(err error) error {
	if err == nil || errors.Is(err, ErrUsage) || errors.Is(err, pflag.ErrHelp) {
		return err
	}
	return usageError{err}
}

// markCobraUsageErrors marks the usage errors cobra raises in c and each
// command below it as ErrUsage where they are raised (#2319), rather than by
// their text: an Args validator's (ExactArgs, MinimumNArgs, NoArgs and the
// commands' own), and those of the required-flag and flag-group checks. Cobra
// runs those two after the PreRunE, with no hook of its own, so each runnable
// command's PreRunE runs them, after what it ran before, in cobra's order;
// cobra's own run of them then passes.
func markCobraUsageErrors(c *cobra.Command) {
	for _, sub := range c.Commands() {
		markCobraUsageErrors(sub)
	}
	if args := c.Args; args != nil {
		c.Args = func(cmd *cobra.Command, a []string) error { return asUsage(args(cmd, a)) }
	}
	if !c.Runnable() {
		return
	}
	preE, pre := c.PreRunE, c.PreRun
	c.PreRun = nil
	c.PreRunE = func(cmd *cobra.Command, a []string) error {
		switch {
		case preE != nil:
			if err := preE(cmd, a); err != nil {
				return err
			}
		case pre != nil:
			pre(cmd, a)
		}
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return asUsage(err)
		}
		if err := refuseExclusiveFlags(cmd); err != nil { // #3026: markExclusive's groups
			return err
		}
		return asUsage(cmd.ValidateFlagGroups())
	}
}

// attachUsageClassifier marks flag-parse failures as usage errors. Cobra's
// FlagErrorFunc walks up to the parent when a command has none of its own, so
// setting it on the root covers the whole tree.
//
// This makes the classification explicit for the errors that can be hooked,
// as markCobraUsageErrors does for the argument and required-flag checks;
// usagePatterns covers the ones cobra raises where no hook can see them.
func attachUsageClassifier(root *cobra.Command) {
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	})
	markCobraUsageErrors(root) // #2319
}

// rejectUnknownSubcommands makes each group command below c, one with
// subcommands and no Args of its own, refuse an argument that names none of
// them (#1461). Cobra checks an unknown subcommand only at the root, and
// checks no arguments at all for a command it can't run, so `ghostship
// scutle box1` printed the group's help and exited 0, having revoked nothing.
// A group given no argument still prints its help, or runs its own RunE.
func rejectUnknownSubcommands(c *cobra.Command) {
	for _, sub := range c.Commands() {
		rejectUnknownSubcommands(sub)
	}
	if !c.HasParent() || !c.HasSubCommands() || c.Args != nil {
		return
	}
	runnable := c.Runnable()
	c.Args = func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return unknownSubcommand(cmd, args[0])
		}
		if !runnable {
			return pflag.ErrHelp // the help and exit 0, as before, and no hooks run
		}
		return nil
	}
	if !runnable {
		// A RunE makes cobra check the Args; Args always returns before it.
		c.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	}
}

// unknownSubcommand is the usage error for a group command's argument that
// names none of its subcommands, with cobra's suggestions.
func unknownSubcommand(cmd *cobra.Command, arg string) error {
	msg := fmt.Sprintf("unknown command %q for %q", arg, cmd.CommandPath())
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2 // cobra's default, which only its own root check applies
	}
	if s := cmd.SuggestionsFor(arg); len(s) > 0 {
		msg += "\n\nDid you mean this?\n\t" + strings.Join(s, "\n\t") + "\n" // as cobra words it at the root
	}
	return fmt.Errorf("%w: %s", ErrUsage, msg)
}
