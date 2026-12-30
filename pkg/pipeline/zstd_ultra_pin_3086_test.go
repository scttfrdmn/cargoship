package pipeline

import (
	"bytes"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/scttfrdmn/cargoship/pkg/compression"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertToZstdLevel_NoLevelReachesUltra is #3086's: klauspost/compress
// 1.21.0 maps zstd levels 18 and up to its new SpeedUltraCompression, 5-40
// times slower than best and about 100 MB for each concurrent encoder. An
// explicit --compression-level of 18-22 fell through to that mapping, so
// the bump would change what a level a user chose costs. Every level stays
// at best or below, and 10-22 are best.
func TestConvertToZstdLevel_NoLevelReachesUltra(t *testing.T) {
	for level := 1; level <= 22; level++ {
		got := convertToZstdLevel(compression.Level(level))
		assert.LessOrEqual(t, int(got), int(zstd.SpeedBestCompression), "level %d is %s", level, got)
		if level >= 10 {
			assert.Equal(t, zstd.SpeedBestCompression, got, "level %d is %s", level, got)
		}
	}
}

// TestEncoderPool_AHighLevelWritesBestsFrames is #3086's too: an encoder of
// the pool at 12, 18, 19 or 22 writes the frames one at 9, the #105 tier for
// best, writes.
func TestEncoderPool_AHighLevelWritesBestsFrames(t *testing.T) {
	data := bytes.Repeat([]byte("budget reservation upload chunk archive frame manifest "), 20000)
	frames := func(level compression.Level) []byte {
		t.Helper()
		pool, err := NewEncoderPool(1, level)
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()
		enc := pool.Get()
		defer pool.Put(enc)
		return enc.EncodeAll(data, nil)
	}
	best := frames(9)
	for _, level := range []compression.Level{12, 18, 19, 22} {
		assert.True(t, bytes.Equal(best, frames(level)), "level %d writes level 9's frames", level)
	}
}
