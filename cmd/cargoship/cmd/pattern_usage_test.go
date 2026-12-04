package cmd

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPattern_MalformedIsAUsageError pins #1433: a malformed --pattern matched
// no file, so list said "0 files" and download "no files matched", both as
// though the upload held none. It is now a usage error, before any AWS call.
func TestPattern_MalformedIsAUsageError(t *testing.T) {
	for name, c := range map[string]func() *cobra.Command{"list": NewListCmd, "download": NewDownloadCmd} {
		t.Run(name, func(t *testing.T) {
			cmd := c()
			cmd.SetArgs([]string{"s3://b/p/uploads/u1", t.TempDir(), "--pattern", "data/[a-"})
			if name == "list" {
				cmd.SetArgs([]string{"s3://b/p/uploads/u1", "--pattern", "data/[a-"})
			}
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "--pattern")
		})
	}
}
