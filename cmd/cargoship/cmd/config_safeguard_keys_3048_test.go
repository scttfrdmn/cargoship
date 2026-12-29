package cmd

import (
	"slices"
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
