package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFlags1044_RefusedBeforeAnyS3Call pins the #1044 flags that are now usage
// errors (exit 2). Each is rejected while the arguments are validated, before
// any AWS client is built, so these need no emulator.
func TestFlags1044_RefusedBeforeAnyS3Call(t *testing.T) {
	src := t.TempDir()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"upload --shard-count 33",
			[]string{"upload", src, "s3://dest-bucket/p", "--shard-count", "33"}, "--shard-count must be 0 (automatic) or 1-32"},
		{"create upload --destination",
			[]string{"create", "upload", src, "--bucket", "b", "--destination", t.TempDir()}, "unknown flag: --destination"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			root := NewRootCmd(&out)
			root.SetArgs(tt.args)
			root.SetOut(&out)
			root.SetErr(&out)
			err := root.Execute()
			assert.ErrorContains(t, err, tt.want)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		})
	}
}

// TestFlags1044_DefaultTransporterIsBasic: the default transporter is the
// one that actually runs. #3171: the deprecated flags #1044 kept (--bucket,
// --interactive, --disable-staging) are gone (TestRemovedFlags_3171).
func TestFlags1044_DefaultTransporterIsBasic(t *testing.T) {
	assert.Equal(t, "basic", NewUploadCmd().Flags().Lookup("transporter").DefValue,
		"the default transporter is the one that actually runs")
}
