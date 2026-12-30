package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExitCode_1463UsageErrors pins #1463: each case is a mistake in the
// command line, and each exited 1, a runtime failure, instead of 2. Some were
// caught only after an AWS call, a scan or a report. As in #1309, each case
// passes everything its command checks first, and the endpoint is one nothing
// listens on, so a case that got past its check fails as a runtime error. want
// is part of the error, so each case is refused for the mistake it names.
func TestExitCode_1463UsageErrors(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "f.txt"), []byte("x"), 0o600))
	out := t.TempDir()
	upload := "s3://b/p/uploads/u1"
	const exclusive = "--overwrite and --skip-existing can't be used together" // #3026: markExclusive's

	tests := []struct {
		name string
		args []string
		want string
	}{
		// Mutually exclusive flags (markExclusive, #3026).
		{"restore --overwrite with --skip-existing", []string{"restore", upload, out, "--all", "--overwrite", "--skip-existing"}, exclusive},
		{"download --overwrite with --skip-existing", []string{"download", upload, out, "--overwrite", "--skip-existing"}, exclusive},
		{"browse --overwrite with --skip-existing", []string{"browse", upload, out, "--overwrite", "--skip-existing"}, exclusive},
		{"restore jobs download --overwrite with --skip-existing", []string{"restore", "jobs", "download", "j1", "--overwrite", "--skip-existing"}, exclusive},
		{"balance --execute with --dry-run", []string{"balance", upload, "--execute", "--dry-run"}, "--execute and --dry-run can't be used together"},

		{"create upload without --bucket", []string{"create", "upload", src}, "--bucket is required"},
		{"create upload --progress-format bogus", []string{"create", "upload", src, "--bucket", "b", "--progress-format", "bogus"}, `invalid --progress-format "bogus"`},

		{"restore --version with --as-of", []string{"restore", "s3://b/p", out, "--all", "--dataset-id", "d1", "--version", "2", "--as-of", "2026-01-01"}, "--version and --as-of are mutually exclusive"},
		{"restore --version without --dataset-id", []string{"restore", upload, out, "--all", "--version", "2"}, "--version/--as-of require --dataset-id"},
		{"restore --as-of without --dataset-id", []string{"restore", upload, out, "--all", "--as-of", "2026-01-01"}, "--version/--as-of require --dataset-id"},
		{"restore --as-of malformed", []string{"restore", "s3://b/p", out, "--all", "--dataset-id", "d1", "--as-of", "yesterday"}, `invalid --as-of "yesterday"`},
		{"restore --version negative", []string{"restore", "s3://b/p", out, "--all", "--dataset-id", "d1", "--version", "-1"}, "--version must be 1 or more"},
		{"browse --version with --as-of", []string{"browse", "s3://b/p", out, "--dataset-id", "d1", "--version", "2", "--as-of", "2026-01-01"}, "--version and --as-of are mutually exclusive"},
		{"browse --version without --dataset-id", []string{"browse", upload, out, "--version", "2"}, "--version/--as-of require --dataset-id"},
		{"browse --as-of malformed", []string{"browse", "s3://b/p", out, "--dataset-id", "d1", "--as-of", "yesterday"}, `invalid --as-of "yesterday"`},

		{"migrate, malformed destination", []string{"migrate", "s3://b/a.tar.zst", "b/p"}, `invalid DESTINATION "b/p"`},
		{"migrate, malformed source", []string{"migrate", "b/a.tar.zst", "s3://b/p"}, `invalid SOURCE_ARCHIVE "b/a.tar.zst"`},
		{"migrate --shard-count 0", []string{"migrate", "s3://b/a.tar.zst", "s3://b/p", "--shard-count", "0"}, "--shard-count must be 1-100, got 0"},

		{"upload --storage-class bogus", []string{"upload", src, "s3://b/p", "--storage-class", "FOO"}, `invalid --storage-class "FOO"`},
		{"sync --storage-class bogus", []string{"sync", src, "s3://b/p", "--storage-class", "FOO"}, `invalid --storage-class "FOO"`},
		{"create upload --storage-class bogus", []string{"create", "upload", src, "--bucket", "b", "--storage-class", "FOO"}, `invalid --storage-class "FOO"`},
		{"migrate --storage-class bogus", []string{"migrate", "s3://b/a.tar.zst", "s3://b/p", "--storage-class", "FOO"}, `invalid --storage-class "FOO"`},

		{"upload --transporter bogus", []string{"upload", src, "s3://b/p", "--transporter", "bogus"}, `invalid --transporter "bogus"`},
		{"upload --tracing-exporter bogus", []string{"upload", src, "s3://b/p", "--tracing", "--tracing-exporter", "bogus"}, `invalid --tracing-exporter "bogus"`},
		{"upload --tracing-exporter otlp without an endpoint", []string{"upload", src, "s3://b/p", "--tracing", "--tracing-exporter", "otlp"}, "--tracing-exporter otlp needs --tracing-endpoint"},
		{"upload, public --prometheus-addr", []string{"upload", src, "s3://b/p", "--prometheus-addr", "0.0.0.0:9090"}, "binds a non-loopback interface"},
		{"upload --check-access --fail-on bogus", []string{"upload", src, "s3://b/p", "--check-access", "--fail-on", "bogus"}, `invalid --fail-on "bogus"`},

		{"access-check with no bucket", []string{"access-check"}, "bucket is required"},
		{"access-check, malformed URL", []string{"access-check", "b/p"}, "invalid S3 URL"},
		{"access-check --format xml", []string{"access-check", "s3://b/p", "--format", "xml"}, `unsupported --format "xml"`},

		{"analyze, malformed URL", []string{"analyze", "b/p"}, "invalid S3 URL"},
		{"analyze --provider bogus", []string{"analyze", "s3://b", "--provider", "bogus"}, "--provider"},
		{"analyze --format xml", []string{"analyze", "s3://b", "--format", "xml"}, `unsupported --format "xml"`},
		{"balance, malformed URL", []string{"balance", "b/p"}, "invalid S3 URL"},
		{"balance --format xml", []string{"balance", upload, "--format", "xml"}, `unsupported --format "xml"`},

		{"budget set --cost -10", []string{"budget", "set", "p1", "--cost", "-10"}, "--cost must be 0 (unlimited) or more"},
		{"budget set --volume -1", []string{"budget", "set", "p1", "--volume", "-1"}, "--volume must be 0 (unlimited) or more"},
		{"budget set --cost-alert 5", []string{"budget", "set", "p1", "--cost-alert", "5"}, "--cost-alert must be between 0.0 and 1.0"},
		{"budget set --volume-alert -1", []string{"budget", "set", "p1", "--volume-alert", "-1"}, "--volume-alert must be between 0.0 and 1.0"},
		{"budget set --global --cost NaN", []string{"budget", "set", "--global", "--cost", "NaN"}, "--cost must be 0 (unlimited) or more"},
		{"cost report --period bogus", []string{"cost", "report", "--period", "bogus"}, "--period: unsupported period: bogus"},
		{"cost project --period bogus", []string{"cost", "project", "u1", "--period", "bogus"}, "--period: unsupported period: bogus"},

		{"alerts configure, unknown channel", []string{"alerts", "configure", "bogus"}, `unknown channel "bogus"`},
		{"alerts configure email without --smtp-host", []string{"alerts", "configure", "email"}, "--smtp-host is required"},
		{"alerts enable, unknown channel", []string{"alerts", "enable", "bogus"}, `unknown channel "bogus"`},
		{"alerts disable, unknown channel", []string{"alerts", "disable", "bogus"}, `unknown channel "bogus"`},
		{"alerts test, unknown channel", []string{"alerts", "test", "--channel", "bogus"}, `unknown channel "bogus"`},
		{"alerts test, unknown severity", []string{"alerts", "test", "--severity", "bogus"}, `invalid --severity "bogus"`},
		{"metrics without --test", []string{"metrics"}, "use --test flag"},
		{"benchmark --format xml", []string{"benchmark", "--format", "xml"}, `unsupported --format "xml"`},
		{"benchmark --size bogus", []string{"benchmark", "--size", "lots"}, `invalid --size "lots"`},
		{"benchmark --size negative", []string{"benchmark", "--size", "-1MB"}, `invalid --size "-1MB"`},
		{"benchmark --data-type bogus", []string{"benchmark", "--data-type", "bogus"}, `unsupported --data-type "bogus"`},
		{"config --show --format toml", []string{"config", "--show", "--format", "toml"}, `unsupported --format "toml"`},
		{"context switch to an unknown context", []string{"context", "switch", "bogus"}, "invalid context 'bogus'"},
		{"estimate --format xml", []string{"estimate", src, "--format", "xml"}, `unsupported --format "xml"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runForError(t, tt.args...)
			require.Error(t, err)
			require.Equal(t, ExitUsage, ExitCode(err),
				"a mistake in the command line must exit %d, not %d: %v", ExitUsage, ExitError, err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}

// runForError runs the root command with args and returns its error.
func runForError(t *testing.T, args ...string) error {
	t.Helper()
	b := &bytes.Buffer{}
	c := NewRootCmd(b)
	c.SetArgs(args)
	c.SetOut(b)
	c.SetErr(b)
	return c.Execute()
}
