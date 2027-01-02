package pipeline

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestIncrementalScanner_SkippedAndPrevious pins what #1805's review round 2
// reads from a scan: Skipped holds the previous entries of the files found
// unchanged, by hash or by size and mtime, and only those, and Previous is the
// manifest the scan compares with.
func TestIncrementalScanner_SkippedAndPrevious(t *testing.T) {
	dir := t.TempDir()
	byHash := writeFile(t, dir, "hashed.bin", "cargoship-test 1805 hashed")
	byTime := writeFile(t, dir, "timed.txt", "cargoship-test 1805 timed")
	changed := writeFile(t, dir, "changed.txt", "cargoship-test 1805 changed")
	fi, err := os.Stat(byTime)
	require.NoError(t, err)

	hashed := manifest.FileEntry{Path: "hashed.bin", Size: int64(len("cargoship-test 1805 hashed")),
		ContentHash: md5Of(t, byHash), S3Key: "uploads/u/files/hashed.bin", ObjectETag: "e", Mode: new(uint32(0o644))}
	timed := manifest.FileEntry{Path: "timed.txt", Size: fi.Size(), ModTime: fi.ModTime(), S3Key: "uploads/u/files/timed.txt", ObjectETag: "e", Mode: new(uint32(0o644))}
	m := makeManifest([]manifest.FileEntry{hashed, timed, {Path: "changed.txt", Size: 1, S3Key: "uploads/u/files/changed.txt", ObjectETag: "e", Mode: new(uint32(0o644))}})
	s, err := NewIncrementalScanner(m, "")
	require.NoError(t, err)
	assert.Same(t, m, s.Previous())

	assert.False(t, s.ShouldUpload(byHash, "hashed.bin"))
	assert.False(t, s.ShouldUpload(byTime, "timed.txt"))
	assert.True(t, s.ShouldUpload(changed, "changed.txt"))

	got := s.Skipped()
	assert.Equal(t, []manifest.FileEntry{hashed, timed}, got)
	got[0].S3Key = "x"
	assert.Equal(t, hashed, s.Skipped()[0], "a copy is returned")
}
