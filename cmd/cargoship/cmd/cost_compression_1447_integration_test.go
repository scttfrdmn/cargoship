//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCostUpload_ShowsTheCompressionAchieved pins the cost half of #1447: `cost
// upload` printed the manifest's compression_ratio as it was, so for an upload
// made before v0.51.0, which recorded the placeholder 1.0, it said "100.0%"
// and the JSON said 1. It now gives the ratio the chunks achieved, worked out
// from their sizes for such a manifest, as info and list do.
func TestCostUpload_ShowsTheCompressionAchieved(t *testing.T) {
	e := newUploadEmulator(t)
	body := strings.Repeat("cargoship-test compressible cost line, the same every time\n", 4000)
	src := writeSourceTree(t, map[string]string{"a.txt": body, "b.txt": body, "sub/c.txt": body})
	const prefix = "cost-1447"
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]

	// The manifest as a writer before v0.51.0 left it.
	m.CompressionLevel, m.CompressionRatio = 3, 1.0
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	var stored, original int64
	for _, c := range m.Chunks {
		stored += c.CompressedSize
		original += c.UncompressedSize
	}
	require.Positive(t, original)
	want := float64(stored) / float64(original)
	require.Less(t, want, 0.5, "the text compresses")

	args := []string{"cost", "upload", "--bucket", e.bucket, "--prefix", prefix, "--upload-id", m.UploadID, "--region", testRegion}
	out, err := runRootOut(t, append(args, "--json")...)
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.InDelta(t, want, got["compression_ratio"], 1e-12, "compression_ratio is the chunks' stored over original bytes")

	text, err := runRootOut(t, args...)
	require.NoError(t, err, text)
	assert.NotContains(t, text, "(100.0% compression)", "the placeholder")
	assert.Contains(t, text, fmt.Sprintf("(%.1f%% of original)", want*100))
}
