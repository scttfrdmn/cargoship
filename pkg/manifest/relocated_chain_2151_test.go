package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chain2151 is a version chain, newest first, of a source at /src: V1, of
// old.txt, written under p1 with keys keyed, and V2, built on it under p2,
// of new.txt, and V3, of none, built on V2 there, when three.
func chain2151(p1, p2 string, three bool, old FileEntry, chunks ...ChunkEntry) []*Manifest {
	v1 := &Manifest{Version: ManifestVersion, UploadID: "20261209-0000000000000001", Bucket: "b", Prefix: p1,
		SourcePath: "/src", Files: []FileEntry{old}, Chunks: chunks}
	v2 := &Manifest{Version: ManifestVersion, UploadID: "20261209-0000000000000002", Bucket: "b", Prefix: p2,
		SourcePath: "/src", PreviousManifestID: v1.UploadID, SyncType: SyncTypeIncremental,
		Files: []FileEntry{{Path: "/src/new.txt", S3Key: UploadKey(p2, "20261209-0000000000000002", "files/new.txt"), Size: 1}}}
	if !three {
		return []*Manifest{v2, v1}
	}
	v3 := &Manifest{Version: ManifestVersion, UploadID: "20261209-0000000000000003", Bucket: "b", Prefix: p2,
		SourcePath: "/src", PreviousManifestID: v2.UploadID, SyncType: SyncTypeIncremental, DeletedPaths: []string{"/src/gone.txt"}}
	return []*Manifest{v3, v2, v1}
}

// TestMergeChain_ReadsEachEntryByItsOwnVersionsPrefix pins #2151 in the
// merged view. A version copied or moved from x, where it was written, to y
// records x, and its direct files' keys name x: read on its own from y, its
// keys are re-rooted there. The merged view of a version written on it at
// y took y, the newest version's prefix, and dropped x, so it resolved
// those keys under y, at y/x/uploads/<V1>/files/old.txt, where nothing was
// written, and restore and verify of the new version failed. Each entry is
// now read by its own version's prefix, as that version read on its own
// reads it, from y and from z, where the whole chain may be copied again.
// A chunked version's keys are relative, so it was never affected, and a
// chain at one prefix is read as it was.
func TestMergeChain_ReadsEachEntryByItsOwnVersionsPrefix(t *testing.T) {
	const v1 = "20261209-0000000000000001"
	direct := func(p string) FileEntry {
		return FileEntry{Path: "/src/old.txt", S3Key: UploadKey(p, v1, "files/old.txt"), Size: 1}
	}
	chunk := "uploads/" + v1 + "/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name   string
		chain  []*Manifest
		read   string
		oldKey string // where old.txt is read from read
	}{
		{name: "a direct parent copied to y", chain: chain2151("x", "y", false, direct("x")), read: "y",
			oldKey: "y/uploads/" + v1 + "/files/old.txt"},
		{name: "and the chain copied again to z", chain: chain2151("x", "y", false, direct("x")), read: "z",
			oldKey: "z/uploads/" + v1 + "/files/old.txt"},
		{name: "a third version on it", chain: chain2151("x", "y", true, direct("x")), read: "y",
			oldKey: "y/uploads/" + v1 + "/files/old.txt"},
		{name: "a parent written under a deeper prefix", chain: chain2151("a/b/x", "y", false, direct("a/b/x")), read: "y",
			oldKey: "y/uploads/" + v1 + "/files/old.txt"},
		// #2052: a direct upload before v0.52.0 to x//j stored its files
		// under x/j, the prefix cleaned.
		{name: "a parent whose files are under its prefix cleaned",
			chain: chain2151("x//j", "y", false, FileEntry{Path: "/src/old.txt", S3Key: "x/j/uploads/" + v1 + "/files/old.txt", Size: 1}),
			read:  "y", oldKey: "y/uploads/" + v1 + "/files/old.txt"},
		{name: "a chunked parent copied", read: "y", oldKey: "y/" + chunk,
			chain: chain2151("x", "y", false, FileEntry{Path: "/src/old.txt", S3Key: chunk, Size: 1}, ChunkEntry{S3Key: chunk})},
		{name: "a chain at one prefix", chain: chain2151("y", "y", false, direct("y")), read: "y",
			oldKey: "y/uploads/" + v1 + "/files/old.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff := MergeChain(tc.chain)
			require.Len(t, eff.Files, 2, "old.txt and new.txt")
			merged := NewObjectKeys(eff, tc.read)
			old := tc.chain[len(tc.chain)-1]
			key := old.Files[0].S3Key
			assert.Equal(t, NewObjectKeys(old, tc.read).Key(key), merged.Key(key), "old.txt is read as its own version reads it")
			assert.Equal(t, tc.oldKey, merged.Key(key))
			v2 := tc.chain[len(tc.chain)-2]
			assert.Equal(t, NewObjectKeys(v2, tc.read).Key(v2.Files[0].S3Key), merged.Key(v2.Files[0].S3Key), "and new.txt")
			for _, c := range old.Chunks {
				assert.Equal(t, NewObjectKeys(old, tc.read).Key(c.S3Key), merged.Key(c.S3Key), "and the chunk")
			}
		})
	}
}

// TestMergeChain_KeepsAnEntrysPrefixThroughAnotherMerge pins that the
// prefix an entry's version records survives a merged view merged again,
// as BuiltOnMisreads merges the chain under a stub of the next version.
func TestMergeChain_KeepsAnEntrysPrefixThroughAnotherMerge(t *testing.T) {
	chain := chain2151("x", "y", false, FileEntry{Path: "/src/old.txt", S3Key: "x/uploads/20261209-0000000000000001/files/old.txt", Size: 1})
	next := &Manifest{Version: ManifestVersion, UploadID: "20261209-0000000000000003", Bucket: "b", Prefix: "y", SourcePath: "/src",
		PreviousManifestID: chain[0].UploadID, DeletedPaths: []string{"/src/gone.txt"}}
	again := MergeChain([]*Manifest{next, MergeChain(chain)})
	assert.Equal(t, "y/uploads/20261209-0000000000000001/files/old.txt",
		NewObjectKeys(again, "y").Key("x/uploads/20261209-0000000000000001/files/old.txt"))
}

// TestBuiltOnMisreads pins the check sync and incremental upload make of the
// chain they build on (#2151): with each entry read by its own version's
// prefix, a chain copied to another prefix, chunked or direct, reads alike
// on its own and through a new version's merged view, so nothing is
// returned. TestMergeChain_ReadsEachEntryByItsOwnVersionsPrefix's rows,
// each, through BuiltOnMisreads.
func TestBuiltOnMisreads(t *testing.T) {
	const v1 = "20261209-0000000000000001"
	for name, chain := range map[string][]*Manifest{
		"a direct parent copied": chain2151("x", "y", false, FileEntry{Path: "/src/old.txt",
			S3Key: UploadKey("x", v1, "files/old.txt"), Size: 1}),
		"a chain of three copied": chain2151("x", "y", true, FileEntry{Path: "/src/old.txt",
			S3Key: UploadKey("x", v1, "files/old.txt"), Size: 1}),
		"a parent whose files are under its prefix cleaned": chain2151("x//j", "y", false, FileEntry{Path: "/src/old.txt",
			S3Key: "x/j/uploads/" + v1 + "/files/old.txt", Size: 1}),
		"a chain at one prefix": chain2151("y", "y", false, FileEntry{Path: "/src/old.txt",
			S3Key: UploadKey("y", v1, "files/old.txt"), Size: 1}),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, BuiltOnMisreads(chain, "y"))
			assert.Empty(t, BuiltOnMisreads(chain[1:], "y"), "the parent alone")
		})
	}
	assert.Nil(t, BuiltOnMisreads(nil, "y"))
}
