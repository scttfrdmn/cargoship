package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestDiffFiles_ASameSizeReStoreWithoutAChecksum pins #2887: with a checksum
// missing on a side (sync --no-file-checksums, a version from before #725),
// DiffFiles compared sizes alone, so a file stored again at the same size
// showed as unchanged, though a different object was stored. Its time or
// its stored object differing now shows it as modified, unverified.
func TestDiffFiles_ASameSizeReStoreWithoutAChecksum(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	from := FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0, S3Key: "uploads/v1/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}
	for _, tt := range []struct {
		name       string
		to         FileEntry
		modified   bool
		unverified bool
	}{
		{"the issue's repro: another time, another object",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0.Add(time.Hour), S3Key: "uploads/v2/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}, true, true},
		{"another object, the same time",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0, S3Key: "uploads/v2/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}, true, true},
		{"another time, the same object",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0.Add(time.Hour), S3Key: "uploads/v1/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}, true, true},
		{"the same time in another zone is the same time",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0.In(time.FixedZone("X", 3600)), S3Key: "uploads/v1/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			false, false},
		{"the same entry", from, false, false},
		{"another size is a change, verified",
			FileEntry{Path: "/src/a.txt", Size: 6, ModTime: t0, S3Key: "uploads/v1/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}, true, false},
		{"a checksum on one side only is no proof",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0.Add(time.Hour), S3Key: "uploads/v2/files/a.txt",
				Checksum: "abc", ObjectETag: "e", Mode: new(uint32(0o644))}, true, true},
		{"another place in the same chunk",
			FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0, S3Key: "uploads/v1/files/a.txt", ArchiveOffset: 512, ObjectETag: "e", Mode: new(uint32(0o644))},
			true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := DiffFiles([]FileEntry{from}, []FileEntry{tt.to})
			if tt.modified {
				assert.Equal(t, []string{"/src/a.txt"}, d.Modified)
				assert.Zero(t, d.Unchanged)
			} else {
				assert.Empty(t, d.Modified)
				assert.Equal(t, 1, d.Unchanged)
			}
			if tt.unverified {
				assert.Equal(t, []string{"/src/a.txt"}, d.Unverified)
			} else {
				assert.Empty(t, d.Unverified)
			}
			assert.Equal(t, tt.modified, d.HasChanges())
		})
	}

	// Content hashes on both sides decide the content, as checksums do,
	// when either side has no checksum (sameBytes).
	a := FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0, S3Key: "uploads/v1/files/a.txt", ContentHash: "x", ObjectETag: "e", Mode: new(uint32(0o644))}
	b := a
	b.ContentHash = "y"
	d := DiffFiles([]FileEntry{a}, []FileEntry{b})
	assert.Equal(t, []string{"/src/a.txt"}, d.Modified)
	assert.Empty(t, d.Unverified, "the hashes differ: the content does")
	b.ContentHash, b.ModTime, b.S3Key = "x", t0.Add(time.Hour), "uploads/v2/files/a.txt"
	d = DiffFiles([]FileEntry{a}, []FileEntry{b})
	assert.Empty(t, d.Modified, "one hash: the same content, stored again")
	assert.Equal(t, 1, d.Unchanged)

	// Checksums on both sides decide, whatever else differs, as before.
	c1 := FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0, S3Key: "uploads/v1/files/a.txt", Checksum: "s", ObjectETag: "e", Mode: new(uint32(0o644))}
	c2 := FileEntry{Path: "/src/a.txt", Size: 5, ModTime: t0.Add(time.Hour), S3Key: "uploads/v2/files/a.txt", Checksum: "s", ObjectETag: "e", Mode: new(uint32(0o644))}
	d = DiffFiles([]FileEntry{c1}, []FileEntry{c2})
	assert.Empty(t, d.Modified, "the same checksum: unchanged")
	assert.Equal(t, 1, d.Unchanged)
}
