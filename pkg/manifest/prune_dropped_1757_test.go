package manifest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tracked returns a *bool of v.
func tracked(v bool) *bool { return &v }

// TestDroppedPaths names the files a pruned version holds and no kept
// version does (#1757): one a full version left out, and one a kept
// version recorded deleted. A file a kept version holds, in its own entries
// or its chain's, isn't one.
func TestDroppedPaths(t *testing.T) {
	v1 := &Manifest{UploadID: "u1", DatasetID: "u1", VersionOrdinal: 1,
		Files: []FileEntry{fileEntry("a", "d1a", 1), fileEntry("b", "d1b", 1), fileEntry("c", "d1c", 1)}}
	v2 := &Manifest{UploadID: "u2", DatasetID: "u1", VersionOrdinal: 2, // a full version without b
		Files: []FileEntry{fileEntry("a", "d2a", 2), fileEntry("c", "d2c", 2)}}
	v3 := &Manifest{UploadID: "u3", DatasetID: "u1", VersionOrdinal: 3, PreviousManifestID: "u2",
		DeletedPaths: []string{"c"}}
	v4 := &Manifest{UploadID: "u4", DatasetID: "u1", VersionOrdinal: 4, PreviousManifestID: "u3",
		Files: []FileEntry{fileEntry("e", "d4e", 4)}}
	all := []*Manifest{v1, v2, v3, v4}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4": v4})

	for _, c := range []struct {
		keep int
		want []string
	}{
		{4, nil},
		{3, []string{"b"}},      // v1 alone holds b
		{2, []string{"b", "c"}}, // and v2's c, which v3 deleted
		{1, []string{"b", "c"}}, // v4 reads a from v2
	} {
		plan, err := PlanKeepLast(context.Background(), all, c.keep, fetch)
		require.NoError(t, err)
		got, err := plan.DroppedPaths(context.Background(), fetch)
		require.NoError(t, err)
		assert.Equal(t, c.want, got, "keep-last %d", c.keep)
	}
}

// TestKeepsDeletedFiles: only a plan whose every kept version records that
// its sync doesn't track deletes promises to keep a deleted file (#1757).
func TestKeepsDeletedFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		kept []*bool
		want bool
	}{
		{"every kept version records false", []*bool{tracked(false), tracked(false)}, true},
		{"one records true", []*bool{tracked(false), tracked(true)}, false},
		{"one records nothing (before v0.52.0)", []*bool{tracked(false), nil}, false},
		{"none record anything", []*bool{nil}, false},
		{"nothing kept", nil, false},
	} {
		plan := &PrunePlan{}
		for _, td := range c.kept {
			plan.Keep = append(plan.Keep, &Manifest{TrackDeletes: td})
		}
		assert.Equal(t, c.want, plan.KeepsDeletedFiles(), c.name)
	}
}

// TestTrackDeletes_AgainstTheReleasedFixtures checks the field against
// manifests real releases wrote (tests/e2e/testdata/archives, #322): each
// reads as recording nothing, so prune only warns for it, and a manifest
// that records the field adds no format feature, so a release that doesn't
// know it still reads it (#1757). Through JSON the field keeps all three
// states.
func TestTrackDeletes_AgainstTheReleasedFixtures(t *testing.T) {
	root := filepath.Join("..", "..", "tests", "e2e", "testdata", "archives")
	var found int
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != ManifestFileNameGZ {
			return err
		}
		found++
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		m, err := FromJSONAuto(raw)
		require.NoError(t, err, path)
		assert.Nil(t, m.TrackDeletes, "%s records no track_deletes", path)
		assert.False(t, (&PrunePlan{Keep: []*Manifest{m}}).KeepsDeletedFiles(), path)

		for _, td := range []*bool{nil, tracked(false), tracked(true)} {
			c := *m
			c.TrackDeletes = td
			plain := *m
			plain.TrackDeletes = nil
			data, err := c.ToJSON()
			require.NoError(t, err)
			base, err := plain.ToJSON()
			require.NoError(t, err)
			assert.Equal(t, td != nil, strings.Contains(string(data), `"track_deletes"`), path)
			back, err := FromJSON(data)
			require.NoError(t, err, path)
			assert.Equal(t, td, back.TrackDeletes, path)
			ref, err := FromJSON(base)
			require.NoError(t, err)
			assert.Equal(t, ref.RequiredFeatures, back.RequiredFeatures, "%s: no feature a reader must know", path)
			assert.Equal(t, ref.FormatFeatures, back.FormatFeatures, path)
		}
		return nil
	}))
	require.NotZero(t, found, "the fixtures are under %s", root)
}

// TestNewBuilderFromExisting_KeepsTrackDeletes: a resumed upload's builder
// keeps what the interrupted one's manifest records (#1757), as a copy.
func TestNewBuilderFromExisting_KeepsTrackDeletes(t *testing.T) {
	src := &Manifest{UploadID: "u1", Bucket: "b", Prefix: "p", TrackDeletes: tracked(false)}
	b, err := NewBuilderFromExisting(src)
	require.NoError(t, err)
	m := b.Finalize()
	require.NotNil(t, m.TrackDeletes)
	assert.False(t, *m.TrackDeletes)
	*m.TrackDeletes = true
	assert.False(t, *src.TrackDeletes, "a copy, not an alias")

	b, err = NewBuilder("u2", "/s", "b", "p", "r")
	require.NoError(t, err)
	b.SetTrackDeletes(true)
	m = b.Finalize()
	require.NotNil(t, m.TrackDeletes)
	assert.True(t, *m.TrackDeletes)
}
