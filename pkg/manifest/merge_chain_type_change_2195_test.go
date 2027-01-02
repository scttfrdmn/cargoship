package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// typeChangeVersion is a version of /src in a #2195 test: the files it
// stores, each at uploads/<id>/files/<path>, and the paths it tombstones.
func typeChangeVersion(id string, files []string, deleted ...string) *Manifest {
	m := &Manifest{UploadID: id, SourcePath: "/src", Prefix: "p", DeletedPaths: deleted}
	for _, f := range files {
		m.Files = append(m.Files, FileEntry{Path: "/src/" + f, S3Key: "uploads/" + id + "/files/" + f, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	return m
}

// mergedFiles returns the path of each file of the merge of chain, newest
// first, under /src, with the version that stores it.
func mergedFiles(chain ...*Manifest) map[string]string {
	got := map[string]string{}
	for _, f := range MergeChain(chain).Files {
		got[f.Path[len("/src/"):]] = f.S3Key[len("uploads/"):][:2]
	}
	return got
}

// TestMergeChain_APathThatChangedTypeHidesTheOlderEntries pins #2195. A
// sync without --track-deletes of a path that became a file where a
// directory was, or the reverse, records no tombstones, and MergeChain
// matched exact paths, so the dataset held a file at d beside files under
// d/, and a restore failed. A newer version's file at a path now hides an
// older version's entries at the paths above and below it: the place was
// a file then, or a directory. The merge of an older version's own chain is
// as it was, so a restore of it by --version is too.
func TestMergeChain_APathThatChangedTypeHidesTheOlderEntries(t *testing.T) {
	tests := []struct {
		name  string
		chain []*Manifest // newest first
		want  map[string]string
	}{
		{name: "a directory becomes a file",
			chain: []*Manifest{typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"a", "d/x", "d/y"})},
			want: map[string]string{"a": "v1", "d": "v2"}},
		{name: "a deeper directory becomes a file",
			chain: []*Manifest{typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"a", "d/e/x"})},
			want: map[string]string{"a": "v1", "d": "v2"}},
		{name: "a file becomes a directory",
			chain: []*Manifest{typeChangeVersion("v2", []string{"data/x"}),
				typeChangeVersion("v1", []string{"a", "data"})},
			want: map[string]string{"a": "v1", "data/x": "v2"}},
		{name: "a file becomes a deeper directory",
			chain: []*Manifest{typeChangeVersion("v2", []string{"data/e/x"}),
				typeChangeVersion("v1", []string{"a", "data"})},
			want: map[string]string{"a": "v1", "data/e/x": "v2"}},
		{name: "a name that only starts with the directory's is no relative",
			chain: []*Manifest{typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"d.txt", "dd/x", "d-e/y"})},
			want: map[string]string{"d": "v2", "d.txt": "v1", "dd/x": "v1", "d-e/y": "v1"}},
		{name: "and back again: the newest type wins",
			chain: []*Manifest{typeChangeVersion("v3", []string{"d/x"}), typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"d/x", "d/y"})},
			want: map[string]string{"d/x": "v3"}},
		// A newer file that a still newer version replaced or tombstoned
		// still says what the place was then: d/y wasn't in the directory
		// once d was a file, whatever came after.
		{name: "a file a newer version tombstoned still hides what it replaced",
			chain: []*Manifest{typeChangeVersion("v3", []string{"d/x"}, "/src/d"), typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"d/x", "d/y"})},
			want: map[string]string{"d/x": "v3"}},
		{name: "a tombstone of the file, and nothing since",
			chain: []*Manifest{typeChangeVersion("v3", nil, "/src/d"), typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"a", "d/x"})},
			want: map[string]string{"a": "v1"}},
		{name: "a file under a directory a newer version made a file, then a directory again",
			chain: []*Manifest{typeChangeVersion("v3", []string{"d/z"}), typeChangeVersion("v2", []string{"d"}),
				typeChangeVersion("v1", []string{"d/x"})},
			want: map[string]string{"d/z": "v3"}},
		// A tombstone says nothing about the paths around it.
		{name: "a tombstone hides only its own path",
			chain: []*Manifest{typeChangeVersion("v2", nil, "/src/d"),
				typeChangeVersion("v1", []string{"d/x", "e"})},
			want: map[string]string{"d/x": "v1", "e": "v1"}},
		// An entry that names no stored object decides nothing (#902).
		{name: "an entry never stored hides nothing",
			chain: []*Manifest{{UploadID: "v2", SourcePath: "/src", Prefix: "p", Files: []FileEntry{{Path: "/src/d"}}},
				typeChangeVersion("v1", []string{"d/x"})},
			want: map[string]string{"d/x": "v1"}},
		// Within one version the two can't both be from one scan, and a
		// merge can't tell which is right: both stay, and verify says so
		// (PathTypeCollisions).
		{name: "one version's own entries are kept",
			chain: []*Manifest{typeChangeVersion("v2", []string{"e"}), typeChangeVersion("v1", []string{"d", "d/x"})},
			want:  map[string]string{"d": "v1", "d/x": "v1", "e": "v2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergedFiles(tc.chain...))
		})
	}
}

// TestMergeChain_AHiddenEntrysChunkIsDropped: the chunks of a merge are
// those a file it keeps is in, so a chunk only a hidden entry was in isn't
// among them (#2195).
func TestMergeChain_AHiddenEntrysChunkIsDropped(t *testing.T) {
	v1 := &Manifest{UploadID: "v1", SourcePath: "/src", Prefix: "p",
		Files:  []FileEntry{{Path: "/src/d/x", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"}},
		Chunks: []ChunkEntry{{S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"}}}
	v2 := &Manifest{UploadID: "v2", SourcePath: "/src", Prefix: "p",
		Files:  []FileEntry{{Path: "/src/d", S3Key: "uploads/v2/shard-0/chunk-0.tar.zst"}},
		Chunks: []ChunkEntry{{S3Key: "uploads/v2/shard-0/chunk-0.tar.zst"}}}
	m := MergeChain([]*Manifest{v2, v1})
	if assert.Len(t, m.Chunks, 1) {
		assert.Equal(t, "uploads/v2/shard-0/chunk-0.tar.zst", m.Chunks[0].S3Key)
	}
	assert.Equal(t, int64(1), m.TotalFiles)
}

// TestPathTypeCollisions names each file of a manifest that other files
// of it are under, as one version can hold after a merge of the chain
// written before #2195 was compacted into it (verify, #2195).
func TestPathTypeCollisions(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  []PathTypeCollision
	}{
		{name: "none", files: []string{"a", "d/x", "d.txt"}},
		{name: "a file a directory's files are under", files: []string{"a", "d", "d/x", "d/y"},
			want: []PathTypeCollision{{Path: "/src/d", Under: "/src/d/x", Files: 2}}},
		{name: "deeper, and two of them", files: []string{"b", "b/c/x", "d", "d/x"},
			want: []PathTypeCollision{{Path: "/src/b", Under: "/src/b/c/x", Files: 1},
				{Path: "/src/d", Under: "/src/d/x", Files: 1}}},
		{name: "a file under a file under a file", files: []string{"d", "d/e", "d/e/x"},
			want: []PathTypeCollision{{Path: "/src/d", Under: "/src/d/e", Files: 2},
				{Path: "/src/d/e", Under: "/src/d/e/x", Files: 1}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PathTypeCollisions(typeChangeVersion("v1", tc.files)))
		})
	}
	split := typeChangeVersion("v1", []string{"d", "d/x"})
	split.Files = append(split.Files, FileEntry{Path: "/src/d/x", S3Key: "uploads/v1/files/d/x", PartIndex: 1, ObjectETag: "e", Mode: new(uint32(0o644))})
	assert.Equal(t, []PathTypeCollision{{Path: "/src/d", Under: "/src/d/x", Files: 1}}, PathTypeCollisions(split),
		"a split file's parts are one file")
	win := &Manifest{UploadID: "v1", SourcePath: `C:\src`, Files: []FileEntry{
		{Path: `C:\src\d`, S3Key: "k1", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: `C:\src\d\x`, S3Key: "k2", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	assert.Len(t, PathTypeCollisions(win), 1, "a Windows path's separators are one")
	assert.Empty(t, PathTypeCollisions(nil))
}
