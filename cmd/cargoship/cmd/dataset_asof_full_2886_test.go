package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectAsOf_AFullVersionAfterAClockStep pins #2886: a full version
// builds on nothing, so selectAsOf dated it by its own CreatedAt alone (#1640
// dates a version by its ancestors', #2706 a compaction's by the versions it
// merged). After the writer's clock stepped back, v4, a full version written
// in place of v3 of 2026-03-11, was recorded 2026-03-10 23:50, and, on HEAD's
// line, --as-of 2026-03-10 returned it. NextFullVersion numbers a full version
// after the dataset's highest version, so it counts from no earlier than the
// versions numbered below it.
func TestSelectAsOf_AFullVersionAfterAClockStep(t *testing.T) {
	ctx := context.Background()
	at := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return tm
	}
	v := func(id, prev string, ord int, created string) *manifest.Manifest {
		sync := manifest.SyncTypeIncremental
		if prev == "" {
			sync = manifest.SyncTypeFull
		}
		return &manifest.Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev,
			SyncType: sync, CreatedAt: at(created)}
	}
	full := func(id, replaces string, ord int, created string) *manifest.Manifest {
		m := v(id, "", ord, created)
		m.ReplacesManifestID = replaces
		return m
	}
	pick := func(t *testing.T, all []*manifest.Manifest, day string) string {
		t.Helper()
		asOf, err := parseAsOf(day, time.UTC)
		require.NoError(t, err)
		m, err := selectDatasetVersion(ctx, all, nil, "ds", 0, asOf)
		if err != nil {
			return err.Error()
		}
		// dataset diff --from/--to DATE picks the same version.
		d, err := resolveSelector(ctx, all, nil, "ds", day, time.UTC)
		require.NoError(t, err, day)
		assert.Equal(t, m.UploadID, d.UploadID, "dataset diff --from %s", day)
		return m.UploadID
	}
	v1 := v("v1", "", 1, "2026-03-08T12:00:00Z")
	v2 := v("v2", "v1", 2, "2026-03-09T12:00:00Z")
	v3 := v("v3", "v2", 3, "2026-03-11T00:30:00Z")

	t.Run("the issue's repro", func(t *testing.T) {
		all := []*manifest.Manifest{v1, v2, v3, full("v4", "v3", 4, "2026-03-10T23:50:00Z")}
		for _, tt := range []struct{ day, want string }{
			{"2026-03-10", "v2"},
			{"2026-03-11", "v4"},
			{"2026-03-09", "v2"},
			{"2026-03-08", "v1"},
		} {
			assert.Equal(t, tt.want, pick(t, all, tt.day), "--as-of %s", tt.day)
		}
	})

	t.Run("a dead RTC, and a version built on the full version", func(t *testing.T) {
		v4 := full("v4", "v3", 4, "2000-01-01T00:00:00Z")
		v5 := v("v5", "v4", 5, "2000-01-02T00:00:00Z")
		all := []*manifest.Manifest{v1, v2, v3, v4, v5}
		assert.Equal(t, "v2", pick(t, all, "2026-03-10"))
		assert.Equal(t, "v5", pick(t, all, "2026-03-11"))
		assert.Contains(t, pick(t, all, "2000-01-05"), "has no version at or before",
			"v1 is the oldest, at 2026-03-08")
	})

	t.Run("a full version that records no version it replaces", func(t *testing.T) {
		// A full version of a forked dataset, or one written before v0.52.0,
		// records none (ReplacesManifestID).
		all := []*manifest.Manifest{v1, v2, v3, full("v4", "", 4, "2026-03-10T23:50:00Z")}
		assert.Equal(t, "v2", pick(t, all, "2026-03-10"))
		assert.Equal(t, "v4", pick(t, all, "2026-03-11"))
	})

	t.Run("an incremental version is not dated by another branch", func(t *testing.T) {
		// In a fork, a version built on one branch's version owes nothing
		// to another branch's, whatever their numbers.
		a4 := v("a4", "v3", 4, "2026-03-11T06:00:00Z")
		b4 := v("b4", "v3", 4, "2026-03-13T00:00:00Z")
		a5 := v("a5", "a4", 5, "2026-03-12T00:00:00Z") // HEAD
		all := []*manifest.Manifest{v1, v2, v3, a4, b4, a5}
		assert.Equal(t, "a5", pick(t, all, "2026-03-12"))
	})
}
