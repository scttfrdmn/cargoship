package cmd

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadBudgetGate_RefusesAnEnabledFromABudgetBlock_3077 pins #3077's
// second review, 1: the old docs' budget switch in an anchor that only
// cost_control merges is the old docs' key, not magika's or metrics', so the
// budget-checked commands refuse it as #1694 refuses a budget. It was
// warned of as another section's, and the commands ran.
func TestLoadBudgetGate_RefusesAnEnabledFromABudgetBlock_3077(t *testing.T) {
	path := unparseableConfigHome(t, "budget: &b\n  enabled: false\ncost_control:\n  <<: *b\n")
	mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
	require.Error(t, err, "an enabled only cost_control takes is the old docs' key, so the gate must refuse")
	assert.Nil(t, mgr)
	assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
	for _, want := range []string{"refusing to upload", path, "cost_control.enabled", "cargoship budget set"} {
		assert.Contains(t, err.Error(), want)
	}
}

// TestStorageClassAndAStraySafeguard_StopEveryCommand_3077 pins #3077's
// second review, 2 and 3: the old user guide's storage.storage_class, and a
// require_encryption in aws that differs from the one security sets, stop
// every command, exit 2. Each was warned of, and the upload stored in
// STANDARD, or without the encryption requirement the user wrote.
func TestStorageClassAndAStraySafeguard_StopEveryCommand_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"storage_class", "aws:\n  region: us-east-1\nstorage:\n  storage_class: deep-archive\n",
			"storage.storage_class (line 4) is not a key CargoShip reads, so the writers store in STANDARD, " +
				"not deep-archive: rename it default_storage_class: DEEP_ARCHIVE"},
		{"a stray require_encryption", "security:\n  require_encryption: false\naws:\n  region: us-east-1\n" +
			"  require_encryption: true\n",
			"aws.require_encryption (line 5) is true, but security.require_encryption (line 2), the one read, is false"},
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
