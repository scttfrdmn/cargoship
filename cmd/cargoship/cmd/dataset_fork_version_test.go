package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectDatasetVersion_Fork pins #1454's first item: in a forked dataset
// (two syncs built on one version) a version number names more than one
// version, and --version N returned whichever the listing held first,
// possibly on a dead branch, with no warning. restore, browse and diff all
// select through it.
func TestSelectDatasetVersion_Fork(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v := func(id, prev string, ord, h int) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev,
			CreatedAt: t0.Add(time.Duration(h) * time.Hour)}
	}
	v1, v2 := v("u1", "", 1, 0), v("u2", "u1", 2, 1)
	dead3 := v("dead3", "u2", 3, 2) // the dead branch, listed first
	live3 := v("live3", "u2", 3, 3)
	live4 := v("live4", "live3", 4, 4) // HEAD
	all := []*manifest.Manifest{v1, v2, dead3, live3, live4}

	m, err := selectDatasetVersion(ctx, all, nil, "ds", 3, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, "live3", m.UploadID, "version 3 is the one HEAD descends from")

	m, err = selectDatasetVersion(ctx, all, nil, "ds", 2, time.Time{})
	require.NoError(t, err)
	assert.Equal(t, "u2", m.UploadID, "a version number that names one version is unaffected")

	// HEAD's own version 3 was pruned away (its HEAD compacted), so neither
	// version 3 left is HEAD's: refuse, and name both.
	compacted := v("live4", "", 4, 4)
	other3 := v("other3", "u2", 3, 3)
	_, err = selectDatasetVersion(ctx, []*manifest.Manifest{v1, v2, dead3, other3, compacted}, nil, "ds", 3, time.Time{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dead3")
	assert.Contains(t, err.Error(), "other3")
	assert.Contains(t, err.Error(), "forked")
}

// TestResolveSelector_UploadID pins the way out of #1454's refusal for
// `dataset diff`: an upload ID names one version even where a fork gives a
// version number two, and one from another dataset is refused.
func TestResolveSelector_UploadID(t *testing.T) {
	ctx := context.Background()
	all := []*manifest.Manifest{
		{UploadID: "20261201-aaaa", DatasetID: "ds", VersionOrdinal: 1},
		{UploadID: "20261202-bbbb", DatasetID: "ds", VersionOrdinal: 2, PreviousManifestID: "20261201-aaaa"},
		{UploadID: "20261203-cccc", DatasetID: "other", VersionOrdinal: 1},
	}
	m, err := resolveSelector(ctx, all, nil, "ds", "20261202-bbbb", time.UTC)
	require.NoError(t, err)
	assert.Equal(t, "20261202-bbbb", m.UploadID)

	_, err = resolveSelector(ctx, all, nil, "ds", "20261203-cccc", time.UTC)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is in dataset other")

	_, err = resolveSelector(ctx, all, nil, "ds", "nope", time.UTC)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid version selector")
}
