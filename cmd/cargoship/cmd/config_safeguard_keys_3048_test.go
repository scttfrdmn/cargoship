package cmd

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnknownSafeguardKey_StopsEveryCommand_3048 pins #3048: a misspelled
// key under cost_control or security was named in each run's warning, and
// config --validate called the file valid with a warning, while the budget
// gate enforced from the default store, or the writers ran without a KMS
// key. Every command now refuses the file, exit 2, naming the key and its
// line, and config --validate reports it as an error.
func TestUnknownSafeguardKey_StopsEveryCommand_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"budget store", "cost_control:\n  budget_stor_location: s3://b/budgets\n",
			"cost_control.budget_stor_location (line 2) is not a key CargoShip reads"},
		{"require_encryption", "security:\n  require_encrypton: true\n",
			"security.require_encrypton (line 2) is not a key CargoShip reads"},
	} {
		for _, args := range [][]string{
			{"config", "--validate"},
			{"budget", "status"},
			{"upload", "SRC", "s3://b/p", "--ignore-budget"},
			{"estimate", "SRC"},
			{"list", "s3://b/p"},
		} {
			t.Run(tc.name+" "+args[0], func(t *testing.T) {
				src := ignoredFlagsEnv(t)
				configHome(t, tc.text+"aws:\n  region: us-east-1\n")
				args := slices.Clone(args)
				for i := range args {
					if args[i] == "SRC" {
						args[i] = src
					}
				}
				out, err := runRootAll(t, args...)
				require.Error(t, err, "%v ran with %s:\n%s", args, tc.text, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
				assert.Contains(t, err.Error(), tc.want, "%v", args)
			})
		}
	}
}

// TestSharedAnchor_IsWarnedOfAndRuns_3048 pins #3048's review: a mapping
// merged into aws and security brings security the key region, which aws
// reads. #3048 as first written refused it, so every command stopped on a
// file with no typo. It is named as merged in and ignored there, by each
// run and by config --validate, which passes the file.
func TestSharedAnchor_IsWarnedOfAndRuns_3048(t *testing.T) {
	configHome(t, "common: &c\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *c\nsecurity:\n  <<: *c\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	note := "security.region (line 2, through the alias at line 7) is ignored here: it is a key of aws and metrics. " +
		"Merge into security only its own keys to quiet this"
	assert.Equal(t, 2, strings.Count(out, note), "the run's warning and the report each say so:\n%s", out)
	assert.Contains(t, out, "aws.require_encryption (line 3, through the alias at line 5) is ignored here: "+
		"it is a key of security. Merge into aws only its own keys to quiet this")
}

// TestDefaultsBlock_IsWarnedOfAndRuns_3048 pins #3048's fifth review round
// on the reviewer's file: a defaults block merged into security that also
// sets region, with aws writing its own, is warned of, and every command
// runs, as in v0.56.0. Round 4 stopped every command on it.
func TestDefaultsBlock_IsWarnedOfAndRuns_3048(t *testing.T) {
	configHome(t, "defaults: &d\n  region: us-east-1\n  require_encryption: true\nsecurity:\n  <<: *d\naws:\n  region: us-east-1\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "security.region (line 2, through the alias at line 5) is ignored here: it is a key of aws")
}

// TestUnreadKeyOfTheOtherSafeguard_Runs_3048 pins #3048's sixth review
// round: a budget merged into security, or a policy into cost_control, is
// warned of and every command runs, as in v0.56.0. Round 5 refused each,
// saying to set it under the other section, where the writers refuse it.
func TestUnreadKeyOfTheOtherSafeguard_Runs_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a budget into security", "d: &d\n  max_budget: 100\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.max_budget (line 2, through the alias at line 5) is ignored here: it is a key of cost_control"},
		{"a policy into cost_control", "d: &d\n  allowed_regions: [us-east-1]\n  budget_store_location: ~/b.json\n" +
			"cost_control:\n  <<: *d\n", "cost_control.allowed_regions (line 2, through the alias at line 5) is ignored here: " +
			"it is a key of security"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, out)
			assert.Contains(t, out, tc.want)
		})
	}
}
