//go:build integration

package cmd

import (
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
// and the JSON said 1. Since the format floor (#3166) no such manifest is
// read, so it gives the ratio the manifest records, which every writer since
// v0.51.0 records as the compression achieved.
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
	require.Positive(t, m.CompressionRatio)
	require.Less(t, m.CompressionRatio, 0.5, "the text compresses, and the manifest records what it achieved")

	args := []string{"cost", "upload", "--bucket", e.bucket, "--prefix", prefix, "--upload-id", m.UploadID, "--region", testRegion}
	out, err := runRootOut(t, append(args, "--json")...)
	require.NoError(t, err, out)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.InDelta(t, m.CompressionRatio, got["compression_ratio"], 1e-12, "compression_ratio is the one the manifest records")

	text, err := runRootOut(t, args...)
	require.NoError(t, err, text)
	assert.NotContains(t, text, "(100.0% compression)", "the placeholder")
	assert.Contains(t, text, fmt.Sprintf("(%.1f%% of original)", m.CompressionRatio*100))
}
