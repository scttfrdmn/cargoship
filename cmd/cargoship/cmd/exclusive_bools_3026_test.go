package cmd

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExclusiveFlags_FalseAsksForNothing_3026 pins #3026: cobra's
// MarkFlagsMutuallyExclusive counts --x=false as setting x, so an explicit
// false on one side of a pair was refused, exit 2, though it asks for
// nothing (#2708, #2893). Each such pair is now checked by what its flags
// ask for (askingFlags): =false beside the other runs on, and both asked for
// are still refused.
func TestExclusiveFlags_FalseAsksForNothing_3026(t *testing.T) {
	src := ignoredFlagsEnv(t)
	out := t.TempDir()
	upload := "s3://b/p/uploads/u1"
	for _, tc := range []struct {
		name string
		args []string
		pair string // "" when the pair isn't refused
	}{
		{"create upload --cleanup-on-failure=false --no-cleanup",
			[]string{"create", "upload", src, "--bucket", "b", "--prefix", "p", "--cleanup-on-failure=false", "--no-cleanup"}, ""},
		{"create upload --no-cleanup=false --cleanup-on-failure",
			[]string{"create", "upload", src, "--bucket", "b", "--prefix", "p", "--no-cleanup=false", "--cleanup-on-failure"}, ""},
		{"create upload --cleanup-on-failure --no-cleanup",
			[]string{"create", "upload", src, "--bucket", "b", "--prefix", "p", "--cleanup-on-failure", "--no-cleanup"},
			"--cleanup-on-failure and --no-cleanup"},
		{"verify --quick=false --deep", []string{"verify", upload, "--quick=false", "--deep"}, ""},
		{"verify --quick --deep=false", []string{"verify", upload, "--quick", "--deep=false"}, ""},
		{"verify --quick --deep", []string{"verify", upload, "--quick", "--deep"}, "--quick and --deep"},
		{"balance --execute=false --dry-run", []string{"balance", upload, "--execute=false", "--dry-run"}, ""},
		{"balance --execute --dry-run", []string{"balance", upload, "--execute", "--dry-run"}, "--execute and --dry-run"},
		{"restore --overwrite=false --skip-existing",
			[]string{"restore", upload, out, "--all", "--overwrite=false", "--skip-existing"}, ""},
		{"download --overwrite --skip-existing=false", []string{"download", upload, out, "--overwrite", "--skip-existing=false"}, ""},
		{"download --overwrite --skip-existing", []string{"download", upload, out, "--overwrite", "--skip-existing"},
			"--overwrite and --skip-existing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runRoot(t, tc.args...)
			require.Error(t, err, "each case stops at the dead endpoint, if not before")
			if tc.pair == "" {
				assert.Equal(t, ExitError, ExitCode(err), "ran on, to the dead endpoint: %v", err)
				assert.NotContains(t, err.Error(), "if any flags in the group", "an explicit false refused as setting its flag")
				assert.NotContains(t, err.Error(), "can't be used together", "an explicit false refused as setting its flag")
				return
			}
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.pair+" can't be used together")
		})
	}
}

// cobraFlagGroups are the annotations cobra's flag-group marks put on each
// flag of a group: MarkFlagsMutuallyExclusive, MarkFlagsRequiredTogether
// and MarkFlagsOneRequired. Each counts a flag set to false as given.
var cobraFlagGroups = []string{
	"cobra_annotation_mutually_exclusive",
	"cobra_annotation_required_if_others_set",
	"cobra_annotation_one_required",
}

// TestNoCobraFlagGroupHoldsABool_3026 is #3026's guard: no command puts a
// boolean flag in one of cobra's flag groups, which take --x=false for a use
// of x. Use markExclusive, which goes by askingFlags, instead.
func TestNoCobraFlagGroupHoldsABool_3026(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			for _, g := range cobraFlagGroups {
				if _, ok := f.Annotations[g]; ok && f.Value.Type() == "bool" {
					t.Errorf("%s: --%s, a boolean, is in a cobra flag group (%s: %v), which refuses or takes --%s=false "+
						"as a use of it; use markExclusive (#3026)", c.CommandPath(), f.Name, g, f.Annotations[g], f.Name)
				}
			}
		})
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd(io.Discard))
}

// TestNoCobraFlagGroupHoldsABool_3026Catches: the guard sees a group made
// by MarkFlagsMutuallyExclusive.
func TestNoCobraFlagGroupHoldsABool_3026Catches(t *testing.T) {
	c := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
	c.Flags().Bool("a", false, "")
	c.Flags().Bool("b", false, "")
	c.MarkFlagsMutuallyExclusive("a", "b")
	_, ok := c.Flags().Lookup("a").Annotations[cobraFlagGroups[0]]
	assert.True(t, ok, "cobra's annotation for a mutually exclusive group has another name now; update cobraFlagGroups")
}
