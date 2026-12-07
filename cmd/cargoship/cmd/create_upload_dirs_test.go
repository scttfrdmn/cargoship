package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

// TestCreateUpload_ResumeTakesOneDir pins #1017's usage rule: each SOURCE_DIR is
// its own upload, and --resume / --upload-id name one upload, so combining them
// with several directories is a usage error (exit 2), before any S3 call.
func TestCreateUpload_ResumeTakesOneDir(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	tests := []struct {
		name  string
		args  []string
		usage bool
	}{
		{"two dirs", []string{a, b}, false},
		{"one dir with --resume", []string{a, "--resume"}, false},
		{"two dirs with --resume", []string{a, b, "--resume"}, true},
		{"two dirs with --upload-id", []string{a, b, "--upload-id", "20260101-abcd1234"}, true},
		// #1834: a value that asks for nothing names no upload.
		{"two dirs with --resume=false", []string{a, b, "--resume=false"}, false},
		{"two dirs with an empty --upload-id", []string{a, b, "--upload-id", ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCreatePipelineCmd()
			c.SetArgs(append(tt.args, "--bucket", "b"))
			c.RunE = func(*cobra.Command, []string) error { return nil } // stop before any S3 call
			err := c.Execute()
			if tt.usage {
				assert.ErrorContains(t, err, "exactly one SOURCE_DIR")
				assert.Equal(t, ExitUsage, ExitCode(err))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
