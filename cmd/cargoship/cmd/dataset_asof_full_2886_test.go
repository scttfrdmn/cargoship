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
// line, --as-of 2026-03-10 returned it. A full version counts from no earlier
// than the version it records it replaced (ReplacesManifestID), and, as #2906
// review round 1 found, from no other: not the versions numbered below it,
// nor, for a version whose parent is gone, another branch's.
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

	t.Run("a full version that records no version it replaces counts from its own time", func(t *testing.T) {
		// A full version of a forked dataset, or one written before v0.52.0,
		// records none (ReplacesManifestID), and nothing tells which of the
		// versions numbered below it was written before it: a writer on a
		// lagging branch numbers a version after its parent, whenever it
		// writes it (#2906 review round 1). So, as in v0.55.0, a writer's
		// clock that was behind still dates such a version early.
		all := []*manifest.Manifest{v1, v2, v3, full("v4", "", 4, "2026-03-10T23:50:00Z")}
		assert.Equal(t, "v4", pick(t, all, "2026-03-10"))
		assert.Equal(t, "v4", pick(t, all, "2026-03-11"))
		assert.Equal(t, "v2", pick(t, all, "2026-03-09"))
	})

	t.Run("a stale branch's version written after a full version", func(t *testing.T) {
		// #2906 review round 1, finding 1: v1..v5 end 2026-03-09, sync
		// --force writes v6 on 03-10, and a writer still on v3 then writes
		// v4', numbered after its parent, on 03-14. v6 owes nothing to v4'.
		f1 := v("f1", "", 1, "2026-03-05T12:00:00Z")
		f2 := v("f2", "f1", 2, "2026-03-06T12:00:00Z")
		f3 := v("f3", "f2", 3, "2026-03-07T12:00:00Z")
		f4 := v("f4", "f3", 4, "2026-03-08T12:00:00Z")
		f5 := v("f5", "f4", 5, "2026-03-09T12:00:00Z")
		f7 := v("f7", "f6", 7, "2026-03-11T12:00:00Z")
		stale := v("f4'", "f3", 4, "2026-03-14T12:00:00Z")
		// A full version written before v0.52.0 records no version it
		// replaces.
		for _, replaces := range []string{"f5", ""} {
			all := []*manifest.Manifest{f1, f2, f3, f4, f5, full("f6", replaces, 6, "2026-03-10T12:00:00Z"), f7, stale}
			assert.Equal(t, "f7", pick(t, all, "2026-03-12"), "v6 replaces %q", replaces)
			assert.Equal(t, "f6", pick(t, all, "2026-03-10"), "v6 replaces %q", replaces)
			assert.Equal(t, "f5", pick(t, all, "2026-03-09"), "v6 replaces %q", replaces)
		}
	})

	t.Run("a version whose parent is gone", func(t *testing.T) {
		// #2906 review round 1, finding 2: b5 builds on b4, which was
		// pruned, can't be read or is another dataset's, and a4, on a
		// lagging branch, is numbered below b5 and dated after it. So is a
		// full version that records a version it replaces that is gone.
		a4 := v("a4", "v3", 4, "2026-03-20T00:00:00Z")
		for _, b5 := range []*manifest.Manifest{
			v("b5", "b4", 5, "2026-03-12T00:00:00Z"),
			full("b5", "b4", 5, "2026-03-12T00:00:00Z"),
		} {
			all := []*manifest.Manifest{v1, v2, v3, a4, b5}
			assert.Equal(t, "b5", pick(t, all, "2026-03-12"), "b5's sync type: %s", b5.SyncType)
			assert.Equal(t, "v3", pick(t, all, "2026-03-11"), "b5's sync type: %s", b5.SyncType)
		}
	})

	t.Run("a fast clock on a line a full version doesn't continue", func(t *testing.T) {
		// #2906 review round 1, finding 3: a4's writer's clock ran a year
		// ahead. A sync --force in the forked dataset records no version
		// it replaces, so g5 continues neither branch, and g6 builds on g5.
		a4 := v("a4", "v3", 4, "2027-03-12T00:00:00Z")
		b4 := v("b4", "v3", 4, "2026-03-12T00:00:00Z")
		g6 := v("g6", "g5", 6, "2026-03-14T00:00:00Z")
		all := []*manifest.Manifest{v1, v2, v3, a4, b4, full("g5", "", 5, "2026-03-13T00:00:00Z"), g6}
		assert.Equal(t, "g6", pick(t, all, "2026-03-14"))
		assert.Equal(t, "g5", pick(t, all, "2026-03-13"))
		// Nor does one written before v0.52.0, after a version whose clock
		// ran ahead.
		h2 := v("h2", "v1", 2, "2027-03-09T00:00:00Z")
		h4 := v("h4", "h3", 4, "2026-03-12T00:00:00Z")
		all = []*manifest.Manifest{v1, h2, full("h3", "", 3, "2026-03-10T00:00:00Z"), h4}
		assert.Equal(t, "h4", pick(t, all, "2026-03-12"))
		assert.Equal(t, "h3", pick(t, all, "2026-03-10"))
	})

	t.Run("a fast clock on the line a full version continues dates it too", func(t *testing.T) {
		// The trade-off (docs/guides/restoring.md): a version stored with a
		// clock ahead dates every version that continues it, as #1640 dates
		// the versions built on it, a full version that records it replaced
		// it included. --version N still names each.
		k2 := v("k2", "v1", 2, "2027-03-09T12:00:00Z")
		k3 := v("k3", "k2", 3, "2026-03-10T12:00:00Z")
		k5 := v("k5", "k4", 5, "2026-03-12T12:00:00Z")
		all := []*manifest.Manifest{v1, k2, k3, full("k4", "k3", 4, "2026-03-11T12:00:00Z"), k5}
		assert.Equal(t, "v1", pick(t, all, "2026-03-12"))
		assert.Equal(t, "k5", pick(t, all, "2027-03-09"))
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
