package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriterIDFlag_EmptyIsNotFilledInByTheEnvironment pins #2890: an explicit
// --writer-id "" was taken for no flag, and CARGOSHIP_WRITER_ID filled it in,
// so `upload --writer-id ""`, whose help says "empty = single-writer layout",
// stored under writers/<id>/ with no word. An explicit flag beats the
// variable now, empty included, on every command that takes --writer-id:
// those that need an id refuse an empty one, exit 2, and iam-policy scopes
// to the base prefix, as its help says.
func TestWriterIDFlag_EmptyIsNotFilledInByTheEnvironment(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a run that got past the checks must not reach AWS
	dir := t.TempDir()

	t.Run("upload and sync", func(t *testing.T) {
		// An id every command refuses: read, it is a usage error that
		// names --writer-id.
		t.Setenv("CARGOSHIP_WRITER_ID", "bad/id")
		for _, args := range [][]string{
			{"upload", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget", "--quiet"},
			{"sync", dir, "s3://b/wid", "--writer-id", "", "--ignore-budget"},
		} {
			out, err := runRoot(t, args...)
			if err != nil {
				assert.NotContains(t, err.Error(), "writer-id", "%s: CARGOSHIP_WRITER_ID filled in --writer-id \"\":\n%s", args[0], out)
			}
			// Without the flag, the variable is still the writer id.
			out, err = runRoot(t, args[0], dir, "s3://b/wid", "--ignore-budget")
			require.Error(t, err, "%s: CARGOSHIP_WRITER_ID isn't read without --writer-id:\n%s", args[0], out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "invalid --writer-id", "%s", args[0])
		}
	})

	t.Run("ghostship iam-policy scopes to the base prefix", func(t *testing.T) {
		t.Setenv("CARGOSHIP_WRITER_ID", "w1")
		out, err := runGhostship(t, "iam-policy", "s3://b/base", "--writer-id", "", "--region", "us-east-1")
		require.NoError(t, err, out)
		assert.NotContains(t, out, "writers/w1", "CARGOSHIP_WRITER_ID filled in --writer-id \"\"")
		assert.Contains(t, out, `writer "(single-writer / base prefix)"`)
	})

	t.Run("the ghostship commands that need an id refuse an empty one", func(t *testing.T) {
		t.Setenv("CARGOSHIP_WRITER_ID", "w1")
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
			require.Error(t, err, "%v: CARGOSHIP_WRITER_ID filled in --writer-id \"\":\n%s", tc.args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", tc.args, err)
			assert.True(t, strings.Contains(err.Error(), tc.want), "%v: %v", tc.args, err)
		}
	})
}
