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
