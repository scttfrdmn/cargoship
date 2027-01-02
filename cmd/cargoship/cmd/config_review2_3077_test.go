package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAnEnabledFromABudgetBlock_StopsEveryCommand_3077 pins #3077's second
// review, 1: the old docs' budget switch in an anchor that only cost_control
// merges was warned of as another section's, and the commands ran. It was
// refused by the budget gate, and since #3171 by every command, exit 2,
// named with the alias that brought it. The block is a template nothing
// reads in place, so it is not named.
func TestAnEnabledFromABudgetBlock_StopsEveryCommand_3077(t *testing.T) {
	for _, args := range budgetRefusalArgs {
		t.Run(args[0], func(t *testing.T) {
			path := unparseableConfigHome(t, "budget: &b\n  enabled: false\ncost_control:\n  <<: *b\n")
			args := withSource(t, args)
			out, err := runRootAll(t, args...)
			require.Error(t, err, "%v ran:\n%s", args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			for _, want := range []string{path, "cost_control.enabled (line 2, through the alias at line 4)",
				"cargoship budget set"} {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "budget.enabled")
		})
	}
}

// TestStorageClassAndAStraySafeguard_StopEveryCommand_3077 pins #3077's
// second review, 2 and 3: the old user guide's storage.storage_class, and a
// require_encryption in aws that differs from the one security sets, stop
// every command, exit 2. Each was warned of, and the upload stored in
// STANDARD, or without the encryption requirement the user wrote. Since
// #3171 each is refused as every unread key is, with its line.
func TestStorageClassAndAStraySafeguard_StopEveryCommand_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"storage_class", "aws:\n  region: us-east-1\nstorage:\n  storage_class: deep-archive\n",
			"storage.storage_class (line 4) is not a key CargoShip reads"},
		{"a stray require_encryption", "security:\n  require_encryption: false\naws:\n  region: us-east-1\n" +
			"  require_encryption: true\n",
			"aws.require_encryption (line 5) is not a key CargoShip reads"},
	} {
		for _, args := range [][]string{
			{"config", "--validate"},
			{"upload", "SRC", "s3://b/p", "--ignore-budget"},
			{"list", "s3://b/p"},
		} {
			t.Run(tc.name+" "+args[0], func(t *testing.T) {
				src := ignoredFlagsEnv(t)
				configHome(t, tc.text)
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
