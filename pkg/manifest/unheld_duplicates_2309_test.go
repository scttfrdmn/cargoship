package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuilder_UnheldDuplicates pins #2309 in the builder. The dedup index
// records the original as the scan hashed it; the original's entry records
// it as it was stored. A duplicate of an original stored with another size,
// checksum or, without one, modification time is one no object holds the
// bytes of: UnheldDuplicates lists it, and PatchDuplicateLocations doesn't
// point it at the original's object. One whose original is stored as it was
// hashed is patched, as before, and one whose original isn't stored is left
// to the caller, which leaves it out with its original (#1766).
func TestBuilder_UnheldDuplicates(t *testing.T) {
	dir := t.TempDir()
	orig, dup := filepath.Join(dir, "orig.bin"), filepath.Join(dir, "dup.bin")
	content := []byte("cargoship-test 2309 identical content for dedup")
	for _, p := range []string{orig, dup} {
		require.NoError(t, os.WriteFile(p, content, 0o600))
	}
	hashedAt := time.Date(2026, 12, 14, 10, 0, 0, 123456789, time.UTC)
	require.NoError(t, os.Chtimes(orig, hashedAt, hashedAt))
	info, err := os.Stat(orig)
	require.NoError(t, err)

	idx := NewFileDeduplicationIndex()
	_, _, err = idx.AddFile(orig, -1, -1, "")
	require.NoError(t, err)
	isDup, loc, err := idx.AddFile(dup, -1, -1, "")
	require.NoError(t, err)
	require.True(t, isDup)

	for _, tc := range []struct {
		name   string
		stored func(*FileEntry) // the original's entry as it was stored
		unheld string           // what UnheldDuplicates says changed; "" for none
		patch  bool
	}{
		{"stored as it was hashed", func(*FileEntry) {}, "", true},
		{"stored as it was hashed, without a checksum", func(e *FileEntry) { e.Checksum = "" }, "", true},
		{"another size", func(e *FileEntry) { e.Size++ }, "bytes when it was hashed", false},
		{"another modification time, within the second", func(e *FileEntry) {
			e.ModTime, e.Checksum = e.ModTime.Add(time.Millisecond), ""
		}, "when it was hashed and at", false},
		// #2309 review: the checksum of the bytes stored shows they are the
		// bytes hashed, whatever the modification time.
		{"another modification time, with the checksum of the bytes hashed", func(e *FileEntry) {
			e.ModTime = e.ModTime.Add(time.Millisecond)
		}, "", true},
		// #2309 review: an entry that records no modification time is
		// compared on its size alone, as it was before.
		{"no modification time recorded", func(e *FileEntry) { e.ModTime, e.Checksum = time.Time{}, "" }, "", true},
		{"another checksum", func(e *FileEntry) { e.Checksum = strings.Repeat("0", 64) }, "SHA-256 was", false},
		{"not stored", func(e *FileEntry) { e.S3Key = "" }, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilder("u1", dir, "bucket", "prefix", "us-west-2")
			require.NoError(t, err)
			entry := FileEntry{Path: orig, Size: info.Size(), ModTime: info.ModTime(), Checksum: loc.Hash,
				S3Key: "prefix/uploads/u1/shard-0/chunk-3.tar.zst", ChunkID: 3}
			tc.stored(&entry)
			b.AddFile(entry)
			b.AddFile(FileEntry{Path: dup, Size: info.Size(), IsDuplicate: true, DuplicateOfHash: loc.Hash,
				Checksum: loc.Hash, ChunkID: -1, ShardID: -1, Mode: new(uint32(0o644))})

			unheld := b.UnheldDuplicates(idx)
			if tc.unheld == "" {
				assert.Empty(t, unheld)
			} else if assert.Len(t, unheld, 1) {
				assert.Equal(t, dup, unheld[0].Path)
				assert.Equal(t, orig, unheld[0].Original)
				assert.Contains(t, unheld[0].Change, tc.unheld)
			}

			b.PatchDuplicateLocations(idx)
			got := b.Build().Files[1]
			require.Equal(t, dup, got.Path)
			if tc.patch {
				assert.Equal(t, entry.S3Key, got.S3Key, "the duplicate points at its original's object")
				assert.Equal(t, 3, got.ChunkID)
			} else {
				assert.Empty(t, got.S3Key, "the duplicate isn't pointed at an object that doesn't hold its bytes")
			}
		})
	}
}
