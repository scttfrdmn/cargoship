package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDownloadWorkers pins #1173: --workers was bound and never read. It
// defaults to the pool size download always ran with, and a value below 1 is
// a usage error, refused before any AWS call.
func TestDownloadWorkers(t *testing.T) {
	c := NewDownloadCmd()
	def, err := c.Flags().GetInt("workers")
	require.NoError(t, err)
	assert.Equal(t, manifest.DefaultRestoreConcurrency, def)

	for _, n := range []string{"0", "-1"} {
		t.Run(n, func(t *testing.T) {
			c := NewDownloadCmd()
			c.SetArgs([]string{"s3://b/p/uploads/u1", t.TempDir(), "--workers", n})
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			err := c.Execute()
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		})
	}
}
