package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExitCode_1309UsageErrors pins #1309, #1331, #1348 and #1402: each of these is
// a mistake in the command line, found before any AWS call, and each exited 1
// (a runtime failure) instead of 2. Each case passes everything else its
// command checks first, so it is the named mistake that is classified.
func TestExitCode_1309UsageErrors(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	// A region, so no bucket-region lookup, and an endpoint nothing listens on:
	// a case that got past its check can't reach AWS.
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	out := t.TempDir()
	key := filepath.Join(src, "k.pem")
	// A fleet config that parses but fails validation: no bucket, no watch paths.
	badFleetConfig := filepath.Join(t.TempDir(), "fleet.yaml")
	require.NoError(t, os.WriteFile(badFleetConfig, []byte(floored("id: w1\n")), 0o600))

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

		// #1331
		{"cost report --format csv", []string{"cost", "report", "--format", "csv"}},
		{"cost report --agency DOE", []string{"cost", "report", "--budget", "p1", "--grant", "g1", "--format", "compliance", "--agency", "DOE"}},
		{"cost report --agency DOE, standard report", []string{"cost", "report", "--agency", "DOE"}},
		{"upload, invalid --writer-id", []string{"upload", src, "s3://b/p", "--writer-id", "bad/id"}},
		{"upload, invalid --frame-size", []string{"upload", src, "s3://b/p", "--frame-size", "lots"}},
		{"sync, invalid --writer-id", []string{"sync", src, "s3://b/p", "--writer-id", "bad/id"}},
		{"ghostship run, --config-url with positional args", []string{"ghostship", "run", src, "s3://b/p", "--config-url", "s3://b/base", "--public-key", key, "--writer-id", "w1"}},
		{"ghostship run, --config-url with --config", []string{"ghostship", "run", "--config-url", "s3://b/base", "--config", "x.yaml", "--public-key", key, "--writer-id", "w1"}},
		{"ghostship run, --config-url without --public-key", []string{"ghostship", "run", "--config-url", "s3://b/base", "--writer-id", "w1"}},
		{"ghostship run, --config-url with an invalid --writer-id", []string{"ghostship", "run", "--config-url", "s3://b/base", "--public-key", key, "--writer-id", "bad/id"}},
		{"ghostship run, --config-url without a writer id", []string{"ghostship", "run", "--config-url", "s3://b/base", "--public-key", key}},
		{"ghostship run, --config with positional args", []string{"ghostship", "run", src, "s3://b/p", "--config", "x.yaml"}},
		{"ghostship run, one positional arg", []string{"ghostship", "run", src}},
		{"ghostship run, invalid --writer-id", []string{"ghostship", "run", src, "s3://b/p", "--writer-id", "bad/id"}},
		{"ghostship scuttle, invalid writer id", []string{"ghostship", "scuttle", "bad/id"}},
		{"ghostship scuttle, --purge-data without --yes", []string{"ghostship", "scuttle", "w1", "--purge-data", "s3://b/base"}},
		{"ghostship scuttle, --purge-data without a base", []string{"ghostship", "scuttle", "w1", "--purge-data", "s3://b", "--yes"}},

		// #1348
		{"upload --auto-tier with --storage-class", []string{"upload", src, "s3://b/p", "--auto-tier", "--storage-class", "STANDARD"}},
		{"upload --tier-max bogus", []string{"upload", src, "s3://b/p", "--tier-max", "BOGUS"}},
		{"upload --tag without =", []string{"upload", src, "s3://b/p", "--project", "p1", "--tag", "nokey"}},
		{"upload --tier-strategy bogus", []string{"upload", src, "s3://b/p", "--tier-strategy", "bogus"}},
		{"upload --tier-strategy tier-aware without --auto-tier", []string{"upload", src, "s3://b/p", "--tier-strategy", "tier-aware"}},
		{"upload --shard-strategy bogus", []string{"upload", src, "s3://b/p", "--shard-strategy", "bogus"}},
		{"sync --shard-strategy bogus", []string{"sync", src, "s3://b/p", "--shard-strategy", "bogus"}},
		{"ghostship run --shard-strategy bogus", []string{"ghostship", "run", src, "s3://b/p", "--writer-id", "w1", "--shard-strategy", "bogus"}},
		{"ghostship run, invalid --config", []string{"ghostship", "run", "--config", badFleetConfig}},
		{"cost exhaustion, --budget not above 0", []string{"cost", "exhaustion", "--budget", "-5"}},
		{"cost benchmark-compare, invalid storage class", []string{"cost", "benchmark-compare", "--tool", "s5cmd", "--size-gb", "1", "--files", "10", "--storage-class", "BOGUS"}},
		{"cost summary with neither --by-dvc-stage nor --git-commit", []string{"cost", "summary"}},
		{"cost summary with --by-dvc-stage and --git-commit", []string{"cost", "summary", "--by-dvc-stage", "s", "--git-commit", "c"}},
		{"cost estimate, invalid --size", []string{"cost", "estimate", "--size", "lots"}},
		{"cost estimate, invalid --storage-class", []string{"cost", "estimate", "--size", "1GB", "--storage-class", "BOGUS"}},
		{"cost forecast, unknown --model", []string{"cost", "forecast", "--model", "bogus"}},
		{"cost forecast, --days out of range", []string{"cost", "forecast", "--days", "3"}},
		{"cost burnrate, --days out of range", []string{"cost", "burnrate", "--days", "3"}},

		// #1402
		{"sync --checksum", []string{"sync", src, "s3://b/p", "--checksum"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, ExitUsage, runForExitCode(t, tt.args...),
				"a mistake in the command line must exit %d, not %d", ExitUsage, ExitError)
		})
	}
}
