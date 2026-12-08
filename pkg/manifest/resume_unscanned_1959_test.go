package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuilderUnscanned pins #1959's record of the entries a resumed run's
// scan didn't find again: the files, and the parts of split files, the
// source no longer has.
func TestBuilderUnscanned(t *testing.T) {
	stored := func(path string, part int) FileEntry {
		return FileEntry{Path: path, PartIndex: part, Size: 10, S3Key: "uploads/u/shard-0/chunk-1.tar.zst"}
	}
	tests := []struct {
		name    string
		scan    []FileEntry
		batch   bool
		want    map[string]bool
		wantNil bool
	}{
		{name: "every file found again", scan: []FileEntry{{Path: "a"}, {Path: "b"}, {Path: "big", PartIndex: 0},
			{Path: "big", PartIndex: 1}}, wantNil: true},
		{name: "every file found again, in a batch", batch: true, scan: []FileEntry{{Path: "a"}, {Path: "b"},
			{Path: "big", PartIndex: 0}, {Path: "big", PartIndex: 1}}, wantNil: true},
		{name: "a file deleted", scan: []FileEntry{{Path: "b"}, {Path: "big", PartIndex: 0}, {Path: "big", PartIndex: 1}},
			want: map[string]bool{"a#0": true}},
		{name: "a file deleted, in a batch", batch: true, scan: []FileEntry{{Path: "b"}, {Path: "big", PartIndex: 0},
			{Path: "big", PartIndex: 1}}, want: map[string]bool{"a#0": true}},
		{name: "a split file that lost a part", scan: []FileEntry{{Path: "a"}, {Path: "b"}, {Path: "big", PartIndex: 0}},
			want: map[string]bool{"big#1": true}},
		{name: "a new file isn't one", scan: []FileEntry{{Path: "a"}, {Path: "b"}, {Path: "big", PartIndex: 0},
			{Path: "big", PartIndex: 1}, {Path: "new"}}, wantNil: true},
		{name: "nothing found", want: map[string]bool{"a#0": true, "b#0": true, "big#0": true, "big#1": true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilderFromExisting(&Manifest{UploadID: "u",
				Files: []FileEntry{stored("a", 0), stored("b", 0), stored("big", 0), stored("big", 1),
					{Path: "never", Size: 10}}}) // never stored: not preloaded
			require.NoError(t, err)
			if tc.batch {
				b.AddFileBatch(tc.scan)
			} else {
				for _, e := range tc.scan {
					b.AddFile(e)
				}
			}
			got := b.Unscanned()
			if tc.wantNil {
				assert.Nil(t, got)
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("a builder that preloaded nothing", func(t *testing.T) {
		b, err := NewBuilder("u", "/src", "bucket", "prefix", "us-east-1")
		require.NoError(t, err)
		b.AddFile(FileEntry{Path: "a"})
		assert.Nil(t, b.Unscanned())
	})
}

// TestManifestWithoutEntries pins #1959's drop of the entries a resume's
// scan didn't find again.
func TestManifestWithoutEntries(t *testing.T) {
	m := &Manifest{TotalFiles: 3, TotalBytes: 60, Files: []FileEntry{
		{Path: "a", Size: 10}, {Path: "big", PartIndex: 0, Size: 20}, {Path: "big", PartIndex: 1, Size: 30}}}

	t.Run("none to drop", func(t *testing.T) {
		for _, keys := range []map[string]bool{nil, {"other#0": true}} {
			got, dropped := m.WithoutEntries(keys)
			assert.Same(t, m, got)
			assert.Nil(t, dropped)
		}
	})
	t.Run("an entry and a part", func(t *testing.T) {
		got, dropped := m.WithoutEntries(map[string]bool{"a#0": true, "big#1": true})
		assert.Equal(t, []FileEntry{{Path: "big", PartIndex: 0, Size: 20}}, got.Files)
		assert.Equal(t, int64(1), got.TotalFiles)
		assert.Equal(t, int64(20), got.TotalBytes)
		assert.Equal(t, []FileEntry{{Path: "a", Size: 10}, {Path: "big", PartIndex: 1, Size: 30}}, dropped)
		assert.Len(t, m.Files, 3, "m is unchanged")
		assert.Equal(t, int64(3), m.TotalFiles)
		assert.Equal(t, int64(60), m.TotalBytes)
	})
}

// TestManifestWithTombstones pins #1959's record of a dropped file as
// deleted, only in a version a sync that tracks deletes builds on another.
func TestManifestWithTombstones(t *testing.T) {
	dropped := []FileEntry{{Path: "gone"}, {Path: "big", PartIndex: 1}, {Path: "twice", PartIndex: 0},
		{Path: "twice", PartIndex: 1}, {Path: "old"}}
	version := func(track *bool, prev string) *Manifest {
		return &Manifest{PreviousManifestID: prev, TrackDeletes: track, DeletedPaths: []string{"old"},
			Files: []FileEntry{{Path: "kept"}, {Path: "big", PartIndex: 0}}}
	}
	tests := []struct {
		name string
		m    *Manifest
		want []string // nil: m itself
	}{
		{"a sync that tracks deletes", version(new(true), "p"), []string{"old", "gone", "twice"}},
		{"a sync that doesn't", version(new(false), "p"), nil},
		{"an upload --incremental, which records none", version(nil, "p"), nil},
		{"a full version", version(new(true), ""), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.m.WithTombstones(dropped)
			if tc.want == nil {
				assert.Same(t, tc.m, got)
				return
			}
			assert.Equal(t, tc.want, got.DeletedPaths)
			assert.Equal(t, []string{"old"}, tc.m.DeletedPaths, "m is unchanged")
		})
	}
	t.Run("nothing to add", func(t *testing.T) {
		m := version(new(true), "p")
		assert.Same(t, m, m.WithTombstones(nil))
		assert.Same(t, m, m.WithTombstones([]FileEntry{{Path: "old"}, {Path: "big", PartIndex: 1}}))
	})
}
