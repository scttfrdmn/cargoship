package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadNumberFlags_BadValuesAreUsageErrors pins the #1651 numeric flags
// of upload and create upload that took any value: each ran the upload with a
// bad one. Each is refused, exit 2, before any S3 request.
func TestUploadNumberFlags_BadValuesAreUsageErrors(t *testing.T) {
	up := func(more ...string) []string { return append([]string{"upload", "SRC", "s3://bkt/p"}, more...) }
	create := func(more ...string) []string {
		return append([]string{"create", "upload", "SRC", "--bucket", "bkt", "--region", "us-east-1"}, more...)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"upload --direct-upload-workers -1", up("--direct-upload-workers", "-1"),
			"--direct-upload-workers must be 0 (the default, 256) or more, got -1"},
		{"upload --tracing-sample-rate 1.5", up("--tracing", "--tracing-sample-rate", "1.5"),
			"--tracing-sample-rate must be between 0.0 and 1.0, got 1.5"},
		{"upload --tracing-sample-rate -0.1", up("--tracing", "--tracing-sample-rate", "-0.1"),
			"--tracing-sample-rate must be between 0.0 and 1.0, got -0.1"},
		{"upload --tracing-sample-rate NaN", up("--tracing", "--tracing-sample-rate", "NaN"),
			"--tracing-sample-rate must be between 0.0 and 1.0, got NaN"},
		{"upload --tier-hot-days -1", up("--auto-tier", "--yes", "--tier-hot-days", "-1"),
			"--tier-hot-days must be 0 or more, got -1"},
		{"upload --tier-cold-days -1", up("--auto-tier", "--yes", "--tier-cold-days", "-1"),
			"--tier-cold-days must be 0 or more, got -1"},
		{"upload --tier-archive-days -1", up("--auto-tier", "--yes", "--tier-archive-days", "-1"),
			"--tier-archive-days must be 0 or more, got -1"},
		{"create upload --max-idle-conns -1", create("--max-idle-conns", "-1"),
			"--max-idle-conns must be 0 (no limit on connections per host) or more, got -1"},
		{"create upload --idle-conn-timeout -1s", create("--idle-conn-timeout", "-1s"),
			"--idle-conn-timeout must be 0 (no limit) or more, got -1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := configHome(t, "aws:\n  region: us-east-1\n")
			src := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1651\n"), 0o600))
			args := append([]string(nil), tt.args...)
			for i, a := range args {
				if a == "SRC" {
					args[i] = src
				}
			}
			// A flag that isn't checked runs the command: bound it.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var out bytes.Buffer
			var err error
			captureStdout(t, func() {
				root := NewRootCmd(&out)
				root.SetArgs(args)
				root.SetOut(&out)
				root.SetErr(&out)
				err = root.ExecuteContext(ctx)
			})
			require.Error(t, err, "%v was accepted:\n%s", args, out.String())
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Empty(t, fake.seen(), "refused only after reaching S3")
		})
	}
}

// TestUploadNumberFlags_BoundsAreAccepted: the values at each range's end,
// and the defaults, pass the #1651 checks. 0 is a meaning for each flag, not a
// bad value: the default worker count, no traces, no days, Go's connection
// limits and no idle timeout.
func TestUploadNumberFlags_BoundsAreAccepted(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--direct-upload-workers", "0"},
		{"--direct-upload-workers", "1"},
		{"--tracing-sample-rate", "0"},
		{"--tracing-sample-rate", "1"},
		{"--tier-hot-days", "0", "--tier-cold-days", "0", "--tier-archive-days", "0"},
		// Their order isn't checked: equal or swapped thresholds leave a class out.
		{"--tier-hot-days", "90", "--tier-cold-days", "90", "--tier-archive-days", "30"},
	} {
		c := NewUploadCmd()
		require.NoError(t, c.ParseFlags(args))
		assert.NoError(t, validateUploadNumbers(c), "%v", args)
		assert.NoError(t, validateTierDays(c), "%v", args)
	}
	for _, args := range [][]string{
		nil,
		{"--max-idle-conns", "0", "--idle-conn-timeout", "0"},
		{"--max-idle-conns", "1", "--idle-conn-timeout", "1ns"},
	} {
		c := NewCreatePipelineCmd()
		require.NoError(t, c.ParseFlags(args))
		assert.NoError(t, validateCreateUploadNumbers(c), "%v", args)
	}
}

// TestCreateUpload_HTTP2MaxStreamsSaysItDoesNothing: create upload's
// --http2-max-streams was copied into HTTPTransportConfig.MaxConcurrentStreams,
// which the transport never applies (#1651). It is deprecated, as #1044's
// no-op flags are: hidden from help, and saying so when it is passed.
func TestCreateUpload_HTTP2MaxStreamsSaysItDoesNothing(t *testing.T) {
	f := NewCreatePipelineCmd().Flags().Lookup("http2-max-streams")
	require.NotNil(t, f, "kept, so a script that passes it doesn't break")
	assert.Contains(t, f.Deprecated, "it has no effect")
}
