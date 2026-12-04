//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestInfoList_ShowTheCompressionAchieved pins #1447 for info and list: a
// compressible upload said "100.0% of original", "Level: 3" and "Ratio
// 1.00:1", the placeholders every manifest recorded. They now show what the
// chunks achieved. A manifest written before v0.51.0, with the placeholders,
// still reads: its share comes from its chunk sizes, and its level is "not
// recorded".
func TestInfoList_ShowTheCompressionAchieved(t *testing.T) {
	e := newUploadEmulator(t)
	line := "cargoship-test compressible line, the same every time\n"
	body := strings.Repeat(line, 4000)
	src := writeSourceTree(t, map[string]string{"a.txt": body, "b.txt": body, "sub/c.txt": body})
	const prefix = "compression-1447"
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID

	check := func(t *testing.T, wantLevel string) {
		t.Helper()
		out, err := runOut(t, NewInfoCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "100.0% of original")
		assert.NotContains(t, out, "1.00:1")
		assert.Contains(t, out, "Level:            "+wantLevel)
		out, err = runOut(t, NewListCmd(), url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "100.0%")
		assert.Contains(t, out, "% of original)")
	}

	t.Run("this version", func(t *testing.T) {
		assert.Less(t, m.CompressionRatio, 0.5)
		assert.Positive(t, m.CompressionLevel)
		check(t, compressionLevelText(m))
	})

	t.Run("a manifest with the old placeholders", func(t *testing.T) {
		m.CompressionLevel, m.CompressionRatio = 3, 1.0
		require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
		got, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, m.UploadID)
		require.NoError(t, err)
		require.True(t, got.PlaceholderCompression())
		check(t, "not recorded (written before v0.51.0)")
	})
}
