package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ResumeFlagsNeedResume pins #1648: `create upload
// --upload-id X` and `--skip-existing` without --resume were accepted and
// ignored, since the pipeline reads them only when it resumes, so the run was
// a fresh upload under a new ID. They are usage errors without --resume,
// raised before any AWS call (RunE never runs). #1834: set to a value that
// asks for nothing (--skip-existing=false, --upload-id ""), they're accepted,
// as a new upload doesn't need them.
func TestCreateUpload_ResumeFlagsNeedResume(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	for _, c := range []struct {
		name string
		args []string
		want string // "" for no error
	}{
		{"--upload-id", []string{"--upload-id", "20261206-0000000000001648"}, "--upload-id applies only with --resume"},
		{"--skip-existing", []string{"--skip-existing"}, "--skip-existing applies only with --resume"},
		{"both", []string{"--upload-id", "20261206-0000000000001648", "--skip-existing"},
			"--upload-id, --skip-existing apply only with --resume"},
		{"--upload-id with --resume", []string{"--resume", "--upload-id", "20261206-0000000000001648"}, ""},
		{"--skip-existing with --resume", []string{"--resume", "--skip-existing"}, ""},
		// #1834: a value that asks for nothing is no request to resume.
		{"--skip-existing=false", []string{"--skip-existing=false"}, ""},
		{"--upload-id empty", []string{"--upload-id", ""}, ""},
		{"--upload-id= and --skip-existing=false", []string{"--upload-id=", "--skip-existing=false"}, ""},
		{"--upload-id with --skip-existing=false", []string{"--upload-id", "20261206-0000000000001648", "--skip-existing=false"},
			"--upload-id applies only with --resume"},
		{"--resume=false with --skip-existing", []string{"--resume=false", "--skip-existing"}, "--skip-existing applies only with --resume"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := NewCreatePipelineCmd()
			ran := false
			cmd.RunE = func(*cobra.Command, []string) error { ran = true; return nil }
			cmd.SetArgs(append([]string{src, "--bucket", "b"}, c.args...))
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			if c.want == "" {
				require.NoError(t, err)
				assert.True(t, ran)
				return
			}
			require.Error(t, err, "the flag would be ignored")
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), c.want)
			assert.False(t, ran, "the upload must not start")
		})
	}
}
