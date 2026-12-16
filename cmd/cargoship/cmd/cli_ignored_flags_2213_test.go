package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ignoredFlagsEnv sets up a run of the root command in which nothing may
// reach AWS (#2213): the endpoint is one nothing listens on, so a case that
// got past its check fails as a runtime error. It returns a source directory
// with one file.
func ignoredFlagsEnv(t *testing.T) string {
	t.Helper()
	configHome(t, "aws:\n  region: us-east-1\n")
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "f.txt"), []byte("x"), 0o600))
	return src
}

// TestIgnoredFlags_2213AreUsageErrors pins #2213: each flag here was
// accepted, then ignored, and the command exited 0 or went on as if it
// weren't given. Each is now a usage error (exit 2), refused before anything
// is read. want is part of the error, so each case is refused for the
// mistake it names.
func TestIgnoredFlags_2213AreUsageErrors(t *testing.T) {
	ignoredFlagsEnv(t)
	upload := "s3://b/p/uploads/u1"
	cfg := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("aws:\n  region: us-east-1\n"), 0o600))

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		// config: one mode at a time, as --generate (#1651).
		{"config --validate --show", []string{"config", "--validate", "--show"}, "--validate and --show each choose what config does"},
		{"config --validate --show --format json", []string{"config", "--validate", "--show", "--format", "json"}, "--validate and --show each choose"},
		{"config --validate --edit", []string{"config", "--validate", "--edit"}, "--validate and --edit each choose"},
		{"config --validate-detailed --show", []string{"config", "--validate-detailed", "--show"}, "--validate-detailed and --show each choose"},
		{"config --show --edit", []string{"config", "--show", "--edit"}, "--show and --edit each choose"},
		{"config --format json", []string{"config", "--format", "json"}, "--format applies only with --show"},
		{"config --validate --format json", []string{"config", "--validate", "--format", "json"}, "--format applies only with --show"},
		{"config --file F", []string{"config", "--file", cfg}, "--file applies only with --validate, --validate-detailed, --show or --edit"},

		// cost: --region where nothing reads it.
		{"cost history --region", []string{"cost", "history", "--region", "bogus-1"}, "--region doesn't apply to cargoship cost history"},
		{"cost budget list --region", []string{"cost", "budget", "list", "--region", "nowhere-9"}, "--region doesn't apply to cargoship cost budget list"},
		{"cost --region budget status", []string{"cost", "--region", "nowhere-9", "budget", "status", "p1"}, "--region doesn't apply to cargoship cost budget status"},

		// restore jobs check: the positional ID won over --job-id.
		{"restore jobs check --job-id A B", []string{"restore", "jobs", "check", "--job-id", "A", "B"}, `--job-id "A" and the job ID "B" disagree`},

		// verify: --deep downloads everything, and --quick weakened the structural check.
		{"verify --quick --deep", []string{"verify", upload, "--quick", "--deep"}, "if any flags in the group [quick deep] are set none of the others can be"},

		// balance: --yes and --tag-chunks are --execute's.
		{"balance --yes", []string{"balance", upload, "--yes"}, "--yes applies only with --execute"},
		{"balance --tag-chunks", []string{"balance", upload, "--tag-chunks"}, "--tag-chunks applies only with --execute"},
		{"balance --dry-run --yes --tag-chunks", []string{"balance", upload, "--dry-run", "--yes", "--tag-chunks"}, "--yes, --tag-chunks apply only with --execute"},
		// #2450: --execute and --dry-run check the upload; the analysis doesn't.
		{"balance --accept-unresolved", []string{"balance", upload, "--accept-unresolved"}, "--accept-unresolved goes with --repair, --execute or --dry-run"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runRootAll(t, tt.args...)
			require.Error(t, err, "accepted:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "exit code for %v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestIgnoredFlags_2213StillAccepted pins what #2213 leaves alone: each of
// these uses the flag, so it isn't refused. Each gets past the flag checks
// and fails at the dead endpoint, or on a store with no such job, exit 1.
func TestIgnoredFlags_2213StillAccepted(t *testing.T) {
	ignoredFlagsEnv(t)
	upload := "s3://b/p/uploads/u1"
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"restore jobs check --job-id A A", []string{"restore", "jobs", "check", "--job-id", "A", "A"}},
		{"cost pricing --region", []string{"cost", "pricing", "--region", "us-west-2"}},
		{"cost budget reconcile --region", []string{"cost", "budget", "reconcile", "s3://b/p", "--region", "us-west-2"}},
		{"balance --execute --yes --tag-chunks", []string{"balance", upload, "--execute", "--yes", "--tag-chunks"}},
		{"balance --execute --accept-unresolved", []string{"balance", upload, "--execute", "--accept-unresolved"}}, // #2450
		{"balance --dry-run --accept-unresolved", []string{"balance", upload, "--dry-run", "--accept-unresolved"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runRootAll(t, tt.args...)
			if err != nil {
				assert.NotEqual(t, ExitUsage, ExitCode(err), "refused: %v\n%s", err, out)
			}
		})
	}
}

// TestUpload_DVCOutputDirNeedsGenerateDVCFiles pins #2213: --dvc-output-dir
// without --generate-dvc-files was accepted, and the upload ran with it
// ignored. It is now a usage error, refused before anything is read; with
// --generate-dvc-files it is still taken.
func TestUpload_DVCOutputDirNeedsGenerateDVCFiles(t *testing.T) {
	src := ignoredFlagsEnv(t)
	out, err := runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget", "--dvc-output-dir", "/nonexistent/dir")
	require.Error(t, err, "accepted:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "exit code for %v", err)
	assert.Contains(t, err.Error(), "--dvc-output-dir applies only with --generate-dvc-files")

	out, err = runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget", "--generate-dvc-files", "--dvc-output-dir", t.TempDir())
	require.Error(t, err, "the endpoint is dead:\n%s", out)
	assert.NotEqual(t, ExitUsage, ExitCode(err), "refused: %v", err)
}
