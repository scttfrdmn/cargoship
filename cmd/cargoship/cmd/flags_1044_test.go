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
		{"upload --bucket disagreeing with DESTINATION",
			[]string{"upload", src, "s3://dest-bucket/p", "--bucket", "other-bucket"}, "disagrees with the destination's bucket"},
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

// TestFlags1044_DeprecatedFlagsSayTheyDoNothing pins the flags kept only so
// existing scripts don't break: cobra hides them from help and, when one is
// passed, says it has no effect.
func TestFlags1044_DeprecatedFlagsSayTheyDoNothing(t *testing.T) {
	up := NewUploadCmd()
	for _, name := range []string{"interactive", "disable-staging", "bucket"} {
		f := up.Flags().Lookup(name)
		if assert.NotNil(t, f, name) {
			assert.NotEmpty(t, f.Deprecated, "--%s must be deprecated, not silently ignored", name)
		}
	}
	assert.Equal(t, "basic", up.Flags().Lookup("transporter").DefValue,
		"the default transporter is the one that actually runs")
}
