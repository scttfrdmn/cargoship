package manifest

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreStats_FailedUnnamed pins the count a restore's error ends with
// (#2108 review). The error lists the first 5 reasons, and it counted only
// the rest of the 20 reasons the restore keeps. So of 30 refused files and 1
// restored, a0056's probe, it listed 5 and said 15 more: 10 files short.
// FailedUnnamed counts every failed file the listed reasons don't fail, and
// a chunk's reason counts each of its files.
func TestRestoreStats_FailedUnnamed(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	oneChunk := func(paths ...string) *Manifest {
		m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
			Chunks: []ChunkEntry{{ID: 0, S3Key: key}}}
		for _, p := range paths {
			m.Files = append(m.Files, FileEntry{Path: p, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
		}
		return m
	}
	restore := func(t *testing.T, m *Manifest, stored []byte, targets []string) *RestoreStats {
		t.Helper()
		client := &mockS3Client{chunks: map[string][]byte{key: stored}}
		stats, err := NewSelectiveExtractor(m, client, 0).SetFlatten(false).BatchRestore(restoreCtx(t), targets, t.TempDir())
		require.NoError(t, err)
		return stats
	}
	thirtyAndOne := func(t *testing.T, stats *RestoreStats) {
		t.Helper()
		assert.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
		assert.Equal(t, int64(30), stats.Failed)
		assert.Len(t, stats.Errors, maxRecordedErrors)
		assert.Equal(t, int64(25), stats.FailedUnnamed(5), "30 failed, 5 of them named")
		assert.Equal(t, int64(10), stats.FailedUnnamed(maxRecordedErrors), "past the 20 reasons kept")
		assert.Equal(t, int64(10), stats.FailedUnnamed(100))
		assert.Equal(t, int64(30), stats.FailedUnnamed(0))
	}

	t.Run("30 failed one by one and 1 restored", func(t *testing.T) {
		// Targets the manifest doesn't hold fail one by one, as refused
		// names do, on every OS.
		m := oneChunk("/src/ok.txt")
		targets := []string{"/src/ok.txt"}
		for i := range 30 {
			targets = append(targets, fmt.Sprintf("/src/missing-%02d.txt", i))
		}
		thirtyAndOne(t, restore(t, m, buildZstdTar(t, m.Files), targets))
	})
	t.Run("30 refused and 1 restored", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("only Windows refuses a name for holding '?' (#2072)")
		}
		paths := []string{"/src/ok.txt"}
		for i := range 30 {
			paths = append(paths, fmt.Sprintf("/src/q?%02d.txt", i))
		}
		m := oneChunk(paths...)
		stats := restore(t, m, buildZstdTar(t, m.Files), paths)
		thirtyAndOne(t, stats)
		assert.Contains(t, stats.Errors[0], "holds '?', which Windows doesn't allow in a name")
	})
	t.Run("a chunk's reason counts each of its files", func(t *testing.T) {
		var paths []string
		for i := range 10 {
			paths = append(paths, fmt.Sprintf("/src/f%02d.txt", i))
		}
		m := oneChunk(paths...)
		full := buildZstdTar(t, m.Files)
		m.Chunks[0].CompressedSize = int64(len(full))
		m.Chunks[0].Checksum = sha256hex(full) // so the empty object is short (trustedChunkSize)
		stats := restore(t, m, []byte{}, paths)
		assert.Equal(t, int64(10), stats.Failed)
		require.Len(t, stats.Errors, 1, "one reason, for the chunk")
		assert.Zero(t, stats.FailedUnnamed(1), "the chunk's reason fails all 10")
		assert.Equal(t, int64(10), stats.FailedUnnamed(0))
	})
	t.Run("a RestoreStats a caller built counts one a reason", func(t *testing.T) {
		stats := &RestoreStats{Failed: 7, Errors: []string{"a", "b", "c", "d", "e", "f", "g"}}
		assert.Equal(t, int64(2), stats.FailedUnnamed(5))
		(&SelectiveExtractor{}).noteFailure(stats, 3, assert.AnError)
		assert.Equal(t, int64(5), stats.FailedUnnamed(5), "a chunk's 3 past the 7 it was given")
		assert.Zero(t, stats.FailedUnnamed(8))
	})
}
