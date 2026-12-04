package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestLatestForRoot_ChainHead pins #1453: sync built on the version with the
// newest CreatedAt, which comes from the writer's clock, not on the chain
// head. A clock that stepped back (an NTP correction, a Pi or NAS booting with
// a stale clock) made the next sync build on the parent: the dataset forked,
// ordinals repeated, and every change since the parent was uploaded again.
func TestLatestForRoot_ChainHead(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	root := SourceRoot{Given: "/data", Resolved: "/data"}
	version := func(id, prev string, ord, minute int) *Manifest {
		return &Manifest{UploadID: id, SourcePath: "/data", DatasetID: "v1", VersionOrdinal: ord,
			PreviousManifestID: prev, CreatedAt: at(minute)}
	}
	legacy := func(id, prev string, minute int) *Manifest {
		return &Manifest{UploadID: id, SourcePath: "/data", PreviousManifestID: prev, CreatedAt: at(minute)}
	}

	v1 := version("v1", "", 1, 0)
	v2 := version("v2", "v1", 2, -60) // the clock stepped back an hour
	v3 := version("v3", "v2", 3, -30)

	// A fork: two versions built on v2. The one with the higher ordinal is
	// the dataset's HEAD, the one restore picks.
	f3 := version("f3", "v2", 3, 10)
	f4 := version("f4", "v3", 4, -20)

	// Another dataset of the same directory, started by sync --force.
	other := &Manifest{UploadID: "w1", SourcePath: "/data", DatasetID: "w1", VersionOrdinal: 1, CreatedAt: at(120)}
	older := &Manifest{UploadID: "w0", SourcePath: "/data", DatasetID: "w0", VersionOrdinal: 9, CreatedAt: at(-600)}

	l1 := legacy("l1", "", 0)
	l2 := legacy("l2", "l1", -60)

	for _, tc := range []struct {
		name      string
		manifests []*Manifest
		want      *Manifest
	}{
		{"the child of a newer-stamped parent", []*Manifest{v1, v2}, v2},
		{"in any order", []*Manifest{v2, v1}, v2},
		{"down a chain the clock stepped back in", []*Manifest{v3, v1, v2}, v3},
		{"a fork: the highest version", []*Manifest{v1, v2, v3, f3, f4}, f4},
		{"a legacy chain with no ordinals", []*Manifest{l1, l2}, l2},
		{"the dataset written last", []*Manifest{v1, v2, other}, other},
		{"not an older dataset with a higher ordinal", []*Manifest{older, v1, v2}, v2},
		{"a single version", []*Manifest{v1}, v1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LatestForRoot(tc.manifests, root).Latest
			if assert.NotNil(t, got) {
				assert.Equal(t, tc.want.UploadID, got.UploadID)
			}
		})
	}
}
