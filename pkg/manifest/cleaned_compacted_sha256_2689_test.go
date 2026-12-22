package manifest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompactedAncestorKey_BindsAFileByItsSHA256 pins #2689 review round 5.
// No listing tells every dataset whose files a manifest planted under x//y
// can name in x/y's uploads/ tree: one synced to x/./y keeps its manifests
// there, and an upload that hasn't saved its first manifest has none. So
// what binds such a file is the SHA-256 its entry records, which every
// reader checks: an entry with none, or with no SHA-256's, isn't read
// there.
//
// And, review round 5, 3: a file of a version synced from another source
// path than the compacted version's is one, judged by the files/ directory
// it is in. It was judged by the compacted version's source root, and read
// under x//y, where nothing was stored. Review round 7: by a clean path
// there, whatever file's: a --enable-dedup duplicate of a direct upload
// from v0.31.0 to v0.50.x records the key of the file whose content it has,
// in files/ or, from v0.31.0 to v0.43.x, in the root itself, where only a
// duplicate is read by another file's key.
func TestCompactedAncestorKey_BindsAFileByItsSHA256(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(m *Manifest, f *FileEntry)
		want string // the upload whose root it is in; "" for none
	}{
		{name: "a SHA-256", want: "v1"},
		{name: "no checksum", edit: func(_ *Manifest, f *FileEntry) { f.Checksum = "" }},
		{name: "a checksum too short", edit: func(_ *Manifest, f *FileEntry) { f.Checksum = f.Checksum[:40] }},
		{name: "a checksum that isn't hex", edit: func(_ *Manifest, f *FileEntry) { f.Checksum = strings.Repeat("z", 64) }},
		{name: "another algorithm", edit: func(m *Manifest, _ *FileEntry) { m.ChecksumAlgorithm = "md5" }},
		{name: "no algorithm", edit: func(m *Manifest, _ *FileEntry) { m.ChecksumAlgorithm = "" }},
		{name: "a version synced from another source path", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/files/sub/data.bin"
		}, want: "v9"},
		{name: "a version synced from a Windows source path", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = `C:\data\sub\data.bin`, "x/y/uploads/v9/files/sub/data.bin"
		}, want: "v9"},
		{name: "another file's object in the root's files/", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/files/sub/other.bin"
		}, want: "v9"},
		{name: "a duplicate's, another file's object in a root of v0.31.0 to v0.43.x", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key, f.IsDuplicate = "/src/copy.bin", "x/y/uploads/v9/sub/data.bin", true
		}, want: "v9"},
		{name: "another file's object in a root of v0.31.0 to v0.43.x, not a duplicate", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/src/copy.bin", "x/y/uploads/v9/sub/data.bin"
		}},
		{name: "a duplicate's, a dot segment in a root of v0.31.0 to v0.43.x", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key, f.IsDuplicate = "/src/copy.bin", "x/y/uploads/v9/./data.bin", true
		}},
		{name: "a dot segment in the root's files/", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/files/sub/./data.bin"
		}},
		{name: "an empty segment in the root's files/", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/files/sub//data.bin"
		}},
		{name: "another source path, outside files/", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/sub/data.bin"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			if tc.edit != nil {
				tc.edit(m, &m.Files[0])
			}
			id, ok := compactedAncestorKey(m, &m.Files[0])
			assert.Equal(t, tc.want, id)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

// TestMarkCompactedAncestors_ListsNothingForAFileWithNoSHA256 pins #2689
// review round 5: an entry that records no SHA-256 isn't read where a
// merged upload stored its file, whatever a listing would find, so nothing
// is listed for it, and a listing that would fail refuses no read of it. It
// is read under the prefix as typed, as every other key of its manifest.
func TestMarkCompactedAncestors_ListsNothingForAFileWithNoSHA256(t *testing.T) {
	m := compacted2689()
	m.Files[0].Checksum = ""
	l := &treeLister{err: errors.New("AccessDenied")}
	markCompactedAncestors(context.Background(), l, "b", m.Prefix, m)
	assert.Zero(t, l.requests, "nothing is listed")
	assert.False(t, m.Files[0].ancestorKey)
	require.NoError(t, m.Files[0].ancestorErr)
	const typed = "x//y/x/y/uploads/v1/files/data.bin"
	k := NewObjectKeys(m, "x//y")
	assert.Equal(t, typed, k.Key(m.Files[0].S3Key))
	require.NoError(t, k.CompactedRootErr(typed))
}

// TestSelectiveExtractor_RestoresAMergedDuplicateFromTheObjectItShares pins
// #2689 review round 7. A direct upload from v0.31.0 to v0.50.x with
// --enable-dedup stored a file whose content another file has once, and
// recorded the duplicate with that file's key. A prune before v0.52.0 merged
// both into the version it compacted. The duplicate wasn't read where its
// upload stored the object, as its key doesn't end in its own name: restore
// read it under x//y, where nothing was stored. It is restored from the
// object it shares now, with its SHA-256 checked, with verification off too,
// in the files/ layout and in the root of v0.31.0 to v0.43.x.
func TestSelectiveExtractor_RestoresAMergedDuplicateFromTheObjectItShares(t *testing.T) {
	for _, key := range []string{"x/y/uploads/v1/files/data.bin", "x/y/uploads/v1/data.bin"} {
		for _, verify := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, verify %v", key, verify), func(t *testing.T) {
				m := compacted2689()
				m.Files[0].S3Key = key
				dup := fileOf2689("/src/data.bin", key)
				dup.Path, dup.IsDuplicate, dup.DuplicateOfHash = "/src/copy.bin", true, dup.Checksum
				m.Files = append(m.Files, dup)
				markCompactedAncestors(context.Background(), &treeLister{}, "b", m.Prefix, m)
				require.True(t, m.Files[2].ancestorKey, "the duplicate is read where its upload stored the object")

				body := body2689("/src/data.bin")
				c := &mockS3Client{chunks: map[string][]byte{key: []byte(body)}}
				dest := t.TempDir()
				stats, err := NewSelectiveExtractor(m, c, 0).SetVerify(verify).BatchRestore(context.Background(),
					[]string{"/src/data.bin", "/src/copy.bin"}, dest)
				require.NoError(t, err)
				require.EqualValues(t, 2, stats.Restored, "%v", stats.Errors)
				for _, name := range []string{"data.bin", "copy.bin"} {
					got, rerr := os.ReadFile(filepath.Join(dest, name))
					require.NoError(t, rerr)
					assert.Equal(t, body, string(got), name)
				}

				c.chunks[key] = []byte(strings.Repeat("p", len(body)))
				dest = t.TempDir()
				stats, err = NewSelectiveExtractor(m, c, 0).SetVerify(verify).BatchRestore(context.Background(),
					[]string{"/src/copy.bin"}, dest)
				require.NoError(t, err)
				assert.EqualValues(t, 0, stats.Restored, "the duplicate is checked against its SHA-256")
			})
		}
	}
}

// TestSelectiveExtractor_ReadsAKeyAnUnboundEntrySharesAsTyped pins #2689
// review round 8. ObjectKeys resolves a key, not an entry, so once a merged
// file's key was read where its upload stored it, every entry that recorded
// it was. A manifest planted with a merged entry, A, which records any 64
// hex digits for a checksum, and an entry with no checksum, B, at the same
// key had a restore of B read the other dataset's object unchecked, with
// verification on or off. Such a key is read as typed for both now, where
// nothing was stored, and neither counts as merged. A chunk recording the
// key, as a chained version's can, does the same. Alone, A is read there.
func TestSelectiveExtractor_ReadsAKeyAnUnboundEntrySharesAsTyped(t *testing.T) {
	const merged, typed = "x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin"
	plant := func() *Manifest {
		m := compacted2689()
		m.Files[0].Checksum = strings.Repeat("0", 64)
		b := fileOf2689("/src/b.bin", merged)
		b.Checksum = ""
		m.Files = append(m.Files, b)
		markCompactedAncestors(context.Background(), &treeLister{}, "b", m.Prefix, m)
		require.True(t, m.Files[0].ancestorKey)
		require.False(t, m.Files[2].ancestorKey)
		return m
	}
	for _, verify := range []bool{true, false} {
		t.Run(fmt.Sprintf("verify %v", verify), func(t *testing.T) {
			m := plant()
			assert.Equal(t, typed, NewObjectKeys(m, "x//y").Key(merged))
			assert.Zero(t, MergedFileCount(m))
			c := &mockS3Client{chunks: map[string][]byte{merged: []byte(body2689("/src/data.bin"))}}
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, c, 0).SetVerify(verify).BatchRestore(context.Background(),
				[]string{"/src/b.bin", "/src/data.bin"}, dest)
			require.NoError(t, err)
			assert.EqualValues(t, 0, stats.Restored)
			assert.NotContains(t, c.requestedKeys(), merged, "the other dataset's object was read")
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries)
		})
	}

	t.Run("a chunk at the key", func(t *testing.T) {
		m := compacted2689()
		markCompactedAncestors(context.Background(), &treeLister{}, "b", m.Prefix, m)
		require.True(t, m.Files[0].ancestorKey)
		assert.Equal(t, merged, NewObjectKeys(m, "x//y").Key(merged), "alone, it is read where its upload stored it")
		assert.Equal(t, 1, MergedFileCount(m))
		m.Chunks = append(m.Chunks, ChunkEntry{S3Key: merged})
		assert.Equal(t, typed, NewObjectKeys(m, "x//y").Key(merged))
		assert.Zero(t, MergedFileCount(m))
	})
}

// TestSelectiveExtractor_ChecksAMergedFileWithVerificationOff pins #2689
// review round 5 for restore, and every reader that restores through it:
// browse, download, restore jobs download and shell's get, cat and head. A
// file a prune merged into the version, read where its upload stored it,
// is checked against its SHA-256 with verification off too, and one that
// doesn't match is never written: it stays in a temporary file until it is
// checked, and that is removed. --no-verify wrote whatever was stored
// there. The version's own file, under #2088 review H1's binding, is
// written as stored with verification off, as before.
func TestSelectiveExtractor_ChecksAMergedFileWithVerificationOff(t *testing.T) {
	const merged, own = "x/y/uploads/v1/files/data.bin", "x/y/uploads/v2/files/notes.txt"
	planted := strings.Repeat("p", len(body2689("/src/data.bin"))) // its length, so only its hash tells
	for _, tc := range []struct {
		name    string
		path    string
		stored  string
		verify  bool
		written bool
	}{
		{name: "its bytes, verification off", path: "/src/data.bin", stored: body2689("/src/data.bin"), written: true},
		{name: "other bytes", path: "/src/data.bin", stored: planted, verify: true},
		{name: "other bytes, verification off", path: "/src/data.bin", stored: planted},
		{name: "the version's own file, other bytes, verification off", path: "/src/notes.txt", stored: planted,
			written: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			markCompactedAncestors(context.Background(), &treeLister{}, "b", m.Prefix, m)
			require.True(t, m.Files[0].ancestorKey)
			c := &mockS3Client{chunks: map[string][]byte{merged: []byte(tc.stored), own: []byte(tc.stored)}}
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, c, 0).SetVerify(tc.verify).BatchRestore(context.Background(),
				[]string{tc.path}, dest)
			require.NoError(t, err)
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			if tc.written {
				assert.EqualValues(t, 1, stats.Restored, "%v", stats.Errors)
				got, rerr := os.ReadFile(dest + "/" + strings.TrimPrefix(tc.path, "/src/"))
				require.NoError(t, rerr)
				assert.Equal(t, tc.stored, string(got))
				return
			}
			assert.EqualValues(t, 0, stats.Restored)
			assert.EqualValues(t, 1, stats.Failed)
			assert.Empty(t, entries, "nothing is left at the destination, nor a temporary file")
			require.Len(t, stats.Errors, 1)
			for _, want := range []string{"checksum mismatch for /src/data.bin: s3://b/" + merged,
				"doesn't match the SHA-256 the version records", "with --no-verify too"} {
				assert.Contains(t, stats.Errors[0], want)
			}
		})
	}
}

// TestMergedFileCount pins the count verify without --deep gives of the
// files a prune before v0.52.0 merged into a version from other uploads
// (#2689 review round 6): those its read marked, and none of a version
// unmarked. The chain's merged view keeps the marks (MergeChain), as
// TestVerify_ChecksTheMergedFilesOfAChainOnlyWithDeep shows through verify.
func TestMergedFileCount(t *testing.T) {
	ctx := context.Background()
	m := pruned2689()
	markCompactedAncestors(ctx, &treeLister{}, "b", m.Prefix, m)
	assert.Equal(t, 2, MergedFileCount(m))
	assert.Zero(t, MergedFileCount(pruned2689()))
}
