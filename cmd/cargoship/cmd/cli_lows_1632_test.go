package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDashboard_TargetFlagRefusalAgrees pins #1632 item 2: `dashboard
// --profile foo` without an S3 target said "--profile apply only to an S3
// target's views". One flag applies; two apply.
func TestDashboard_TargetFlagRefusalAgrees(t *testing.T) {
	for args, want := range map[string]string{
		"--profile lab":                    "--profile applies only to an S3 target's views",
		"--region eu-west-1":               "--region applies only to an S3 target's views",
		"--profile lab --region eu-west-1": "--profile and --region apply only to an S3 target's views",
	} {
		t.Run(args, func(t *testing.T) {
			cmd := NewDashboardCmd()
			require.NoError(t, cmd.ParseFlags(strings.Fields(args)))
			err := cmd.PreRunE(cmd, nil)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), want)
		})
	}
}

// TestGhostshipRun_DeletionGuardFlags pins #1632 item 3's usage side: a
// single-source `ghostship run SOURCE_DIR S3_URL` had no way to opt out of
// the #1450 refusals, which a config sets per watch path. --allow-empty-source
// and --max-delete-percent are now its flags. --max-delete-percent is checked
// as sync checks it, and with a config (--config, --config-url), which sets
// them on each watch path, the flags are a usage error rather than dropped.
func TestGhostshipRun_DeletionGuardFlags(t *testing.T) {
	src := t.TempDir()
	key := filepath.Join(t.TempDir(), "k.pem") // refused before it is read
	cfg := writeConfigFile(t, minimalValidBox)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"--max-delete-percent 0", []string{src, "s3://b/base", "--writer-id", "w1", "--max-delete-percent", "0"}, "--max-delete-percent must be 1-100, got 0"},
		{"--max-delete-percent 101", []string{src, "s3://b/base", "--writer-id", "w1", "--max-delete-percent", "101"}, "--max-delete-percent must be 1-100, got 101"},
		{"--allow-empty-source with --config", []string{"--config", cfg, "--allow-empty-source"}, "--allow-empty-source applies only with SOURCE_DIR S3_URL"},
		{"--max-delete-percent with --config", []string{"--config", cfg, "--max-delete-percent", "80"}, "--max-delete-percent applies only with SOURCE_DIR S3_URL"},
		{"both with --config-url", []string{"--config-url", "s3://b/base", "--public-key", key, "--writer-id", "w1",
			"--allow-empty-source", "--max-delete-percent", "80"}, "--allow-empty-source, --max-delete-percent apply only with SOURCE_DIR S3_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome(t, "")
			out, err := runGhostship(t, append([]string{"run", "--once", "--ignore-budget"}, tc.args...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	help := NewGhostshipCmd()
	run, _, err := help.Find([]string{"run"})
	require.NoError(t, err)
	for _, f := range []string{"allow-empty-source", "max-delete-percent"} {
		fl := run.Flags().Lookup(f)
		require.NotNil(t, fl, "ghostship run has no --%s", f)
		assert.Contains(t, fl.Usage, "SOURCE_DIR S3_URL", "--%s's help says where it applies", f)
	}
}

// writeConfigFile writes body, a fleet config, with its format floor (#3166)
// to a config file and returns its path.
func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored(body)), 0o600))
	return path
}
