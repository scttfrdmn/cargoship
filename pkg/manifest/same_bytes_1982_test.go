package manifest

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSameBytes pins what #1982 takes for one file's bytes under two
// spellings of a root in one version (review round 2, L1): one size, and one
// checksum, or else one content hash, or else one offset past the start of
// one chunk. Without such a record, two entries are two contents, and a
// restore refuses rather than keep one of them silently.
func TestSameBytes(t *testing.T) {
	const chunk, next = "uploads/c1/shard-0/chunk-0.tar.zst", "uploads/c1/shard-0/chunk-1.tar.zst"
	at := func(key string, off int64) FileEntry {
		return FileEntry{Size: 5, S3Key: key, ArchiveOffset: off, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	with := func(f FileEntry, sum, md5 string) FileEntry {
		f.Checksum, f.ContentHash = sum, md5
		return f
	}
	sized := func(f FileEntry, n int64) FileEntry {
		f.Size = n
		return f
	}
	for _, c := range []struct {
		name string
		a, b FileEntry
		want bool
	}{
		{"one offset of one chunk", at(chunk, 512), at(chunk, 512), true},
		// Z1: offset 0 records no place in a chunk, as of a direct upload's
		// object or an entry written before offsets were recorded.
		{"offset 0 of one chunk", at(chunk, 0), at(chunk, 0), false},
		// Z5: every chunk's first file is at data offset 512, so a compaction
		// of checksum-less versions holds A0 in u2's chunk and A in u3's at
		// one offset.
		{"one offset of two chunks", at(chunk, 512), at(next, 512), false},
		{"two offsets of one chunk", at(chunk, 512), at(chunk, 1536), false},
		{"one direct object each", at("uploads/c1/files/a", 0), at("uploads/c1/files/b", 0), false},
		{"one checksum, in two chunks", with(at(chunk, 512), "sha-a", ""), with(at(next, 2048), "sha-a", ""), true},
		{"two checksums, at one offset of one chunk", with(at(chunk, 512), "sha-a", ""), with(at(chunk, 512), "sha-b", ""), false},
		{"a checksum on one side only, at one offset of one chunk", with(at(chunk, 512), "sha-a", ""), at(chunk, 512), true},
		{"a checksum on one side only, in two chunks", with(at(chunk, 512), "sha-a", ""), at(next, 512), false},
		// Z7: a content hash (MD5, #172) alone says so.
		{"one content hash only, in two chunks", with(at(chunk, 512), "", "md5-a"), with(at(next, 512), "", "md5-a"), true},
		{"two content hashes, at one offset of one chunk", with(at(chunk, 512), "", "md5-a"), with(at(chunk, 512), "", "md5-b"), false},
		{"a checksum on one side, one content hash", with(at(chunk, 512), "sha-a", "md5-a"), with(at(next, 512), "", "md5-a"), true},
		// Z6: a record of one content at two sizes is no record of one file.
		{"two sizes, one checksum", with(at(chunk, 512), "sha-a", ""), with(sized(at(next, 512), 6), "sha-a", ""), false},
		{"two sizes, one content hash", with(at(chunk, 512), "", "md5-a"), with(sized(at(next, 512), 6), "", "md5-a"), false},
		{"two sizes, at one offset of one chunk", at(chunk, 512), sized(at(chunk, 512), 6), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, sameBytes(c.a, c.b))
			assert.Equal(t, c.want, sameBytes(c.b, c.a), "in either order")
		})
	}
}

// TestSamePartsBytes pins that a split file's parts under one spelling are
// one file's bytes under another only part for part (#1982 review round 2):
// one part of it, though of the same bytes as that part, is another file.
func TestSamePartsBytes(t *testing.T) {
	part := func(i int, sum string) FileEntry { return FileEntry{Size: 5, PartIndex: i, Checksum: sum} }
	for _, c := range []struct {
		name string
		a, b []FileEntry
		want bool
	}{
		{"the same parts", []FileEntry{part(0, "s0"), part(1, "s1")}, []FileEntry{part(1, "s1"), part(0, "s0")}, true},
		{"one part of the two", []FileEntry{part(0, "s0")}, []FileEntry{part(0, "s0"), part(1, "s1")}, false},
		{"another part", []FileEntry{part(0, "s0"), part(1, "s1")}, []FileEntry{part(0, "s0"), part(2, "s1")}, false},
		{"a part of other bytes", []FileEntry{part(0, "s0"), part(1, "s1")}, []FileEntry{part(0, "s0"), part(1, "s2")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, samePartsBytes(c.a, c.b))
			assert.Equal(t, c.want, samePartsBytes(c.b, c.a), "in either order")
		})
	}
}

// TestMergeChain_AnUnstoredSpellingKeepsNoCopyOut pins #1982 review round
// 2 (L1, Z4): an entry with no S3Key was never stored (#902), so it is no
// spelling of a file of its version. c1 holds x.txt stored under one
// spelling and, of the same size and checksum, unstored under its root as
// recorded, which spellingsKept would prefer. Counted, it kept the unstored
// spelling, which MergeChain skips, so c1's stored copy was left out and an
// older version's copy, u0's, was the dataset's x.txt with no word.
func TestMergeChain_AnUnstoredSpellingKeepsNoCopyOut(t *testing.T) {
	for _, c := range []struct{ name, root, other, third, sep string }{
		{"a UNC root in slash form", "//SRV/share", "//srv/share", "//Srv/share", "/"},
		{"a drive root with `\\`", `C:\Data`, `c:\data`, `C:\DATA`, `\`},
	} {
		t.Run(c.name, func(t *testing.T) {
			u0 := caseVersion1982("u0", "", c.root, "uploads/u0/chunk", FileEntry{Path: c.root + c.sep + "x.txt", Size: 3})
			c1 := caseVersion1982("c1", "u0", c.root, "uploads/c1/chunk",
				FileEntry{Path: c.other + c.sep + "x.txt", Size: 4, Checksum: "sha-a", ArchiveOffset: 512},
				FileEntry{Path: c.root + c.sep + "x.txt", Size: 4, Checksum: "sha-a"})
			c1.Files[1].S3Key = "" // never stored
			merged := MergeChain([]*Manifest{c1, u0})
			assert.Equal(t, []int64{4}, sizesAt(merged, "x.txt"), "c1's stored copy, not u0's")
			assert.Contains(t, paths(merged.Files), c.other+c.sep+"x.txt")

			// #1993 review round 2 (L-A): beside two stored spellings of one
			// file's bytes, a third, never stored, of other bytes, is no
			// copy that makes them two.
			c2 := caseVersion1982("c2", "u0", c.root, "uploads/c2/chunk",
				FileEntry{Path: c.other + c.sep + "x.txt", Size: 4, Checksum: "sha-a"},
				FileEntry{Path: c.root + c.sep + "x.txt", Size: 4, Checksum: "sha-a"},
				FileEntry{Path: c.third + c.sep + "x.txt", Size: 9, Checksum: "sha-c"})
			c2.Files[2].S3Key = "" // never stored
			merged = MergeChain([]*Manifest{c2, u0})
			assert.Equal(t, []int64{4}, sizesAt(merged, "x.txt"), "one copy of c2's stored bytes")
			assert.Contains(t, paths(merged.Files), c.root+c.sep+"x.txt", "under c2's root as recorded")
		})
	}
}

// TestComputeDelta_TwoCopiesOfAPlaceNowALinkStand pins #1982 review round 2:
// a sync whose source holds a link where the previous version holds two
// copies of one file under two spellings of its root, of different bytes,
// stores nothing there, and both copies stand. Its note said the previous
// version "never stored a copy", since the place's entry is marked unstored
// so a sync stores the file again.
func TestComputeDelta_TwoCopiesOfAPlaceNowALinkStand(t *testing.T) {
	c1 := compacted1982(`C:\Data`, `c:\data`, `\`, false)
	d, err := ComputeDelta(nil, c1, &SyncOptions{SkippedPaths: map[string]fs.FileMode{"x.txt": fs.ModeSymlink}})
	require.NoError(t, err)
	require.Equal(t, []NotRegularPath{{At: "x.txt", Type: fs.ModeSymlink, Files: 1, Unordered: 1}}, d.NotRegular)
	note := d.NotRegular[0].Note(`C:\Data\x.txt`)
	assert.Contains(t, note, "two copies of it, under two spellings of its root, stand")
	assert.NotContains(t, note, "never stored")
}
