//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRandomText_IsNeverTakenForCompressedData pins #2788: randomText's
// random bytes began with a signature the archiver's compression detector
// takes for compressed data, GZIP's 1F 8B, MP3's FF FB, PE's 4D 5A and a
// few more, about once in 13,300 (7.53e-05, measured over 5e7 headers).
// The detector caches that verdict by extension, so one such .dat file had
// a run store every .dat chunk uncompressed, as chunk-N.tar, and a test
// that names chunk-0.tar.zst failed, once in a while, whatever the load.
// randomText's content is never taken for compressed data now. 100,000
// draws find such a header with a probability of 0.9995.
func TestRandomText_IsNeverTakenForCompressedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.dat")
	open := func() (*os.File, error) { return os.Open(path) }
	for i := range 100_000 {
		data := randomText(t, 16)
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		// A detector of its own each time: it caches a verdict by extension.
		ok, reason := pipeline.NewCompressionDetector().ShouldCompress(path, open)
		require.True(t, ok, "draw %d, % x, is taken for compressed data: %s", i, data, reason)
	}
}
