package manifest

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// destIgnoresCase probes dir for case-insensitivity the way a user sees it.
func destIgnoresCase(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "cargoship-case-probe-Aa")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	defer func() { _ = os.Remove(probe) }()
	_, err := os.Stat(filepath.Join(dir, "cargoship-case-probe-aa"))
	return err == nil
}

// caseRenameChain is the merged view of two versions: v1 stored Readme.md, and
// v2, synced after a case-only rename without --track-deletes, stored
// README.md. Both are in the effective set; on a case-insensitive destination
// they are one file.
func caseRenameChain(t *testing.T) (*Manifest, *mockS3Client) {
	t.Helper()
	k1, k2 := "uploads/v1/shard-0/chunk-0.tar.zst", "uploads/v2/shard-0/chunk-0.tar.zst"
	v1 := &Manifest{Version: ManifestVersion, UploadID: "v1", Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: k1}},
		Files:  []FileEntry{{Path: "/src/Readme.md", Size: 128, S3Key: k1, ChunkID: 0, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	v2 := &Manifest{Version: ManifestVersion, UploadID: "v2", PreviousManifestID: "v1", Bucket: "b",
		CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: k2}},
		Files:  []FileEntry{{Path: "/src/README.md", Size: 128, S3Key: k2, ChunkID: 0, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	client := &mockS3Client{chunks: map[string][]byte{
		k1: buildZstdTar(t, v1.Files),
		k2: buildZstdTar(t, v2.Files),
	}}
	return MergeChain([]*Manifest{v2, v1}), client
}

// TestBatchRestore_CaseOnlyRenameAcrossVersions pins #1043: a file renamed by
// case only between versions (Readme.md, then README.md) left both names in
// the effective dataset, and on a case-insensitive destination #912's check
// refused the whole restore. Names from DIFFERENT versions that land on one
// path are now resolved newest-wins, as the merge resolves one path; only
// names from the SAME version are a collision.
func TestBatchRestore_CaseOnlyRenameAcrossVersions(t *testing.T) {
	eff, client := caseRenameChain(t)
	var targets []string
	for _, f := range eff.Files {
		targets = append(targets, f.Path)
	}
	dest := t.TempDir()
	insensitive := destIgnoresCase(t, dest)
	// #1433: the newer name wins only when asked for (TestBatchRestore_CaseOnlyPairIsRefusedByDefault).
	stats, err := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).BatchRestore(restoreCtx(t), targets, dest)
	require.NoError(t, err, "a case-only rename across versions must not block the restore")
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !insensitive {
		assert.Equal(t, int64(2), stats.Restored, "a case-sensitive destination keeps both names")
		return
	}
	assert.Equal(t, int64(1), stats.Restored)
	assert.Equal(t, []string{"README.md"}, names, "the newest version's name wins")
}

// TestBatchRestore_CaseOnlyRenameReportsSuperseded: the older name is counted,
// not silently dropped.
func TestBatchRestore_CaseOnlyRenameReportsSuperseded(t *testing.T) {
	eff, client := caseRenameChain(t)
	dest := t.TempDir()
	if !destIgnoresCase(t, dest) {
		t.Skip("the destination filesystem is case-sensitive")
	}
	stats, err := NewSelectiveExtractor(eff, client, 0).SetNewestNameWins(true).
		BatchRestore(restoreCtx(t), []string{"/src/Readme.md", "/src/README.md"}, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Superseded)
	assert.Equal(t, int64(1), stats.Restored)
	require.Len(t, stats.SupersededPaths, 1)
	assert.Contains(t, stats.SupersededPaths[0], "/src/Readme.md", "the superseded name is named")
	assert.Contains(t, stats.SupersededPaths[0], "/src/README.md", "and so is the name that replaced it")
}

// TestBatchRestore_CaseOnlyPairIsRefusedByDefault pins #1433: two names from
// different versions that differ only in case were taken for a rename, the
// older was "superseded", and the restore exited 0. Without --track-deletes a
// rename can't be told from two files (Readme.md kept, README.md added on a
// case-sensitive source), and with it a real rename leaves a tombstone, so a
// pair that survives is two files. Either way one file was not restored. The
// restore is now refused before anything is written, naming the pair, unless
// the caller asks for the newest name (SetNewestNameWins, --newest-name-wins).
func TestBatchRestore_CaseOnlyPairIsRefusedByDefault(t *testing.T) {
	eff, client := caseRenameChain(t)
	dest := t.TempDir()
	if !destIgnoresCase(t, dest) {
		t.Skip("the destination filesystem is case-sensitive")
	}
	_, err := NewSelectiveExtractor(eff, client, 0).BatchRestore(restoreCtx(t), []string{"/src/Readme.md", "/src/README.md"}, dest)
	require.Error(t, err, "a restore that leaves a file out exited 0")
	assert.ErrorIs(t, err, ErrSupersededNames)
	assert.Contains(t, err.Error(), "/src/Readme.md")
	assert.Contains(t, err.Error(), "/src/README.md")
	assert.Contains(t, err.Error(), "a rename")
	assert.Contains(t, err.Error(), "two files")
	assert.Contains(t, err.Error(), "--newest-name-wins")
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing may be written before the refusal")
}

// TestCheckOutputCollisions_SameVersionStillRefused: two names from one
// version are two files on the source, and still refused (#912).
func TestCheckOutputCollisions_SameVersionStillRefused(t *testing.T) {
	m := &Manifest{UploadID: "v1", SourcePath: "/src", Files: []FileEntry{
		{Path: "/src/Readme.md", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
		{Path: "/src/README.md", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
	}}
	eff := MergeChain([]*Manifest{{UploadID: "v2", PreviousManifestID: "v1", SourcePath: "/src"}, m})
	require.Len(t, eff.Files, 2)
	se := NewSelectiveExtractor(eff, nil, 0)
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	if fold, _ := caseInsensitive(root, io.Discard); !fold {
		t.Skip("the destination filesystem is case-sensitive")
	}
	_, _, err = se.checkOutputCollisions(root, dest, []*FileEntry{&eff.Files[0], &eff.Files[1]})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "collision")
}
