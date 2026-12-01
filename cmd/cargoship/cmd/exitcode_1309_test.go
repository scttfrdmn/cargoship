package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExitCode_1309UsageErrors pins #1309: each of these is a mistake in the
// command line, found before any AWS call, and each exited 1 (a runtime
// failure) instead of 2. Each case passes everything else its command checks
// first, so it is the named mistake that is classified.
func TestExitCode_1309UsageErrors(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	src := t.TempDir()
	out := t.TempDir()

	tests := []struct {
		name string
		args []string
	}{
		{"restore --all with --file", []string{"restore", "s3://b/p/uploads/u1", out, "--all", "--file", "x"}},

		{"budget set with no project", []string{"budget", "set", "--cost", "5"}},
		{"budget status with no project", []string{"budget", "status"}},
		{"budget set --global with a project", []string{"budget", "set", "p1", "--global", "--cost", "5"}},
		{"budget status --global with a project", []string{"budget", "status", "p1", "--global"}},

		{"upload --encrypt-manifest without --kms-key-id", []string{"upload", src, "s3://b/p", "--encrypt-manifest"}},

		{"upload, URL without s3://", []string{"upload", src, "b/p"}},
		{"upload, URL with no bucket", []string{"upload", src, "s3:///p"}},
		{"sync, URL without s3://", []string{"sync", src, "b/p"}},
		{"sync, URL with no bucket", []string{"sync", src, "s3://"}},
		{"ghostship iam-policy, malformed URL", []string{"ghostship", "iam-policy", "b/p", "--writer-id", "w1"}},
		{"ghostship init, malformed URL", []string{"ghostship", "init", "b/p", "--writer-id", "w1", "--public-key", filepath.Join(src, "k.pem")}},
		{"ghostship run, malformed URL", []string{"ghostship", "run", src, "b/p", "--writer-id", "w1"}},
		{"ghostship run, malformed --config-url", []string{"ghostship", "run", "--config-url", "b/p", "--public-key", filepath.Join(src, "k.pem"), "--writer-id", "w1"}},
		{"ghostship scuttle, malformed --purge-data", []string{"ghostship", "scuttle", "w1", "--purge-data", "b/p", "--yes"}},
		{"fleet status, malformed URL", []string{"fleet", "status", "b/p"}},
		{"fleet monitor, malformed URL", []string{"fleet", "monitor", "b/p", "--once"}},
		{"fleet lock-status, malformed URL", []string{"fleet", "lock-status", "b/p"}},
		{"dataset prune, malformed URL", []string{"dataset", "prune", "b/p", "--dataset-id", "d1", "--keep-last", "2"}},
		{"dataset diff, malformed URL", []string{"dataset", "diff", "b/p", "--dataset-id", "d1", "--from", "1", "--to", "2"}},
		{"dataset list, malformed URL", []string{"dataset", "list", "b/p"}},
		{"dataset versions, malformed URL", []string{"dataset", "versions", "b/p", "--dataset-id", "d1"}},
		{"dataset list, URL with no bucket", []string{"dataset", "list", "s3://"}},
		{"dataset prune without --dataset-id", []string{"dataset", "prune", "s3://b/p", "--keep-last", "2"}},
		{"dataset prune with --keep-last 0", []string{"dataset", "prune", "s3://b/p", "--dataset-id", "d1"}},
		{"dataset diff without --from", []string{"dataset", "diff", "s3://b/p", "--dataset-id", "d1"}},
		{"dataset versions without --dataset-id", []string{"dataset", "versions", "s3://b/p"}},

		{"cost report --format compliance without --budget", []string{"cost", "report", "--format", "compliance"}},
		{"cost report --budget without --grant", []string{"cost", "report", "--budget", "p1"}},

		{"lifecycle without --bucket", []string{"lifecycle", "--template", "archive-after-90-days"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, ExitUsage, runForExitCode(t, tt.args...),
				"a mistake in the command line must exit %d, not %d", ExitUsage, ExitError)
		})
	}
}
