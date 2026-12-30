package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectDatasetVersion_AForkAcrossAFullVersion pins #3007: headLine
// walked PreviousManifestID only, while effective (#2886) also follows the
// version a full version records it replaced (ReplacesManifestID). So in a
// forked dataset whose HEAD is a full version that replaced one branch's
// version, --as-of took that branch for off HEAD's line and returned the
// other, abandoned branch's version, and --version N refused a number both
// branches hold.
func TestSelectDatasetVersion_AForkAcrossAFullVersion(t *testing.T) {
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
	pick := func(t *testing.T, all []*manifest.Manifest, version int, day string) string {
		t.Helper()
		var asOf time.Time
		if day != "" {
			var err error
			asOf, err = parseAsOf(day, time.UTC)
			require.NoError(t, err)
		}
		m, err := selectDatasetVersion(ctx, all, nil, "ds", version, asOf)
		if err != nil {
			return err.Error()
		}
		return m.UploadID
	}
	// v2a and v2b both build on v1; v2b, on the branch nothing continues, is
	// the later of the two.
	v1 := v("v1", "", 1, "2026-03-08T12:00:00Z")
	v2a := v("v2a", "v1", 2, "2026-03-09T06:00:00Z")
	v2b := v("v2b", "v1", 2, "2026-03-09T18:00:00Z")

	for _, tt := range []struct {
		name string
		v3   *manifest.Manifest
	}{
		{"v3 builds on v2a", v("v3", "v2a", 3, "2026-03-11T00:00:00Z")},
		{"v3 is a full version that replaced v2a", full("v3", "v2a", 3, "2026-03-11T00:00:00Z")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			all := []*manifest.Manifest{v1, v2a, v2b, tt.v3}
			assert.Equal(t, "v2a", pick(t, all, 0, "2026-03-10"), "--as-of 2026-03-10")
			assert.Equal(t, "v2a", pick(t, all, 2, ""), "--version 2")
			assert.Equal(t, "v3", pick(t, all, 0, "2026-03-11"), "--as-of 2026-03-11")
			// dataset diff --from/--to picks the same version.
			d, err := resolveSelector(ctx, all, nil, "ds", "2026-03-10", time.UTC)
			require.NoError(t, err)
			assert.Equal(t, "v2a", d.UploadID, "dataset diff --from 2026-03-10")
		})
	}

	t.Run("a full version that records no version it replaced continues neither branch", func(t *testing.T) {
		// As before: nothing says which branch it continues, so --version 2
		// is refused with both named, and --as-of takes the later one.
		all := []*manifest.Manifest{v1, v2a, v2b, full("v3", "", 3, "2026-03-11T00:00:00Z")}
		assert.Equal(t, "v2b", pick(t, all, 0, "2026-03-10"))
		assert.Contains(t, pick(t, all, 2, ""), "none of them an ancestor of HEAD")
	})

	t.Run("a full version whose replaced version is gone continues neither branch", func(t *testing.T) {
		all := []*manifest.Manifest{v1, v2a, v2b, full("v3", "v2c", 3, "2026-03-11T00:00:00Z")}
		assert.Equal(t, "v2b", pick(t, all, 0, "2026-03-10"))
		assert.Contains(t, pick(t, all, 2, ""), "none of them an ancestor of HEAD")
	})

	t.Run("a cycle of links ends the line", func(t *testing.T) {
		// Malformed: x2 replaces x3, which builds on x2. headLine must stop.
		x1 := v("x1", "", 1, "2026-03-08T12:00:00Z")
		x2 := full("x2", "x3", 2, "2026-03-09T12:00:00Z")
		x3 := v("x3", "x2", 3, "2026-03-10T12:00:00Z")
		all := []*manifest.Manifest{x1, x2, x3}
		assert.Equal(t, "x3", pick(t, all, 0, "2026-03-11"))
		assert.Equal(t, "x2", pick(t, all, 2, ""))
	})
}
