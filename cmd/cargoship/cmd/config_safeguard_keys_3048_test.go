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

// refusedByValidateAndList runs config --validate and list on text, and
// asserts each refuses, exit 2, naming every key in want, with no request
// made.
func refusedByValidateAndList(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, args := range [][]string{{"config", "--validate"}, {"list", "s3://b/p"}} {
		fake := configHome(t, text)
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v ran with %s:\n%s", args, text, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		for _, w := range want {
			assert.Contains(t, err.Error(), w, "%v", args)
		}
		assert.Empty(t, fake.seen(), "a refused %v made a request", args)
	}
}

// TestSharedAnchor_StopsEveryCommand_3048 pins #3048's review as #3171
// left it: a mapping merged into aws and security brings security the key
// region, which only aws reads, and aws require_encryption, which only
// security reads. It was warned of as merged in and ignored there, and every
// command ran. Since #3171 each is refused, with the alias that brought it,
// and, since its review, the block's own keys, which nothing reads where
// they are written.
func TestSharedAnchor_StopsEveryCommand_3048(t *testing.T) {
	text := "common: &c\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *c\nsecurity:\n  <<: *c\n"
	refusedByValidateAndList(t, text,
		"aws.require_encryption (line 3, through the alias at line 5), common.region (line 2), "+
			"common.require_encryption (line 3) and security.region (line 2, through the alias at line 7) are not keys CargoShip reads")
}

// TestDefaultsBlock_StopsEveryCommand_3048 pins #3048's fifth review round
// on the reviewer's file, as #3171 left it: a defaults block merged into
// security that also sets region, with aws writing its own, was warned of,
// and every command ran. Since #3171 security.region is refused, and, since
// its review, the block's own keys.
func TestDefaultsBlock_StopsEveryCommand_3048(t *testing.T) {
	refusedByValidateAndList(t,
		"defaults: &d\n  region: us-east-1\n  require_encryption: true\nsecurity:\n  <<: *d\naws:\n  region: us-east-1\n",
		"defaults.region (line 2)", "defaults.require_encryption (line 3)",
		"security.region (line 2, through the alias at line 5)")
}

// TestUnreadKeyOfTheOtherSafeguard_StopsEveryCommand_3048 pins #3048's
// sixth review round, as #3171 left it: a budget merged into security, or a
// policy into cost_control, was warned of, and every command ran. Since
// #3171 each is refused, as every unread key is.
func TestUnreadKeyOfTheOtherSafeguard_StopsEveryCommand_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a budget into security", "d: &d\n  max_budget: 100\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.max_budget (line 2, through the alias at line 5)"},
		{"a policy into cost_control", "d: &d\n  allowed_regions: [us-east-1]\n  budget_store_location: ~/b.json\n" +
			"cost_control:\n  <<: *d\n", "cost_control.allowed_regions (line 2, through the alias at line 5)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusedByValidateAndList(t, tc.text, tc.want)
		})
	}
}
