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

// TestCreateUpload_RefusesFewerThanOneWorker pins #1461: `create upload
// --workers -2` passed the checks and panicked in make(chan) once the upload
// began. It's a usage error, raised before any AWS call (RunE never runs).
func TestCreateUpload_RefusesFewerThanOneWorker(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	for _, n := range []string{"0", "-2"} {
		t.Run(n, func(t *testing.T) {
			c := NewCreatePipelineCmd()
			ran := false
			c.RunE = func(*cobra.Command, []string) error { ran = true; return nil }
			c.SetArgs([]string{src, "--bucket", "b", "--workers", n})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			c.SilenceUsage, c.SilenceErrors = true, true
			err := c.Execute()
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--workers must be at least 1")
			assert.False(t, ran, "the upload must not start")
		})
	}
}
