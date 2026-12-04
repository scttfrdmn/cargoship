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
