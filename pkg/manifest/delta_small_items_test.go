package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHasChanges_CountsDeletions pins #1018: a --track-deletes cycle whose only
// change is a deletion has something to record.
func TestHasChanges_CountsDeletions(t *testing.T) {
	assert.False(t, (&DeltaResult{}).HasChanges())
	assert.True(t, (&DeltaResult{Deleted: []string{"/src/gone"}}).HasChanges())
	assert.True(t, (&DeltaResult{New: []FileInfo{{Path: "a"}}}).HasChanges())
	assert.Equal(t, 0, (&DeltaResult{Deleted: []string{"/src/gone"}}).TotalChanges(), "TotalChanges still counts files to upload")
}

// TestMergeChain_KeepsEverySplitPart pins the #1018 note: MergeChain keyed files
// by path alone, so the parts of a split file collapsed to one. The newest
// version that stores a path supplies all of its parts, and none from older
// versions.
func TestMergeChain_KeepsEverySplitPart(t *testing.T) {
	part := func(key string, i int) FileEntry {
		return FileEntry{Path: "/src/big", Size: 10, PartIndex: i, TotalParts: 3, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	v1 := &Manifest{UploadID: "v1", Files: []FileEntry{part("k1a", 0), part("k1b", 1), part("k1c", 2), {Path: "/src/x", Size: 1, S3Key: "k1x", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	v2 := &Manifest{UploadID: "v2", PreviousManifestID: "v1", Files: []FileEntry{part("k2a", 0), part("k2b", 1)}}

	eff := MergeChain([]*Manifest{v1})
	require.Len(t, eff.Files, 4, "a single manifest is returned as is")

	eff = MergeChain([]*Manifest{v2, v1})
	var keys []string
	for _, f := range eff.Files {
		if f.Path == "/src/big" {
			keys = append(keys, f.S3Key)
		}
	}
	assert.Equal(t, []string{"k2a", "k2b"}, keys, "the newest version's parts, in part order, and no older part")
	assert.Equal(t, int64(3), eff.TotalFiles)
	assert.Equal(t, int64(21), eff.TotalBytes)

	v3 := &Manifest{UploadID: "v3", PreviousManifestID: "v2", Files: []FileEntry{{Path: "/src/y", Size: 1, S3Key: "k3y", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	eff = MergeChain([]*Manifest{v3, v2, v1})
	assert.Len(t, eff.Files, 4, "an unchanged split file keeps all its parts: k2a, k2b, x, y")
}
