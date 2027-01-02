package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// destIgnoresNormalization probes dir the way a user would see it: a file
// created under a name's NFD form, looked up under its NFC form.
func destIgnoresNormalization(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "cargoship-probe-cafe\u0301") // NFD
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	defer func() { _ = os.Remove(probe) }()
	_, err := os.Stat(filepath.Join(dir, "cargoship-probe-caf\u00e9")) // NFC
	return err == nil
}

// TestBatchRestore_RefusesNormalizationCollisions pins #981: a manifest from
// Linux can hold cafe in both NFC and NFD, two different names there. On
// macOS's APFS and HFS+ they are one file, so the second restore replaced the
// first and the restore reported both restored. Like #912's case collisions,
// the restore is now refused before anything is written. Where the
// destination keeps the two names apart, both restore.
func TestBatchRestore_RefusesNormalizationCollisions(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	nfc, nfd := "/src/caf\u00e9.txt", "/src/cafe\u0301.txt"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: nfc, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: nfd, Size: 128, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}

	dest := t.TempDir()
	insensitive := destIgnoresNormalization(t, dest)
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{nfc, nfd}, dest)
	if !insensitive {
		require.NoError(t, err)
		assert.Equal(t, int64(2), stats.Restored, "a normalization-sensitive destination keeps both")
		return
	}
	require.Error(t, err, "two names for one file on this destination must be refused, not silently merged")
	assert.Contains(t, err.Error(), "collision")
	assert.Contains(t, err.Error(), "Unicode normalization")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "a refused restore writes nothing")
}

// TestCheckOutputCollisions_FoldsNormalizationWhenAsked covers the fold on any
// platform: names that differ only in normalization collide once folded.
func TestCheckOutputCollisions_FoldsNormalizationWhenAsked(t *testing.T) {
	nfc, nfd := "/d/caf\u00e9.txt", "/d/cafe\u0301.txt"
	require.NotEqual(t, nfc, nfd)
	assert.Equal(t, outputKey(nfc, false, true), outputKey(nfd, false, true))
	assert.NotEqual(t, outputKey(nfc, false, false), outputKey(nfd, false, false))
	assert.Equal(t, outputKey("/d/CAFE\u0301.txt", true, true), outputKey(nfc, true, true))
}
