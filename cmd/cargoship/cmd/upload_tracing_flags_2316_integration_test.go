//go:build integration

package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_TracingFlagsWithoutTracingAreRefused pins #2316: upload's
// --tracing-exporter, --tracing-endpoint and --tracing-sample-rate are read
// only with --tracing, so without it each was accepted and dropped without a
// word, and the upload ran with no tracing. Each is a usage error now, before
// anything is uploaded.
func TestUpload_TracingFlagsWithoutTracingAreRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	for i, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"--tracing-exporter", "otlp", "--tracing-endpoint", "http://127.0.0.1:4318", "--tracing-sample-rate", "0.5"},
			"--tracing-exporter, --tracing-endpoint, --tracing-sample-rate apply only with --tracing"},
		{[]string{"--tracing-exporter", "stdout"}, "--tracing-exporter applies only with --tracing"},
		{[]string{"--tracing-endpoint", "http://127.0.0.1:4318"}, "--tracing-endpoint applies only with --tracing"},
		{[]string{"--tracing-sample-rate", "0.5"}, "--tracing-sample-rate applies only with --tracing"},
		{[]string{"--tracing=false", "--tracing-exporter", "otlp"}, "--tracing-exporter applies only with --tracing"},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) {
			prefix := fmt.Sprintf("tracing-2316-%d", i)
			out, err := e.upload(t, src, prefix, tc.args...)
			require.ErrorIs(t, err, ErrUsage, "exit 2\n%s", out)
			assert.Contains(t, err.Error(), tc.says)
			assert.Empty(t, e.keys(t, prefix), "nothing may be uploaded")
		})
	}

	t.Run("with --tracing they are taken", func(t *testing.T) {
		out, err := e.upload(t, src, "tracing-2316-on", "--tracing", "--tracing-exporter", "none", "--tracing-sample-rate", "0")
		require.NoError(t, err, out)
		assert.NotEmpty(t, e.keys(t, "tracing-2316-on"))
	})
}
