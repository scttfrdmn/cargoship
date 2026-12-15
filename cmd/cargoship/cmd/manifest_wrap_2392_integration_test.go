//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestReads_WrapTheirErrorOnce pins #2392 item 3: info --json,
// verify and cost upload wrapped a manifest read that found nothing in
// "failed to download manifest from S3", which the manifest package's
// not-found error already starts with, so it said so twice; and balance's
// "failed to download manifest" wrapped it again, in other words. Each says
// it once now.
func TestManifestReads_WrapTheirErrorOnce(t *testing.T) {
	e := newUploadEmulator(t)
	const id = "20261214-0000000000002392"
	url := "s3://" + e.bucket + "/wrap-2392/uploads/" + id
	for _, args := range [][]string{
		{"info", url, "--json"},
		{"verify", url},
		{"cost", "upload", url},
		{"balance", url},
	} {
		name := args[0]
		if name == "cost" {
			name = "cost upload"
		}
		t.Run(name, func(t *testing.T) {
			out, err := runRootCaptured(t, "", append(args, "--region", testRegion)...)
			require.Error(t, err, out)
			assert.Equal(t, 1, strings.Count(err.Error(), "failed to download manifest"), "wrapped once: %v", err)
			assert.Contains(t, err.Error(), "NoSuchKey", "the read's own error is kept: %v", err)
		})
	}
}
