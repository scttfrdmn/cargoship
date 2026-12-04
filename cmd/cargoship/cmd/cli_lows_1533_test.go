package cmd

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidateConfigStrict_CountsEveryWarning pins #1533: validate-config
// --strict's summary counted only the validator's warnings, not the WARNING:
// lines printed for unknown and unimplemented keys, so it said "0 warning(s)"
// right after printing them.
func TestValidateConfigStrict_CountsEveryWarning(t *testing.T) {
	for name, body := range map[string]string{
		"unknown keys":       typoBox,
		"unimplemented keys": inertBox,
		"both":               inertBox + "track_delete: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runGhostship(t, "validate-config", writeTypoBox(t, body), "--strict")
			require.Error(t, err, "--strict must refuse:\n%s", out)
			n := strings.Count(out, "WARNING: ")
			require.Positive(t, n, "the config must print warnings:\n%s", out)
			assert.Contains(t, err.Error(), fmt.Sprintf("--strict: %d warning(s)", n),
				"the summary must count the %d WARNING: lines printed:\n%s", n, out)
		})
	}
}

// TestDashboard_ProfileAndRegionNeedATarget pins #1533: the dashboard's
// --profile and --region apply to the S3 target's views only. The cost views
// read the budget store with the credentials and region the budget gates use,
// so without a target the flags did nothing, and the command ran as if they
// weren't given. They are now refused there, and the help says what they
// apply to.
func TestDashboard_ProfileAndRegionNeedATarget(t *testing.T) {
	for _, args := range [][]string{
		{"--profile", "lab"},
		{"--region", "eu-west-1"},
		{"--view", "costs", "--profile", "lab", "--region", "eu-west-1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := NewDashboardCmd()
			require.NoError(t, cmd.ParseFlags(args))
			err := cmd.PreRunE(cmd, nil)
			require.Error(t, err, "%v without an S3 target must be refused", args)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "S3 target")
			assert.Contains(t, err.Error(), "budget gates")
		})
	}
	t.Run("with a target", func(t *testing.T) {
		cmd := NewDashboardCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--profile", "lab", "--region", "eu-west-1"}))
		assert.NoError(t, cmd.PreRunE(cmd, []string{"s3://bkt/backups"}))
	})

	cmd := NewDashboardCmd()
	for _, f := range []string{"profile", "region"} {
		assert.Contains(t, cmd.Flags().Lookup(f).Usage, "S3 target's views", "--%s's help", f)
	}
	assert.Contains(t, cmd.Long, "budget gates", "the help must say where the cost views' credentials come from")
}
