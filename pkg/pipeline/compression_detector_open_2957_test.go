package pipeline

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShouldCompress_AFileThatCantBeOpenedDecidesNothing pins #2957: a file
// whose open failed showed ShouldCompress nothing of its content, so it was
// judged compressible, and that verdict was its extension's too: it set
// unprobed, so no later large file of the extension was probed (#511), and
// it counted toward the extension's 8 samples (#2812). A random 8 MiB+1
// .dat after one such file was zstd-framed. The file itself is still judged
// compressible (the archive leaves it out, #1766), but decides nothing for
// its extension.
func TestShouldCompress_AFileThatCantBeOpenedDecidesNothing(t *testing.T) {
	dir := t.TempDir()
	random := filepath.Join(dir, "random.dat")
	buf := make([]byte, probeMinSize+1)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	copy(buf, noMagicPrefix)
	require.NoError(t, os.WriteFile(random, buf, 0o600))
	gzipped := filepath.Join(dir, "packed.dat")
	require.NoError(t, os.WriteFile(gzipped, gzipped2812(t, "cargoship-test 2957"), 0o600))
	cantOpen := func() (*os.File, error) { return nil, errors.New("open gone.dat: permission denied") }

	d := NewCompressionDetector()
	should, reason := d.ShouldCompress(random, openForTest(random))
	require.False(t, should, reason)
	require.Equal(t, "incompressible_probe", reason, "on a fresh detector")

	should, reason = d.ShouldCompress(filepath.Join(dir, "gone.dat"), cantOpen)
	assert.True(t, should, "a file that can't be opened is judged compressible, as before: %s", reason)

	should, reason = d.ShouldCompress(random, openForTest(random))
	assert.False(t, should, reason)
	assert.Equal(t, "incompressible_probe", reason, "after a .dat that couldn't be opened")

	// Nor do as many as an extension's sample, so its next file is judged
	// on its content still.
	d = NewCompressionDetector()
	for range sampledPerExtension {
		d.ShouldCompress(filepath.Join(dir, "gone.dat"), cantOpen)
	}
	_, decided := d.decisionCache.Load(".dat")
	assert.False(t, decided, "files that couldn't be opened closed the extension's sample")
	should, reason = d.ShouldCompress(random, openForTest(random))
	assert.False(t, should, reason)
	assert.Equal(t, "incompressible_probe", reason)
	should, reason = d.ShouldCompress(gzipped, openForTest(gzipped))
	assert.False(t, should, reason)
	assert.Equal(t, "already_compressed_magic:GZIP", reason)
}
