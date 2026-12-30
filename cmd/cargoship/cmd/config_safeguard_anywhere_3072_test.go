package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSafeguardKeyInAnotherSection_StopsEveryCommand_3072 pins #3072: a
// require_encryption a defaults block brings into aws, or a budget store
// written in storage, with no security or cost_control section setting it,
// was only warned of, so the upload ran with no encryption requirement and
// the budget gate enforced from the default store. Every command now refuses
// the file, exit 2, naming the key and the section it is for.
func TestSafeguardKeyInAnotherSection_StopsEveryCommand_3072(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"require_encryption merged into aws", "defaults: &d\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *d\n",
			"aws.require_encryption (line 3, through the alias at line 5) is a key of security, not aws, " +
				"and security doesn't set it, so it isn't in effect"},
		{"a budget store written in storage", "aws:\n  region: us-east-1\nstorage:\n  budget_store_location: ~/b.json\n",
			"storage.budget_store_location (line 4) is a key of cost_control, not storage, " +
				"and cost_control doesn't set it, so it isn't in effect"},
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

// TestSharedNameInAnotherSection_IsWarnedOfAndRuns_3072: enabled, which
// cost_control's old docs, magika and metrics all know, isn't a safeguard
// key, so a defaults block bringing it into aws is warned of, and config
// --validate passes the file, as in v0.56.0. So does a require_encryption
// merged into aws that security sets.
func TestSharedNameInAnotherSection_IsWarnedOfAndRuns_3072(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"enabled merged into aws", "d: &d\n  enabled: true\naws:\n  <<: *d\n",
			"aws.enabled (line 2, through the alias at line 4) is ignored here: it is a key of cost_control, magika and metrics"},
		{"require_encryption security sets", "security:\n  require_encryption: true\nd: &d\n  region: us-east-1\n" +
			"  require_encryption: true\naws:\n  <<: *d\n",
			"aws.require_encryption (line 5, through the alias at line 7) is ignored here: it is a key of security"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome(t, tc.text)
			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, out)
			assert.Contains(t, out, tc.want)
		})
	}
}
