package manifest

import (
	"context"
	"errors"
	"os"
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
// it is in, by a path that ends in its own name. It was judged by the
// compacted version's source root, and read under x//y, where nothing was
// stored.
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
		{name: "another file's name in the root's files/", edit: func(_ *Manifest, f *FileEntry) {
			f.Path, f.S3Key = "/data/src/sub/data.bin", "x/y/uploads/v9/files/sub/other.bin"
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
	markCompactedAncestors(context.Background(), l, "b", m)
	assert.Zero(t, l.requests, "nothing is listed")
	assert.False(t, m.Files[0].ancestorKey)
	require.NoError(t, m.Files[0].ancestorErr)
	const typed = "x//y/x/y/uploads/v1/files/data.bin"
	k := NewObjectKeys(m, "x//y")
	assert.Equal(t, typed, k.Key(m.Files[0].S3Key))
	require.NoError(t, k.CompactedRootErr(typed))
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
			markCompactedAncestors(context.Background(), &treeLister{}, "b", m)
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

// TestDeepVerifier_VerifyMergedFiles pins what plain verify reads of a
// version a prune before v0.52.0 compacted (#2689 review round 5): each file
// a prune merged into it, where its upload stored it, checked against its
// SHA-256, and nothing else, nor anything for a manifest with no such file.
func TestDeepVerifier_VerifyMergedFiles(t *testing.T) {
	ctx := context.Background()
	m := pruned2689()
	markCompactedAncestors(ctx, &treeLister{}, "b", m)
	c := &mockS3Client{chunks: map[string][]byte{
		"x/y/uploads/v1/files/data.bin":  []byte(body2689("/src/data.bin")),
		"x/y/uploads/v2/files/notes.txt": []byte("planted\n"),
	}}
	got := NewDeepVerifier(m, c).SetBucket("b").SetPrefix("x//y").VerifyMergedFiles(ctx)
	require.Len(t, got, 2)
	assert.Equal(t, "/src/data.bin", got[0].Path)
	assert.Equal(t, ChunkVerifyOK, got[0].Status, got[0].Detail)
	assert.Equal(t, "/src/notes.txt", got[1].Path)
	assert.Equal(t, ChunkVerifyMismatch, got[1].Status)
	assert.ElementsMatch(t, []string{"x/y/uploads/v1/files/data.bin", "x/y/uploads/v2/files/notes.txt"}, c.requestedKeys(),
		"the version's own more.txt isn't read")

	unmarked := pruned2689()
	c = &mockS3Client{}
	assert.Empty(t, NewDeepVerifier(unmarked, c).SetBucket("b").SetPrefix("x//y").VerifyMergedFiles(ctx))
	assert.Empty(t, c.requestedKeys())
}
