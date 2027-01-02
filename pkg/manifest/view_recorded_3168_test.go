package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// relocatedChain3168 is a dataset at y, newest first: v2, built at y, and
// v1, written under x and copied to y, which records x and keys its file
// and its chunk there (#2151).
func relocatedChain3168() []*Manifest {
	const v1, v2 = "20261209-0000000000000001", "20261209-0000000000000002"
	return []*Manifest{
		{Version: ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "y", SourcePath: "/src", PreviousManifestID: v1,
			SyncType: SyncTypeIncremental, Files: []FileEntry{{Path: "/src/new.txt",
				S3Key: UploadKey("y", v2, "files/new.txt"), Size: 1}}},
		{Version: ManifestVersion, UploadID: v1, Bucket: "b", Prefix: "x", SourcePath: "/src",
			Files: []FileEntry{
				{Path: "/src/old.txt", S3Key: UploadKey("x", v1, "files/old.txt"), Size: 1},
				{Path: "/src/packed.txt", S3Key: "x/uploads/" + v1 + "/shard-0/chunk-0.tar.zst", Size: 1}},
			Chunks: []ChunkEntry{{S3Key: "x/uploads/" + v1 + "/shard-0/chunk-0.tar.zst"}}},
	}
}

// TestFromViewJSON_ReadsARelocatedVersionsKeysUnderItsPrefix pins the #3168
// review. FromJSON refuses a key that isn't one of the manifest's prefix,
// and a merged view of a dataset whose older version was copied from
// another prefix holds that version's keys under the prefix it records
// (#2151). The view is read with its state (FromViewJSON), which records
// the prefix each entry is of, and the one check of the keys checks each
// under it: the view is read, as it was saved. Without its state, it isn't.
func TestFromViewJSON_ReadsARelocatedVersionsKeysUnderItsPrefix(t *testing.T) {
	view := MergeView(relocatedChain3168())
	data, err := view.ToCompactJSON()
	require.NoError(t, err)
	state, err := MarshalViewState(view)
	require.NoError(t, err)
	require.NotNil(t, state, "the view knows the prefix v1 records")

	got, err := FromViewJSON(data, state)
	require.NoError(t, err, "a relocated version's keys, read under the prefix it records")
	keys := NewObjectKeys(got, "y")
	assert.Equal(t, UploadKey("y", "20261209-0000000000000001", "files/old.txt"),
		keys.Key(UploadKey("x", "20261209-0000000000000001", "files/old.txt")), "read where it was copied to")

	_, err = FromJSON(data)
	require.Error(t, err, "its keys, read under the view's prefix")
	assert.True(t, floor.Refused(err), "%v", err)
}

// TestFromViewJSON_HoldsAViewToItsChain pins the #3168 review. The prefix a
// view's state records an entry in is the prefix, in its bucket, of a
// version of the view's chain, as the state lists it, and that chain is
// the view's: its newest is the view's own upload, at its prefix and
// bucket, and each version's is an upload ID at a prefix in its canonical
// spelling. A state that breaks it is refused as the state (ViewStateError),
// so no key is read under a prefix the state chose.
func TestFromViewJSON_HoldsAViewToItsChain(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		chain      func([]viewVersion) []viewVersion
	}{
		{"none", "no version of the view's chain records", func([]viewVersion) []viewVersion { return nil }},
		{"without the version the entry is recorded in", "no version of the view's chain records", func(c []viewVersion) []viewVersion { return c[:1] }},
		{"another upload's at its head", "not the view's own", func(c []viewVersion) []viewVersion {
			c[0].id = "20261209-0000000000000009"
			return c
		}},
		{"a version with no upload ID", "isn't one", func(c []viewVersion) []viewVersion {
			c[1].id = "a/b"
			return c
		}},
		{"a version at a prefix in another spelling", "isn't its canonical spelling", func(c []viewVersion) []viewVersion {
			c[1].prefix = "x/"
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := MergeView(relocatedChain3168())
			require.Len(t, view.chain, 2)
			view.chain = tc.chain(view.chain)
			data, err := view.ToCompactJSON()
			require.NoError(t, err)
			state, err := MarshalViewState(view)
			require.NoError(t, err)
			_, err = FromViewJSON(data, state)
			require.Error(t, err)
			var se *ViewStateError
			assert.ErrorAs(t, err, &se)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
