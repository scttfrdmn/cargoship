package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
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
