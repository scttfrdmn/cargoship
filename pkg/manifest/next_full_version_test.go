package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNextFullVersion pins #1454: a full version written on purpose (sync
// --force, or a fleet agent whose manifest cache expired) started a new
// dataset, so the dataset's history split in two and `restore --dataset-id`
// no longer reached the newest data. It now continues the dataset of the
// version it replaces, as an unchained version numbered after the dataset's
// highest, so it is HEAD.
func TestNextFullVersion(t *testing.T) {
	ctx := context.Background()
	v := func(id, prev, ds string, ord int) *Manifest {
		return &Manifest{UploadID: id, PreviousManifestID: prev, DatasetID: ds, VersionOrdinal: ord}
	}
	u3 := v("u3", "u2", "ds", 3)
	// A fork: branch b reached v5 while u3, written last, is v3.
	b5 := v("b5", "b4", "ds", 5)
	other9 := v("o9", "o8", "other", 9)
	legacyRoot := v("l1", "", "", 0)
	legacyHead := v("l2", "l1", "", 0)

	tests := []struct {
		name    string
		latest  *Manifest
		all     []*Manifest
		wantID  string
		wantOrd int
		wantOK  bool
	}{
		{name: "nothing stored starts a dataset", latest: nil, wantOrd: 1},
		{name: "a recorded dataset continues", latest: u3, wantID: "ds", wantOrd: 4, wantOK: true},
		{name: "after the highest version of a forked dataset", latest: u3, all: []*Manifest{u3, b5, other9},
			wantID: "ds", wantOrd: 6, wantOK: true},
		{name: "a legacy version with no ordinal counts as version 1", latest: legacyRoot, wantID: "l1", wantOrd: 2, wantOK: true},
		{name: "a legacy chain is walked to its root", latest: legacyHead, all: []*Manifest{legacyRoot, legacyHead},
			wantID: "l1", wantOrd: 2, wantOK: true},
		{name: "a legacy chain that can't be walked starts a dataset", latest: legacyHead, wantOrd: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, ord, ok := NextFullVersion(ctx, tc.latest, tc.all)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantOrd, ord)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}

// TestOnlyHead pins #1890's review round 4 (I1): `sync --force` recorded
// the HEAD it replaced, the dataset's highest version, though in a forked
// dataset that may be another writer's tip, and `dataset prune` then took
// the full version to continue that writer's line. It records the HEAD only
// when that is the dataset's only head, as prune links versions.
func TestOnlyHead(t *testing.T) {
	ctx := context.Background()
	v := func(id, prev, ds string, ord int) *Manifest {
		return &Manifest{UploadID: id, PreviousManifestID: prev, DatasetID: ds, VersionOrdinal: ord}
	}
	u1, u2, u3 := v("u1", "", "ds", 1), v("u2", "u1", "ds", 2), v("u3", "u2", "ds", 3)
	b3 := v("b3", "u1", "ds", 3) // a fork off u1
	f3 := v("f3", "", "ds", 3)   // a full version, since v0.52.0, that records u2
	f3.TrackDeletes, f3.ReplacesManifestID = tracked(true), "u2"
	n3 := v("n3", "", "ds", 3) // one that records none
	n3.TrackDeletes = tracked(true)
	l3 := v("l3", "", "ds", 3) // one written before v0.52.0, above one line
	o1, o2, o2b := v("o1", "", "other", 1), v("o2", "o1", "other", 2), v("o2b", "o1", "other", 2)
	legacyRoot, legacyHead := v("l1", "", "", 0), v("l2", "l1", "", 0)

	tests := []struct {
		name   string
		latest *Manifest
		all    []*Manifest
		want   bool
	}{
		{"nothing stored", nil, nil, false},
		{"the tip of one line", u3, []*Manifest{u1, u2, u3}, true},
		{"the only version", u1, []*Manifest{u1}, true},
		{"one of two forks", b3, []*Manifest{u1, u2, b3}, false},
		{"a version another builds on", u2, []*Manifest{u1, u2, u3}, false},
		{"another dataset's fork is no fork of this one", u3, []*Manifest{u1, u2, u3, o1, o2, o2b}, true},
		{"a full version that records the version it continues", f3, []*Manifest{u1, u2, f3}, true},
		{"a full version written before v0.52.0, above one line", l3, []*Manifest{u1, u2, l3}, true},
		{"a full version since v0.52.0 that records none", n3, []*Manifest{u1, u2, n3}, false},
		{"a version whose parent is gone", u3, []*Manifest{u1, u3}, false},
		{"a legacy chain walked to its root", legacyHead, []*Manifest{legacyRoot, legacyHead}, true},
		{"a legacy version whose chain can't be walked", legacyHead, []*Manifest{legacyHead}, false},
		{"a version whose dataset can't be told", u3, []*Manifest{u1, u2, u3, v("x", "gone", "", 0)}, false},
		{"latest not among all", u3, []*Manifest{u1, u2}, true},
		{"latest as its dataset merged, read as stored", &Manifest{UploadID: "u3", DatasetID: "ds", VersionOrdinal: 3, TrackDeletes: tracked(true)},
			[]*Manifest{u1, u2, u3}, true},
		{"a version listed twice", u3, []*Manifest{u1, u2, u2, u3}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, OnlyHead(ctx, tc.latest, tc.all))
		})
	}
}
