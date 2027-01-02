package manifest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splitManifest2714 records one file, p under the root /src/data, split in
// two parts of one chunk, as a manifest of a split upload does. The
// pipeline refuses to split a file (pipeline.go), so the cmd test of #2702
// can't upload one; this builds it.
func splitManifest2714(p string) *Manifest {
	const key = "uploads/u1/chunk-000.tar.zst"
	part := func(i int) FileEntry {
		return FileEntry{Path: p, Size: 8, PartIndex: i, TotalParts: 2, Offset: int64(4 * i), Length: 4,
			ChunkID: 1, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	return &Manifest{SourcePath: "/src/data", CompressionType: "zstd",
		Chunks: []ChunkEntry{{ID: 1, S3Key: key}}, Files: []FileEntry{part(0), part(1)}}
}

// TestBatchRestore_ASplitFileNamedTwiceIsOneFile pins the #2714 review of
// #2702: the parts of a split file share its path, and two names of it can
// resolve to two of them (FindFile gives the last part indexed, the
// basename and suffix scans the first), so a restore that told a repeat by
// the entry named it twice: `--file big.bin --file /src/data/big.bin` was
// restored, or kept, or failed, once a name. It is one file of the restore,
// told by its path, so naming it twice does what naming it once does, and
// DistinctTargets, which `restore jobs download` counts its files by, keeps
// one of the names.
func TestBatchRestore_ASplitFileNamedTwiceIsOneFile(t *testing.T) {
	const p = "/src/data/big.bin"
	twice := []string{"big.bin", p}
	m := splitManifest2714(p)
	se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
	byBase, _, err := se.resolveTarget(twice[0])
	require.NoError(t, err)
	byPath, _, err := se.resolveTarget(twice[1])
	require.NoError(t, err)
	require.NotSame(t, byBase, byPath, "the test needs two names that resolve to two parts")
	assert.Equal(t, []string{"big.bin"}, se.DistinctTargets(twice))

	restore := func(t *testing.T, targets []string, policy ExistingFilePolicy, there bool) *RestoreStats {
		t.Helper()
		client := &mockS3Client{chunks: createMockChunks(t, m)}
		dest := t.TempDir()
		if there {
			require.NoError(t, os.WriteFile(filepath.Join(dest, "big.bin"), []byte("kept"), 0o600))
		}
		stats, err := NewSelectiveExtractor(m, client, 0).SetExisting(policy).
			BatchRestore(context.Background(), targets, dest)
		require.NoError(t, err)
		return stats
	}
	t.Run("kept by --skip-existing", func(t *testing.T) {
		stats := restore(t, twice, ExistingSkip, true)
		assert.Equal(t, int64(1), stats.Skipped, "kept once")
		assert.Zero(t, stats.Failed)
	})
	t.Run("read", func(t *testing.T) {
		once := restore(t, twice[1:], ExistingRefuse, false)
		got := restore(t, twice, ExistingRefuse, false)
		assert.Equal(t, once.Restored, got.Restored)
		assert.Equal(t, once.Failed, got.Failed, "%v", got.Errors)
		assert.Equal(t, once.Skipped, got.Skipped)
	})
}
