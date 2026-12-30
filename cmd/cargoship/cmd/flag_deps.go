package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// flagsApplyOnly refuses, as a usage error, any of the named flags given on
// cmd's command line, for a caller that has found they don't apply: where
// says when they would ("with --auto-tier"). Such flags used to be accepted
// and then dropped without a word (#1464).
func flagsApplyOnly(cmd *cobra.Command, where string, names ...string) error {
	var set []string
	for _, n := range names {
		if cmd.Flags().Changed(n) {
			set = append(set, "--"+n)
		}
	}
	switch len(set) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%w: %s applies only %s", ErrUsage, set[0], where)
	}
	return fmt.Errorf("%w: %s apply only %s", ErrUsage, strings.Join(set, ", "), where)
}

// askingFlags returns those of names set on cmd's command line to a value
// that asks for something. A boolean flag set to false, or a string flag set
// to "", asks for nothing, so it's left out, as changedFlags leaves out a
// false boolean (#1834): `--skip-existing=false` from a script that always
// passes the flag is no request to resume.
func askingFlags(cmd *cobra.Command, names ...string) []string {
	var set []string
	for _, n := range names {
		f := cmd.Flags().Lookup(n)
		if f == nil || !f.Changed {
			continue
		}
		switch f.Value.Type() {
		case "bool":
			if f.Value.String() == "false" {
				continue
			}
		case "string":
			if f.Value.String() == "" {
				continue
			}
		}
		set = append(set, n)
	}
	return set
}

// exclusiveAnnotation is the flag annotation markExclusive puts on each flag
// of a group: one value for each group the flag is in, the group's flag names
// joined by spaces, as cobra's own group marks store them.
const exclusiveAnnotation = "cargoship_mutually_exclusive"

// markExclusive marks names, flags already defined on cmd, as mutually
// exclusive: refuseExclusiveFlags refuses two of them that each ask for
// something (askingFlags), so a flag set to false or "" (--quick=false, from
// a script that always passes it) is no use of it. It is used in place of
// cobra's MarkFlagsMutuallyExclusive, which counts any flag on the command
// line as set, so --quick=false --deep was refused, exit 2, as #2708 and
// #2893 found of other checks (#3026). Like cobra's, it panics on a name that
// isn't one of cmd's flags, a mistake in the command's definition.
func markExclusive(cmd *cobra.Command, names ...string) {
	group := strings.Join(names, " ")
	for _, n := range names {
		f := cmd.Flags().Lookup(n)
		if f == nil {
			panic(fmt.Sprintf("markExclusive: %s has no flag --%s", cmd.CommandPath(), n))
		}
		if err := cmd.Flags().SetAnnotation(n, exclusiveAnnotation, append(f.Annotations[exclusiveAnnotation], group)); err != nil {
			panic(fmt.Sprintf("markExclusive: --%s: %v", n, err))
		}
	}
}

// refuseExclusiveFlags refuses, as a usage error, two or more flags of a
// group markExclusive made that each ask for something on cmd's command line
// (#3026). markCobraUsageErrors runs it on every runnable command where
// cobra ran its own group check: after the command's PreRunE and the
// required-flag check.
func refuseExclusiveFlags(cmd *cobra.Command) error {
	var err error
	seen := map[string]bool{}
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		for _, group := range f.Annotations[exclusiveAnnotation] {
			if err != nil || seen[group] {
				continue
			}
			seen[group] = true
			if set := askingFlags(cmd, strings.Fields(group)...); len(set) > 1 {
				err = fmt.Errorf("%w: --%s can't be used together; give one", ErrUsage, strings.Join(set, " and --"))
			}
		}
	})
	return err
}
