package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectDatasetVersion_AsOfAfterAClockStep pins #1640: --as-of took the
// newest CreatedAt at or before the date, ignoring the chain. After the
// writer's clock stepped back (#1453), v4, built on v3 of 2026-03-11, was
// recorded 2026-03-10 23:50, so --as-of 2026-03-10 returned v4, which holds
// the 11th's changes. A version counts from the newest CreatedAt of it and
// its ancestors.
func TestSelectDatasetVersion_AsOfAfterAClockStep(t *testing.T) {
	ctx := context.Background()
	at := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return tm
	}
	v := func(id, prev string, ord int, created string) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev, CreatedAt: at(created)}
	}
	all := []*manifest.Manifest{
		v("v1", "", 1, "2026-03-08T12:00:00Z"),
		v("v2", "v1", 2, "2026-03-09T12:00:00Z"),
		v("v3", "v2", 3, "2026-03-11T00:30:00Z"),
		v("v4", "v3", 4, "2026-03-10T23:50:00Z"), // the clock stepped back
	}
	for _, tt := range []struct{ asOf, want string }{
		{"2026-03-10", "v2"},
		{"2026-03-11", "v4"},
		{"2026-03-09", "v2"},
		{"2026-03-08", "v1"},
	} {
		asOf, err := parseAsOf(tt.asOf, time.UTC)
		require.NoError(t, err)
		m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, asOf)
		require.NoError(t, err, tt.asOf)
		assert.Equal(t, tt.want, m.UploadID, "--as-of %s", tt.asOf)

		m, err = resolveSelector(ctx, all, nil, "ds", tt.asOf, time.UTC)
		require.NoError(t, err, tt.asOf)
		assert.Equal(t, tt.want, m.UploadID, "dataset diff --from %s", tt.asOf)
	}
}

// TestSelectDatasetVersion_AsOfInAFork is #1621's second item: in a forked
// dataset, --as-of could land on the dead branch. As --version does (#1454),
// it takes the version on HEAD's line.
func TestSelectDatasetVersion_AsOfInAFork(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v := func(id, prev string, ord, h int) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev,
			CreatedAt: t0.Add(time.Duration(h) * time.Hour)}
	}
	all := []*manifest.Manifest{
		v("u1", "", 1, 0), v("u2", "u1", 2, 1),
		v("dead3", "u2", 3, 2),                            // the dead branch
		v("live3", "u2", 3, 3), v("live4", "live3", 4, 4), // HEAD
	}
	m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, t0.Add(2*time.Hour+30*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "u2", m.UploadID, "HEAD's line, not the dead branch")

	m, err = selectDatasetVersion(ctx, all, nil, "ds", 0, t0.Add(3*time.Hour+30*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, "live3", m.UploadID)

	// Versions that record no chain, such as a dataset's full uploads, are
	// picked by time, as before.
	m, err = selectDatasetVersion(ctx, versionFixtures(), nil, "ds", 0, day("2026-07-15"))
	require.NoError(t, err)
	assert.Equal(t, "u2", m.UploadID)
}
