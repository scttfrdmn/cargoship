//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInfoList_ShowTheCompressionAchieved pins #1447 for info and list: a
// compressible upload said "100.0% of original", "Level: 3" and "Ratio
// 1.00:1", the placeholders every manifest recorded. They now show what the
// chunks achieved.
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
}
