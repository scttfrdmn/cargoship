package manifest

import (
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// caseVersion1982 is a version uploaded from root whose files are stored in
// one chunk, chunk, for #1982's restores. Its checksums are SHA-256, as this
// build records them.
func caseVersion1982(id, prev, root, chunk string, files ...FileEntry) *Manifest {
	for i := range files {
		files[i].S3Key = chunk
	}
	return &Manifest{Version: ManifestVersion, UploadID: id, PreviousManifestID: prev, Bucket: "b", CompressionType: "zstd",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, SourcePath: root, Chunks: []ChunkEntry{{ID: 0, S3Key: chunk}}, Files: files}
}

// sizesAt returns the sizes of the entries of m named base, under any
// spelling of the root.
func sizesAt(m *Manifest, base string) []int64 {
	var at []int64
	for _, f := range m.Files {
		if path.Base(slashed(true, f.Path)) == base {
			at = append(at, f.Size)
		}
	}
	return at
}

// restored1982 restores every file of m from chain's chunks, and returns the
// destination.
func restored1982(t *testing.T, m *Manifest, chain ...*Manifest) string {
	t.Helper()
	client := &mockS3Client{chunks: map[string][]byte{}}
	for _, v := range chain {
		if len(v.Files) > 0 {
			client.chunks[v.Chunks[0].S3Key] = buildZstdTar(t, v.Files)
		}
	}
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), paths(m.Files), dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	return dest
}

// TestMergeChain_ATombstoneUnderTheRootsOtherSpellingApplies pins #1982's
// first part. u3, of a Windows root, stores x.txt and y.txt; a
// --track-deletes sync from the root's other spelling, u5, records x.txt
// deleted as u3 stored it, which is how ComputeDelta names a deletion.
// MergeChain gave u3's paths the newest root's spelling (#1826) but keyed
// u5's tombstone as written, so the tombstone named no entry: the deleted
// x.txt stayed in the dataset, and a restore wrote it. So did a later
// version's, u6, of the same spelling as u5.
func TestMergeChain_ATombstoneUnderTheRootsOtherSpellingApplies(t *testing.T) {
	for _, c := range []struct{ name, root, other, sep string }{
		{"a drive root", "C:/Data", "c:/data", "/"},
		{"a drive root with `\\`", `C:\Data`, `c:\data`, `\`},
		{"a UNC root in slash form", "//SRV/share", "//srv/share", "/"},
		{"a UNC root with `\\`", `\\SRV\share`, `\\srv\share`, `\`},
	} {
		t.Run(c.name, func(t *testing.T) {
			u3 := caseVersion1982("u3", "", c.root, "uploads/u3/chunk",
				FileEntry{Path: c.root + c.sep + "x.txt", Size: 10}, FileEntry{Path: c.root + c.sep + "y.txt", Size: 20})
			d, err := ComputeDelta([]FileInfo{{Path: "y.txt", Size: 20, ModTime: u3.Files[1].ModTime}}, u3, &SyncOptions{TrackDeletes: true})
			require.NoError(t, err)
			require.Equal(t, []string{c.root + c.sep + "x.txt"}, d.Deleted, "the sync records x.txt deleted as u3 stores it")

			yes := true
			u5 := &Manifest{Version: ManifestVersion, UploadID: "u5", PreviousManifestID: "u3", Bucket: "b",
				SourcePath: c.other, DeletedPaths: d.Deleted, TrackDeletes: &yes}
			merged := MergeChain([]*Manifest{u5, u3})
			assert.Empty(t, sizesAt(merged, "x.txt"), "x.txt was deleted")
			assert.Equal(t, []int64{20}, sizesAt(merged, "y.txt"))
			dest := restored1982(t, merged, u5, u3)
			_, err = os.Stat(filepath.Join(dest, "x.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist, "a restore doesn't write the deleted x.txt")
			_, err = os.Stat(filepath.Join(dest, "y.txt"))
			assert.NoError(t, err)

			u6 := caseVersion1982("u6", "u5", c.other, "uploads/u6/chunk", FileEntry{Path: c.other + c.sep + "z.txt", Size: 30})
			later := MergeChain([]*Manifest{u6, u5, u3})
			assert.Empty(t, sizesAt(later, "x.txt"), "a later version of the same spelling: x.txt was deleted")
			assert.Equal(t, []int64{20}, sizesAt(later, "y.txt"))
		})
	}
}

// TestMergeChain_OfOneFileFromTwoVersionsTheNewestCopyWins pins #1982's
// second part. c1, as a v0.51.1 dataset prune compacts a chain whose root
// changed case, holds x.txt under each spelling of the root, A' and A; u3,
// of the other spelling, stores B over it, and u4, of c1's, stores y.txt.
// MergeChain respelled u3's x.txt to u4's root but none of c1's paths, whose
// root is u4's as spelled, so the merged view held B and c1's A, one place
// from two versions, in an order that varied from merge to merge, and a
// restore wrote the older A in most of them. ComputeDelta ranks them by chain
// depth (#1964), so the two disagreed. The newest copy wins every merge.
func TestMergeChain_OfOneFileFromTwoVersionsTheNewestCopyWins(t *testing.T) {
	for _, c := range []struct{ name, root, other, sep string }{
		{"a UNC root in slash form", "//SRV/share", "//srv/share", "/"},
		{"a drive root with `\\`", `C:\Data`, `c:\data`, `\`},
	} {
		t.Run(c.name, func(t *testing.T) {
			c1 := caseVersion1982("c1", "", c.root, "uploads/c1/chunk",
				FileEntry{Path: c.root + c.sep + "x.txt", Size: 4}, FileEntry{Path: c.other + c.sep + "x.txt", Size: 5})
			u3 := caseVersion1982("u3", "c1", c.other, "uploads/u3/chunk", FileEntry{Path: c.other + c.sep + "x.txt", Size: 3})
			u4 := caseVersion1982("u4", "u3", c.root, "uploads/u4/chunk", FileEntry{Path: c.root + c.sep + "y.txt", Size: 2})
			chain := []*Manifest{u4, u3, c1}
			require.Empty(t, MixedSourceRoots(chain), "one root (#1826)")
			for range 40 {
				merged := MergeChain(chain)
				require.Equal(t, []int64{3}, sizesAt(merged, "x.txt"), "B, u3's x.txt, alone")
			}
			dest := restored1982(t, MergeChain(chain), chain...)
			if fi, err := os.Stat(filepath.Join(dest, "x.txt")); assert.NoError(t, err) {
				assert.Equal(t, int64(3), fi.Size(), "the restore writes B, the newest x.txt")
			}
		})
	}
}

// compacted1982 is the coordinator's u2/u3/u4/c1 shape: u2, of root, stored
// x.txt as A0; u3, of other, stored A; u4, of root, left x.txt alone; and a
// v0.51.1 dataset prune compacted the chain into c1, of root, keying raw
// paths, so c1 holds A0 under root and A under other. Nothing c1 records
// orders the two copies. same makes A A0's bytes under the other spelling.
func compacted1982(root, other, sep string, same bool) *Manifest {
	a0 := FileEntry{Path: root + sep + "x.txt", Size: 4, Checksum: "sha-a0"}
	a := FileEntry{Path: other + sep + "x.txt", Size: 5, Checksum: "sha-a"}
	if same {
		a.Size, a.Checksum = a0.Size, a0.Checksum
	}
	return caseVersion1982("c1", "", root, "uploads/c1/chunk", a0, a)
}

// TestMergeChain_TwoCopiesOfOneFileInOneVersionAreNeverTheOlderSilently pins
// #1982 with the coordinator's constraint: of two entries of one version
// that differ only in the root's spelling, neither places first by its
// spelling, since the one under the root as recorded can be the older copy,
// A0. When their bytes differ, the merged view keeps both, so a restore
// refuses, as it does of c1 alone, and a sync's delta stores the source's
// copy again rather than call it unchanged. A version of the other spelling
// gave every path of c1 its spelling (#1826), and of the two, the first in
// c1's order, A0, was the dataset's x.txt with no word. When their bytes are
// one file's, the merged view keeps one, as a restore writes it.
func TestMergeChain_TwoCopiesOfOneFileInOneVersionAreNeverTheOlderSilently(t *testing.T) {
	for _, c := range []struct{ name, root, other, sep string }{
		{"a UNC root in slash form", "//SRV/share", "//srv/share", "/"},
		{"a drive root with `\\`", `C:\Data`, `c:\data`, `\`},
	} {
		for _, newest := range []string{c.root, c.other} {
			t.Run(c.name+", the newest version of "+newest, func(t *testing.T) {
				c1 := compacted1982(c.root, c.other, c.sep, false)
				u5 := caseVersion1982("u5", "c1", newest, "uploads/u5/chunk", FileEntry{Path: newest + c.sep + "y.txt", Size: 2})
				chain := []*Manifest{u5, c1}
				for range 40 {
					if !assert.ElementsMatch(t, []int64{4, 5}, sizesAt(MergeChain(chain), "x.txt"), "A0 and A, neither alone") {
						break
					}
				}
				merged := MergeChain(chain)
				client := &mockS3Client{chunks: map[string][]byte{
					"uploads/c1/chunk": buildZstdTar(t, c1.Files), "uploads/u5/chunk": buildZstdTar(t, u5.Files)}}
				_, err := NewSelectiveExtractor(merged, client, 0).BatchRestore(restoreCtx(t), paths(merged.Files), t.TempDir())
				assert.ErrorContains(t, err, "x.txt", "the restore refuses rather than write A0")

				for _, size := range []int64{4, 5} {
					local := []FileInfo{{Path: "x.txt", Size: size}, {Path: "y.txt", Size: 2}}
					d, err := ComputeDelta(local, merged, &SyncOptions{TrackDeletes: true})
					require.NoError(t, err)
					assert.Len(t, d.Modified, 1, "a source x.txt of %d bytes is stored again", size)
					assert.Empty(t, d.Deleted)
				}
				d, err := ComputeDelta([]FileInfo{{Path: "y.txt", Size: 2}}, merged, &SyncOptions{TrackDeletes: true})
				require.NoError(t, err)
				assert.ElementsMatch(t, []string{c.root + c.sep + "x.txt", c.other + c.sep + "x.txt"}, d.Deleted,
					"a deletion records both spellings")

				// One file's bytes under two spellings are one file: the one
				// under c1's root as recorded is kept, whichever sorts first.
				for _, root := range []string{c.root, c.other} {
					other := c.other
					if root == c.other {
						other = c.root
					}
					one := MergeChain([]*Manifest{u5, compacted1982(root, other, c.sep, true)})
					assert.Equal(t, []int64{4}, sizesAt(one, "x.txt"), "c1 of %s: one file", root)
					assert.Contains(t, paths(one.Files), root+c.sep+"x.txt", "c1 of %s: its root's spelling", root)
				}
			})
		}
	}
}
