package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUpload_FrameSizeOverflow pins #1440: --frame-size parses to an unsigned
// byte count, and a value of 8 EiB or more wrapped negative in the int64 the
// pipeline takes, which turned framing off without a word. It is a usage error.
func TestUpload_FrameSizeOverflow(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	// A region, so no bucket-region lookup, and an endpoint nothing listens on:
	// a case that got past its check can't reach AWS.
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	for _, tc := range []struct {
		size string
		want int
	}{
		{"8EiB", ExitUsage},
		{"9EiB", ExitUsage},
		{"9223372036854775808", ExitUsage},
		// The largest that fits passes the check and fails on the endpoint.
		{"9223372036854775807", ExitError},
	} {
		t.Run(tc.size, func(t *testing.T) {
			require.Equal(t, tc.want, runForExitCode(t, "upload", src, "s3://b/p", "--frame-size", tc.size, "--ignore-budget"),
				"--frame-size %s must exit %d", tc.size, tc.want)
		})
	}
}
