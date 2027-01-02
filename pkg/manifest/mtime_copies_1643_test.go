package manifest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSameModTime_CoarserCopies pins #1643 item 1: a copy that keeps the
// modification time at millisecond precision (Java's File.setLastModified,
// tools that copy through it, some FUSE mounts) truncates it to 1 ms, and a
// FAT volume stores it in 2 s units, which Windows rounds up as well as
// down. Either made every file of a tree restored that way look changed, and
// the next sync uploaded it all again.
func TestSameModTime_CoarserCopies(t *testing.T) {
	recorded := time.Date(2026, 12, 1, 10, 30, 15, 123456789, time.UTC)
	tests := []struct {
		name  string
		local time.Time
		same  bool
	}{
		{"truncated to 1 ms", recorded.Truncate(time.Millisecond), true},
		{"FAT, rounded down", time.Date(2026, 12, 1, 10, 30, 14, 0, time.UTC), true},
		{"FAT, rounded up", time.Date(2026, 12, 1, 10, 30, 16, 0, time.UTC), true},
		{"an older copy", time.Date(2026, 12, 1, 10, 30, 12, 0, time.UTC), false},
		{"a newer one past FAT's rounding", time.Date(2026, 12, 1, 10, 30, 18, 0, time.UTC), false},
		{"a second later, not on FAT's grid", time.Date(2026, 12, 1, 10, 30, 17, 0, time.UTC), false},
		{"a millisecond later", recorded.Truncate(time.Millisecond).Add(time.Millisecond), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.same, sameModTime(tt.local, recorded))
		})
	}

	// A time already on FAT's grid rounds to itself only.
	even := time.Date(2026, 12, 1, 10, 30, 16, 0, time.UTC)
	assert.True(t, sameModTime(even, even))
	assert.False(t, sameModTime(even.Add(2*time.Second), even), "an exact time doesn't round up")
}

// TestComputeDelta_WholeSecondRewriteIsModified pins #1643's review: FAT's
// round-up must not reach a time recorded on a whole-second filesystem
// (HFS+, ext4 with 128-byte inodes, sshfs). A sync there records 10:30:15,
// and a same-size rewrite in the next second reads 10:30:16, FAT's round-up
// of the recorded time, so it counted as unchanged and was never uploaded:
// with no content check (#678), nothing catches it later. Only a time
// recorded finer than a second rounds up.
func TestComputeDelta_WholeSecondRewriteIsModified(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "a.txt")
	recorded := time.Date(2026, 12, 1, 10, 30, 15, 0, time.UTC)
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test v1"), 0o600))
	require.NoError(t, os.Chtimes(path, recorded, recorded))
	prev := &Manifest{Version: ManifestVersion, SourcePath: src,
		Files: []FileEntry{{Path: path, Size: int64(len("cargoship-test v1")), ModTime: recorded, S3Key: "uploads/v1/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}

	rewritten := recorded.Add(time.Second)
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test v2"), 0o600))
	require.NoError(t, os.Chtimes(path, rewritten, rewritten))
	local, err := ScanLocalFiles(src)
	require.NoError(t, err)
	delta, err := ComputeDelta(local, prev, &SyncOptions{})
	require.NoError(t, err)
	assert.Len(t, delta.Modified, 1, "a same-size rewrite a second later changed the file")
	assert.Empty(t, delta.Same)

	assert.False(t, sameModTime(rewritten, recorded), "a whole-second time doesn't round up")
	assert.True(t, sameModTime(rewritten, recorded.Add(time.Millisecond)), "one recorded finer than a second still does")
}
