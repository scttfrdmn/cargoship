package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSafeguardKeyInAnotherSection_StopsEveryCommand_3072 pins #3072: a
// require_encryption a defaults block brings into aws, or a budget store
// written in aws, with no security or cost_control section setting it,
// was only warned of, so the upload ran with no encryption requirement and
// the budget gate enforced from the default store. Every command now refuses
// the file, exit 2, naming the key and its line: #3072 named the section it
// is for, and since #3171 it is refused as every unread key is.
func TestSafeguardKeyInAnotherSection_StopsEveryCommand_3072(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"require_encryption merged into aws", "defaults: &d\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *d\n",
			"aws.require_encryption (line 3, through the alias at line 5)"},
		{"a budget store written in aws", "aws:\n  region: us-east-1\n  budget_store_location: ~/b.json\n",
			"aws.budget_store_location (line 3) is not a key CargoShip reads"},
	} {
		for _, args := range [][]string{
			{"config", "--validate"},
			{"budget", "status"},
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

// TestSharedNameInAnotherSection_StopsEveryCommand_3072: enabled, which
// magika knows, merged into aws, and a require_encryption merged into aws
// that security sets, were warned of, and config --validate passed the file
// (#3072). Since #3171 each is refused, exit 2, named with the alias that
// brought it; the key security sets is not named. #3171 review: the block
// is, as a key nothing reads where it is written.
func TestSharedNameInAnotherSection_StopsEveryCommand_3072(t *testing.T) {
	for _, tc := range []struct{ name, text, want, block string }{
		{"enabled merged into aws", "d: &d\n  enabled: true\naws:\n  <<: *d\n",
			"aws.enabled (line 2, through the alias at line 4)", "d.enabled (line 2)"},
		{"require_encryption security sets", "security:\n  require_encryption: true\nd: &d\n  region: us-east-1\n" +
			"  require_encryption: true\naws:\n  <<: *d\n",
			"aws.require_encryption (line 5, through the alias at line 7)", "d.require_encryption (line 5)"},
	} {
		for _, args := range [][]string{
			{"config", "--validate"},
			{"list", "s3://b/p"},
		} {
			t.Run(tc.name+" "+args[0], func(t *testing.T) {
				fake := configHome(t, tc.text)
				out, err := runRootAll(t, args...)
				require.Error(t, err, "%v ran with %s:\n%s", args, tc.text, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
				assert.Contains(t, err.Error(), tc.want, "%v", args)
				assert.NotContains(t, err.Error(), "security.require_encryption (line", "the key security sets is read")
				assert.Contains(t, err.Error(), " "+tc.block, "the block is a key nothing reads where it is written")
				assert.Empty(t, fake.seen(), "a refused %v made a request", args)
			})
		}
	}
}
