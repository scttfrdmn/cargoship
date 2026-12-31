package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriterIDFlag_EmptyWithTheVariableSetIsRefused pins #2890 (review round
// 1): an explicit --writer-id "" was taken for no flag, and
// CARGOSHIP_WRITER_ID filled it in, so `upload --writer-id ""`, whose help
// says "empty = single-writer layout", stored under writers/<id>/ with no
// word. Taking the flag over the variable instead would make `ghostship
// iam-policy --writer-id "$WID"` with WID empty and the variable set emit a
// policy over the whole base, every writer's data included, as silently.
// The two disagree, so every command that takes --writer-id refuses them,
// exit 2, naming both: ghostship run with --config too, whose config's id
// came before the variable.
func TestWriterIDFlag_EmptyWithTheVariableSetIsRefused(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a run that got past the checks must not reach AWS
	t.Setenv("CARGOSHIP_WRITER_ID", "lab-1")
	dir := t.TempDir()
	box := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(box, []byte(floored("id: box-1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: "+dir+"\n")), 0o600))

	for _, tc := range []struct {
		name string
		run  func(args ...string) (string, error)
		args []string
	}{
		{"upload", func(a ...string) (string, error) { return runRoot(t, a...) },
			[]string{"upload", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget", "--quiet"}},
		{"sync", func(a ...string) (string, error) { return runRoot(t, a...) },
			[]string{"sync", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget"}},
		{"ghostship iam-policy", func(a ...string) (string, error) { return runGhostship(t, a...) },
			[]string{"iam-policy", "s3://b/base", "--writer-id", "", "--region", "us-east-1"}},
		{"ghostship init", func(a ...string) (string, error) { return runGhostship(t, a...) },
			[]string{"init", "s3://b/base", "--writer-id", "", "--public-key", "missing.pem", "--region", "us-east-1"}},
		{"ghostship run SOURCE_DIR S3_URL", func(a ...string) (string, error) { return runGhostship(t, a...) },
			[]string{"run", dir, "s3://b/base", "--writer-id", "", "--once", "--ignore-budget"}},
		{"ghostship run --config-url", func(a ...string) (string, error) { return runGhostship(t, a...) },
			[]string{"run", "--config-url", "s3://b/base", "--public-key", "missing.pem", "--writer-id", "", "--once"}},
		{"ghostship run --config", func(a ...string) (string, error) { return runGhostship(t, a...) },
			[]string{"run", "--config", box, "--writer-id", "", "--once", "--ignore-budget"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.run(tc.args...)
			require.Error(t, err, "--writer-id \"\" with CARGOSHIP_WRITER_ID=lab-1 ran:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			for _, want := range []string{`--writer-id ""`, `CARGOSHIP_WRITER_ID is set to "lab-1"`,
				"unset CARGOSHIP_WRITER_ID", "drop --writer-id"} {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// TestWriterIDFlag_EmptyWithTheVariableUnsetIsTheSingleWriterLayout: with
// CARGOSHIP_WRITER_ID unset, an explicit --writer-id "" is no writer id, as
// in v0.55.0 (#2890). Without the flag the variable is still the writer id.
func TestWriterIDFlag_EmptyWithTheVariableUnsetIsTheSingleWriterLayout(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a run that got past the checks must not reach AWS
	dir := t.TempDir()

	t.Run("upload and sync", func(t *testing.T) {
		for _, args := range [][]string{
			{"upload", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget", "--quiet"},
			{"sync", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget"},
		} {
			t.Setenv("CARGOSHIP_WRITER_ID", "")
			out, err := runRoot(t, args...)
			if err != nil {
				assert.NotContains(t, err.Error(), "writer-id", "%s: --writer-id \"\" refused:\n%s", args[0], out)
			}
			// Without the flag, the variable is the writer id: one every
			// command refuses is a usage error that names --writer-id.
			t.Setenv("CARGOSHIP_WRITER_ID", "bad/id")
			out, err = runRoot(t, args[0], dir, "s3://b/wid", "--ignore-budget")
			require.Error(t, err, "%s: CARGOSHIP_WRITER_ID isn't read without --writer-id:\n%s", args[0], out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "invalid --writer-id", "%s", args[0])
		}
	})

	t.Run("ghostship iam-policy scopes to the base prefix", func(t *testing.T) {
		t.Setenv("CARGOSHIP_WRITER_ID", "")
		out, err := runGhostship(t, "iam-policy", "s3://b/base", "--writer-id", "", "--region", "us-east-1")
		require.NoError(t, err, out)
		assert.Contains(t, out, `writer "(single-writer / base prefix)"`)
	})

	t.Run("the ghostship commands that need an id refuse an empty one", func(t *testing.T) {
		t.Setenv("CARGOSHIP_WRITER_ID", "")
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"init", "s3://b/base", "--writer-id", "", "--public-key", "missing.pem", "--region", "us-east-1"},
				"--writer-id is required"},
			{[]string{"run", dir, "s3://b/base", "--writer-id", "", "--once", "--ignore-budget"},
				"SOURCE_DIR S3_URL needs a writer id"},
			{[]string{"run", "--config-url", "s3://b/base", "--public-key", "missing.pem", "--writer-id", "", "--once"},
				"--config-url requires a writer id"},
		} {
			out, err := runGhostship(t, tc.args...)
			require.Error(t, err, "%v:\n%s", tc.args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", tc.args, err)
			assert.True(t, strings.Contains(err.Error(), tc.want), "%v: %v", tc.args, err)
		}
	})
}
