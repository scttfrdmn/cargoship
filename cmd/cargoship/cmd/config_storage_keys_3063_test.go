package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnknownStorageKey_StopsEveryCommand_3063 pins #3063's second item: a
// misspelled storage.kms_key_id was named in each run's warning while the
// upload stored its objects under S3's default encryption, not the KMS key.
// Every command now refuses the file, exit 2, naming the key and its line,
// as #3048 does for cost_control and security.
func TestUnknownStorageKey_StopsEveryCommand_3063(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a misspelled KMS key", "aws:\n  region: us-east-1\nstorage:\n  kms_key: alias/lab\n",
			"storage.kms_key (line 4) is not a key CargoShip reads"},
		{"the plan's replication", "aws:\n  region: us-east-1\nstorage:\n  replication:\n    enabled: true\n",
			"storage.replication.enabled (line 5) is not a key CargoShip reads"},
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

// The old user guide's storage_class is refused since #3077's second review:
// TestStorageClassAndAStraySafeguard_StopEveryCommand_3077.
