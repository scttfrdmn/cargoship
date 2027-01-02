package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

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
// its writer doesn't track deletes promises to keep a deleted file (#1757).
// #3170: every version records it; an upload records false.
func TestKeepsDeletedFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		kept []bool
		want bool
	}{
		{"every kept version records false", []bool{false, false}, true},
		{"one records true", []bool{false, true}, false},
		{"nothing kept", nil, false},
	} {
		plan := &PrunePlan{}
		for _, td := range c.kept {
			plan.Keep = append(plan.Keep, &Manifest{TrackDeletes: td})
		}
		assert.Equal(t, c.want, plan.KeepsDeletedFiles(), c.name)
	}
}

// TestTrackDeletes_AgainstTheReleasedFixtures: no manifest a real release
// wrote (tests/e2e/testdata/archives, #322) reaches prune: each is refused
// at the format floor (#3166), with the one message, so none is judged as
// recording no track_deletes.
func TestTrackDeletes_AgainstTheReleasedFixtures(t *testing.T) {
	for path, raw := range releasedManifests(t) {
		t.Run(path, func(t *testing.T) {
			m, err := FromJSONAuto(raw)
			assert.Nil(t, m)
			requireFloorRefusal(t, err, floor.ManifestRefusal("manifest").Error())
		})
	}
}

// TestTrackDeletes_ThroughJSON: through JSON the field keeps both states,
// and is written in each, false too (#3170), and a manifest that records it
// adds no format feature, so a release that doesn't know it still reads it
// (#1757).
func TestTrackDeletes_ThroughJSON(t *testing.T) {
	m := floorManifest(false)
	assert.False(t, m.TrackDeletes)
	assert.True(t, (&PrunePlan{Keep: []*Manifest{m}}).KeepsDeletedFiles(), "a version that records false")
	base, err := m.ToJSON()
	require.NoError(t, err)
	ref, err := FromJSON(base)
	require.NoError(t, err)
	for _, td := range []bool{false, true} {
		c := *m
		c.TrackDeletes = td
		data, err := c.ToJSON()
		require.NoError(t, err)
		assert.Contains(t, string(data), `"track_deletes"`)
		back, err := FromJSON(data)
		require.NoError(t, err)
		assert.Equal(t, td, back.TrackDeletes)
		assert.Equal(t, ref.RequiredFeatures, back.RequiredFeatures, "no feature a reader must know")
		assert.Equal(t, ref.FormatFeatures, back.FormatFeatures)
	}
}

// TestNewBuilderFromExisting_KeepsTrackDeletes: a resumed upload's builder
// keeps what the interrupted one's manifest records (#1757).
func TestNewBuilderFromExisting_KeepsTrackDeletes(t *testing.T) {
	for _, td := range []bool{false, true} {
		src := &Manifest{UploadID: "u1", Bucket: "b", Prefix: "p", TrackDeletes: td}
		b, err := NewBuilderFromExisting(src)
		require.NoError(t, err)
		assert.Equal(t, td, b.Finalize().TrackDeletes)
	}

	b, err := NewBuilder("u2", "/s", "b", "p", "r")
	require.NoError(t, err)
	b.SetTrackDeletes(true)
	assert.True(t, b.Finalize().TrackDeletes)
}
