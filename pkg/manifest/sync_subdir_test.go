package manifest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// subdirSyncTree writes a source with a top-level file and files in nested
// directories, and returns the previous manifest the pipeline would have
// recorded for it: FileEntry.Path is the full walked path, in OS separators.
func subdirSyncTree(t *testing.T) (src string, prev *Manifest) {
	t.Helper()
	src = t.TempDir()
	prev = &Manifest{Version: ManifestVersion, UploadID: "v1", SourcePath: src}
	for _, rel := range []string{"top.txt", filepath.Join("sub", "b.txt"), filepath.Join("sub", "deeper", "c.txt")} {
		p := filepath.Join(src, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test "+rel), 0o600))
		fi, err := os.Stat(p)
		require.NoError(t, err)
		prev.Files = append(prev.Files, FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(),
			S3Key: "uploads/v1/files/" + filepath.ToSlash(rel), ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	return src, prev
}

// TestComputeDelta_SubdirectoriesMatch pins #1004. The previous manifest was
// keyed in slash form and the local scan in OS separators, so on Windows every
// file below the top level was New on every sync (a full re-upload) and, with
// --track-deletes, Deleted as well. Runs in -short, so the Windows smoke lane
// exercises it.
func TestComputeDelta_SubdirectoriesMatch(t *testing.T) {
	src, prev := subdirSyncTree(t)
	local, err := ScanLocalFiles(src)
	require.NoError(t, err)

	delta, err := ComputeDelta(local, prev, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Empty(t, delta.New, "unchanged subdirectory files must not be New")
	assert.Empty(t, delta.Modified)
	assert.Empty(t, delta.Deleted, "present subdirectory files must not be tombstoned")
	assert.Len(t, delta.Same, 3)
	assert.False(t, delta.HasChanges())
}

// TestComputeDelta_SubdirectoryChangeAndDelete: a changed nested file is
// Modified (not New), and a removed one is Deleted under its stored path.
func TestComputeDelta_SubdirectoryChangeAndDelete(t *testing.T) {
	src, prev := subdirSyncTree(t)
	changed := filepath.Join(src, "sub", "b.txt")
	require.NoError(t, os.WriteFile(changed, []byte("cargoship-test changed, longer"), 0o600))
	gone := filepath.Join(src, "sub", "deeper", "c.txt")
	require.NoError(t, os.Remove(gone))
	local, err := ScanLocalFiles(src)
	require.NoError(t, err)

	delta, err := ComputeDelta(local, prev, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Empty(t, delta.New)
	require.Len(t, delta.Modified, 1)
	assert.Equal(t, filepath.Join("sub", "b.txt"), delta.Modified[0].Path, "the delta keeps OS paths: the pipeline's include filter compares them to filepath.Rel")
	assert.Equal(t, []string{gone}, delta.Deleted)
	assert.Len(t, delta.Same, 1)
}

// TestMergeChain_SubdirectorySyncCycles drives the chain the way repeated
// --track-deletes syncs build it, and checks the effective dataset never loses
// a nested file. On Windows before #1004 it alternated between keeping and
// dropping every file below the top level.
func TestMergeChain_SubdirectorySyncCycles(t *testing.T) {
	src, v1 := subdirSyncTree(t)
	changed := filepath.Join(src, "sub", "b.txt")
	require.NoError(t, os.WriteFile(changed, []byte("cargoship-test b, version two"), 0o600))
	local, err := ScanLocalFiles(src)
	require.NoError(t, err)
	delta, err := ComputeDelta(local, v1, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)

	v2 := &Manifest{Version: ManifestVersion, UploadID: "v2", PreviousManifestID: "v1", SourcePath: src, DeletedPaths: delta.Deleted}
	for _, f := range delta.GetChangedFiles() {
		v2.Files = append(v2.Files, FileEntry{Path: filepath.Join(src, f.Path), Size: f.Size, ModTime: f.ModTime,
			S3Key: "uploads/v2/files/" + filepath.ToSlash(f.Path), ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	eff := MergeChain([]*Manifest{v2, v1})
	require.Len(t, eff.Files, 3, "the effective dataset must keep every file: %+v", eff.Files)
	for _, f := range eff.Files {
		if f.Path == changed {
			assert.Equal(t, "uploads/v2/files/sub/b.txt", f.S3Key, "the modified file comes from v2")
		}
	}

	local, err = ScanLocalFiles(src)
	require.NoError(t, err)
	delta, err = ComputeDelta(local, eff, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.False(t, delta.HasChanges(), "the third cycle sees nothing to do: %s", delta.SummaryString())
}

// TestMergeChain_ManifestNeverTombstonesWhatItStores pins the second half of
// #1004: a manifest that both stored a path and recorded it deleted (as the
// separator mismatch produced) dropped the file, because tombstones were applied
// before the manifest's own files.
func TestMergeChain_ManifestNeverTombstonesWhatItStores(t *testing.T) {
	v1 := &Manifest{UploadID: "v1", Files: []FileEntry{{Path: "/src/a", Size: 1, S3Key: "uploads/v1/files/a", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	v2 := &Manifest{UploadID: "v2", PreviousManifestID: "v1", DeletedPaths: []string{"/src/a"},
		Files: []FileEntry{{Path: "/src/a", Size: 2, S3Key: "uploads/v2/files/a", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	eff := MergeChain([]*Manifest{v2, v1})
	require.Len(t, eff.Files, 1)
	assert.Equal(t, "uploads/v2/files/a", eff.Files[0].S3Key)

	// A newer version's tombstone still removes it.
	v3 := &Manifest{UploadID: "v3", PreviousManifestID: "v2", DeletedPaths: []string{"/src/a"}}
	assert.Empty(t, MergeChain([]*Manifest{v3, v2, v1}).Files)
}

// TestSameModTime_NTFSPrecision pins the #1004 comment: NTFS stores times in
// 100 ns units, so a nanosecond mtime recorded on Linux or macOS comes back
// truncated once the tree is restored onto NTFS. Without the tolerance every
// file read as changed and sync re-uploaded the whole tree.
func TestSameModTime_NTFSPrecision(t *testing.T) {
	recorded := time.Date(2026, 3, 4, 5, 6, 7, 123456789, time.UTC)
	ntfs := recorded.Truncate(100 * time.Nanosecond)
	require.NotEqual(t, recorded, ntfs)

	assert.True(t, sameModTime(ntfs, recorded), "an NTFS-truncated time is the same time")
	assert.False(t, sameModTime(ntfs.Add(-100*time.Nanosecond), recorded), "an older copy is still a change")

	entry := FileEntry{Path: "/src/a", Size: 5, ModTime: recorded}
	assert.False(t, hasChanged(FileInfo{Path: "a", Size: 5, ModTime: ntfs}, entry, nil))
	assert.False(t, FileChanged(5, ntfs, entry), "upload --incremental applies the same rule")
	assert.True(t, FileChanged(6, ntfs, entry))
}
