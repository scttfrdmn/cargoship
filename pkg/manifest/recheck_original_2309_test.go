package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFileDeduplicationIndex_RecheckOriginal pins #2309's review. An
// original stored without a checksum is recorded by its size and
// modification time, which a writer that rewrites it in place can keep, but
// not its status change time. UncheckedOriginals lists such an original, once,
// and RecheckOriginal compares a later stat of it with its stat as it was
// hashed. A change it finds, or a stat that failed, leaves the duplicate
// unheld: UnheldDuplicates lists it and PatchDuplicateLocations doesn't
// point it at the original's object.
func TestFileDeduplicationIndex_RecheckOriginal(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "orig.bin")
	dups := []string{filepath.Join(dir, "dup1.bin"), filepath.Join(dir, "dup2.bin")}
	content := []byte("cargoship-test 2309 review identical content")
	for _, p := range append([]string{orig}, dups...) {
		require.NoError(t, os.WriteFile(p, content, 0o600))
	}
	hashedAt := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(orig, hashedAt, hashedAt))
	info, err := os.Stat(orig)
	require.NoError(t, err)
	changedAt := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		checksum bool                        // the original's entry has one
		ctime    time.Time                   // the status change time the later stat gives
		stat     func() (os.FileInfo, error) // the later stat
		change   string                      // what RecheckOriginal finds; "" for none
		unheld   bool                        // the duplicates are left unheld
	}{
		{name: "unchanged", ctime: hashedAt, stat: func() (os.FileInfo, error) { return info, nil }},
		{name: "its status changed", ctime: changedAt, stat: func() (os.FileInfo, error) { return info, nil },
			change: "its status changed at", unheld: true},
		{name: "a new size", ctime: hashedAt, stat: func() (os.FileInfo, error) { return resized{info}, nil },
			change: "bytes when it was hashed and", unheld: true},
		{name: "the stat failed", ctime: hashedAt, stat: func() (os.FileInfo, error) { return nil, errors.New("gone") },
			change: "couldn't be checked once it was stored: gone", unheld: true},
		{name: "with a checksum, not listed", checksum: true, ctime: changedAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctime := hashedAt
			idx := NewFileDeduplicationIndex()
			idx.SetChangeTime(func(os.FileInfo) time.Time { return ctime })
			_, _, err := idx.AddFile(orig, -1, -1, "")
			require.NoError(t, err)
			var loc *FileLocation
			for _, p := range dups {
				isDup, l, err := idx.AddFile(p, -1, -1, "")
				require.NoError(t, err)
				require.True(t, isDup)
				loc = l
			}

			b, err := NewBuilder("u1", dir, "bucket", "prefix", "us-west-2")
			require.NoError(t, err)
			entry := FileEntry{Path: orig, Size: info.Size(), ModTime: info.ModTime(),
				S3Key: "prefix/uploads/u1/files/orig.bin", ObjectETag: "e", Mode: new(uint32(0o644))}
			if tc.checksum {
				entry.Checksum = loc.Hash
			}
			b.AddFile(entry)
			for _, p := range dups {
				b.AddFile(FileEntry{Path: p, Size: info.Size(), IsDuplicate: true, DuplicateOfHash: loc.Hash,
					Checksum: loc.Hash, ChunkID: -1, ShardID: -1, Mode: new(uint32(0o644))})
			}

			unchecked := b.UncheckedOriginals(idx)
			if tc.checksum {
				assert.Empty(t, unchecked, "the checksum shows the bytes stored")
				return
			}
			require.Equal(t, []*FileLocation{loc}, unchecked, "the original of both, once")
			ctime = tc.ctime
			later, statErr := tc.stat()
			got := idx.RecheckOriginal(loc, later, statErr)
			if tc.change == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, tc.change)
				assert.Contains(t, got, "--no-file-checksums")
			}

			unheld := b.UnheldDuplicates(idx)
			b.PatchDuplicateLocations(idx)
			if !tc.unheld {
				assert.Empty(t, unheld)
				assert.Equal(t, entry.S3Key, b.Build().Files[1].S3Key, "patched")
				return
			}
			if assert.Len(t, unheld, 2) {
				assert.Equal(t, got, unheld[0].Change)
			}
			for _, f := range b.Build().Files[1:] {
				assert.Empty(t, f.S3Key, "%s isn't pointed at an object that may not hold its bytes", f.Path)
			}
		})
	}
}

// resized is a stat of a file grown by a byte.
type resized struct{ os.FileInfo }

func (r resized) Size() int64 { return r.FileInfo.Size() + 1 }

// TestFileDeduplicationIndex_ExportListed pins #2309's review: the
// deduplication record of a manifest counts the copies it lists, and
// records the originals it lists as stored as they were hashed, each with
// the copies of it it lists. A copy the upload left out, an original it left
// out and one stored with other bytes than it hashed are neither counted
// nor recorded.
func TestFileDeduplicationIndex_ExportListed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		return p
	}
	a, a1, a2 := write("a", "cargoship-test aaaa"), write("a1", "cargoship-test aaaa"), write("a2", "cargoship-test aaaa")
	c, c1 := write("c", "cargoship-test cccccc"), write("c1", "cargoship-test cccccc")
	d, d1 := write("d", "cargoship-test dd"), write("d1", "cargoship-test dd")
	lone := write("lone", "cargoship-test lone file")
	idx := NewFileDeduplicationIndex()
	locs := map[string]*FileLocation{}
	for _, p := range []string{a, a1, a2, c, c1, d, d1, lone} {
		isDup, loc, err := idx.AddFile(p, -1, -1, "")
		require.NoError(t, err)
		if isDup {
			locs[p] = loc
		}
	}
	stored := func(p string, size int64) FileEntry {
		info, err := os.Stat(p)
		require.NoError(t, err)
		return FileEntry{Path: p, Size: size, ModTime: info.ModTime(), S3Key: "k/" + filepath.Base(p), ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	copyOf := func(p, of string) FileEntry {
		return FileEntry{Path: p, Size: locs[p].Size, IsDuplicate: true, DuplicateOfHash: locs[p].Hash,
			S3Key: "k/" + filepath.Base(of), Mode: new(uint32(0o644))}
	}
	files := []FileEntry{
		stored(a, 19), copyOf(a1, a), // a2, a copy of a, was left out
		stored(c, 99), // c was stored with other bytes; its copy was left out
		copyOf(d1, d), // d was left out, so its copy is counted as neither
		stored(lone, 24),
	}
	got := idx.ExportListed(files)
	assert.Equal(t, int64(1), got.DuplicateFiles, "a1")
	assert.Equal(t, int64(19), got.BytesSaved)
	assert.Equal(t, int64(2), got.UniqueFiles, "a and lone")
	assert.Equal(t, int64(19+19+24), got.BytesProcessed)
	assert.InDelta(t, 100*19.0/62, got.DeduplicationPct, 1e-9)
	require.Len(t, got.FileReferences, 2)
	assert.Equal(t, int32(2), got.FileReferences[locs[a1].Hash].RefCount, "a and a1")
	assert.NotContains(t, got.FileReferences, locs[c1].Hash, "c's object doesn't hold the bytes hashed")
	assert.NotContains(t, got.FileReferences, locs[d1].Hash, "d isn't listed")
}
