package manifest

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// asOfVersion3005 is version id of dataset "ds", numbered ord, built on prev
// ("" for a full version, which then records it replaced replaces), recorded
// at created, with one file of its own so a plan can resolve its view.
func asOfVersion3005(t *testing.T, id, prev, replaces string, ord int, created string) *Manifest {
	t.Helper()
	at, err := time.Parse(time.RFC3339, created)
	require.NoError(t, err)
	sync := SyncTypeIncremental
	if prev == "" {
		sync = SyncTypeFull
	}
	return &Manifest{UploadID: id, DatasetID: "ds", VersionOrdinal: ord, PreviousManifestID: prev,
		ReplacesManifestID: replaces, SyncType: sync, CreatedAt: at,
		Files: []FileEntry{fileEntry("f-"+id, "uploads/"+id+"/files/k", 1)}}
}

// applyPlan3005 returns the versions plan keeps as a read sees them once the
// prune is done: each it compacts self-contained, recording its NotBefore
// time as the newest CreatedAt it merged, and each it stamps recording it.
func applyPlan3005(plan *PrunePlan) []*Manifest {
	var out []*Manifest
	for _, k := range plan.Keep {
		c := *k
		switch {
		case contains3005(plan.CompactIDs, k.UploadID):
			c.PreviousManifestID, c.ReplacesManifestID = "", ""
			c.Compaction = &CompactionRecord{NewestCreatedAt: plan.NotBefore[k.UploadID]}
		case contains3005(plan.StampIDs, k.UploadID):
			c.NotBefore = plan.NotBefore[k.UploadID]
		}
		out = append(out, &c)
	}
	return out
}

func contains3005(ids []string, id string) bool {
	for _, s := range ids {
		if s == id {
			return true
		}
	}
	return false
}

// TestPlanKeepLast_DatesTheKeptVersions pins #3005: a read by date counts a
// full version from the version it records it replaced (#2886), only while
// that version is a member. A prune that removed it left the kept full
// version dated by its own clock, which was behind. Now the plan names the
// kept versions it must stamp (StampIDs) and the time each kept version it
// stamps or compacts counted from (NotBefore), so that after the prune every
// kept version counts from the time it did before.
func TestPlanKeepLast_DatesTheKeptVersions(t *testing.T) {
	ctx := context.Background()
	v := func(id, prev, replaces string, ord int, created string) *Manifest {
		return asOfVersion3005(t, id, prev, replaces, ord, created)
	}
	// The issue's chain: v1 to v3 of March 2026, v4 a full version replacing
	// v3 by a writer whose clock read 2000, and v5 built on v4.
	issue := func() []*Manifest {
		return []*Manifest{
			v("v1", "", "", 1, "2026-03-08T12:00:00Z"),
			v("v2", "v1", "", 2, "2026-03-09T12:00:00Z"),
			v("v3", "v2", "", 3, "2026-03-11T00:30:00Z"),
			v("v4", "", "v3", 4, "2000-01-01T00:00:00Z"),
			v("v5", "v4", "", 5, "2000-01-02T00:00:00Z"),
		}
	}
	v3At, err := time.Parse(time.RFC3339, "2026-03-11T00:30:00Z")
	require.NoError(t, err)
	plan := func(t *testing.T, members []*Manifest, n int, alsoKeep ...string) *PrunePlan {
		t.Helper()
		store := map[string]*Manifest{}
		for _, m := range members {
			store[m.UploadID] = m
		}
		p, err := PlanKeepLast(ctx, members, n, chainFetch(store), alsoKeep...)
		require.NoError(t, err)
		return p
	}
	// same asserts that every version plan keeps counts from the time it did
	// before the prune, once the prune is done.
	same := func(t *testing.T, members []*Manifest, p *PrunePlan) {
		t.Helper()
		before, after := EffectiveTimes(members), EffectiveTimes(applyPlan3005(p))
		for i, k := range applyPlan3005(p) {
			assert.Equal(t, before(p.Keep[i]).UTC(), after(k).UTC(), "kept version %s", k.UploadID)
		}
	}

	t.Run("keep-last 2 stamps the full version", func(t *testing.T) {
		members := issue()
		p := plan(t, members, 2)
		assert.Empty(t, p.CompactIDs)
		assert.Equal(t, []string{"v4"}, p.StampIDs)
		assert.Equal(t, v3At, p.NotBefore["v4"].UTC())
		same(t, members, p)
	})

	t.Run("keep-last 1 dates the compaction by the version the full version replaced", func(t *testing.T) {
		members := issue()
		p := plan(t, members, 1)
		assert.Equal(t, []string{"v5"}, p.CompactIDs)
		assert.Empty(t, p.StampIDs)
		assert.Equal(t, v3At, p.NotBefore["v5"].UTC())
		same(t, members, p)
	})

	t.Run("a full version recorded after the version it replaced isn't stamped", func(t *testing.T) {
		members := issue()
		members[3].CreatedAt = v3At.Add(time.Hour)
		members[4].CreatedAt = v3At.Add(2 * time.Hour)
		p := plan(t, members, 2)
		assert.Empty(t, p.StampIDs, "nothing to record: a prune stores no manifest it needn't")
		same(t, members, p)
	})

	t.Run("a full version that records no version it replaced isn't stamped", func(t *testing.T) {
		members := issue()
		members[3].ReplacesManifestID = ""
		p := plan(t, members, 2)
		assert.Empty(t, p.StampIDs)
		same(t, members, p)
	})

	t.Run("a full version whose replaced version the prune keeps isn't stamped", func(t *testing.T) {
		members := issue()
		p := plan(t, members, 3)
		assert.Empty(t, p.StampIDs)
		assert.Equal(t, []string{"v3"}, p.CompactIDs)
		same(t, members, p)
	})

	t.Run("a version kept for a backup, whose parent is pruned", func(t *testing.T) {
		// v3 is pinned (a compaction's backup builds on it) though a
		// --keep-last 2 prunes it, and its parent, v2, is pruned. v4
		// continues v3, which is kept, so it needs nothing, and v3 is
		// stamped with v2's time, which its own clock was behind.
		members := issue()
		members[2].CreatedAt = members[1].CreatedAt.Add(-48 * time.Hour)
		p := plan(t, members, 2, "v3")
		assert.Equal(t, []string{"v5", "v4", "v3"}, ids(p.Keep))
		assert.Equal(t, []string{"v3"}, p.StampIDs)
		assert.Equal(t, members[1].CreatedAt, p.NotBefore["v3"])
		same(t, members, p)
	})

	t.Run("a fork: each branch is dated by its own line", func(t *testing.T) {
		members := []*Manifest{
			v("v1", "", "", 1, "2026-03-08T12:00:00Z"),
			v("a2", "v1", "", 2, "2026-03-10T12:00:00Z"),
			v("b2", "v1", "", 2, "2026-03-12T12:00:00Z"),
			v("a3", "", "a2", 3, "2000-01-01T00:00:00Z"),
			v("b3", "", "b2", 3, "2000-01-02T00:00:00Z"),
		}
		p := plan(t, members, 2)
		assert.ElementsMatch(t, []string{"a3", "b3"}, p.StampIDs)
		assert.Equal(t, members[1].CreatedAt, p.NotBefore["a3"], "a2's, not b2's")
		assert.Equal(t, members[2].CreatedAt, p.NotBefore["b3"])
		same(t, members, p)
	})

	t.Run("a stamp is never earlier than what the version records", func(t *testing.T) {
		members := issue()
		later := v3At.Add(24 * time.Hour)
		members[3].NotBefore = later // stamped by an earlier prune
		p := plan(t, members, 2)
		assert.Empty(t, p.StampIDs, "it records a later time already")
		same(t, members, p)
	})
}

// TestEffectiveTimes_ContinuesAndCycles pins the rule selectAsOf and the
// prune plan share (#3005): a version counts from the versions it continues,
// through a full version's ReplacesManifestID too, and a malformed cycle of
// links ends the walk.
func TestEffectiveTimes_ContinuesAndCycles(t *testing.T) {
	v := func(id, prev, replaces string, ord int, created string) *Manifest {
		return asOfVersion3005(t, id, prev, replaces, ord, created)
	}
	a := v("a", "", "", 1, "2026-03-10T00:00:00Z")
	b := v("b", "", "a", 2, "2000-01-01T00:00:00Z")
	c := v("c", "b", "", 3, "2000-01-02T00:00:00Z")
	eff := EffectiveTimes([]*Manifest{a, b, c})
	assert.Equal(t, a.CreatedAt, eff(b))
	assert.Equal(t, a.CreatedAt, eff(c))
	assert.Equal(t, "b", ContinuesID(c))
	assert.Equal(t, "a", ContinuesID(b))
	assert.Empty(t, ContinuesID(a))

	x := v("x", "", "y", 1, "2026-03-10T00:00:00Z")
	y := v("y", "x", "", 2, "2026-03-11T00:00:00Z")
	eff = EffectiveTimes([]*Manifest{x, y})
	assert.Equal(t, y.CreatedAt, eff(x))
	assert.Equal(t, y.CreatedAt, eff(y))

	// NotBefore counts, and only ever later.
	b.NotBefore = a.CreatedAt.Add(time.Hour)
	assert.Equal(t, b.NotBefore, b.NewestCreatedAt())
	b.NotBefore = time.Time{}.Add(time.Hour)
	assert.Equal(t, b.CreatedAt, b.NewestCreatedAt())
}

// TestManifest_NotBeforeIsIgnoredByAnOlderReader pins that not_before
// (#3005) is additive: a release before v0.57.0 decodes a manifest that
// records it, with every other field as it was, and a manifest that records
// none omits it.
func TestManifest_NotBeforeIsIgnoredByAnOlderReader(t *testing.T) {
	m := asOfVersion3005(t, "v4", "", "v3", 4, "2000-01-01T00:00:00Z")
	m.Version = ManifestVersion
	data, err := m.ToJSON()
	require.NoError(t, err)
	assert.NotContains(t, string(data), "not_before", "omitted when zero")

	m.NotBefore = time.Date(2026, 3, 11, 0, 30, 0, 0, time.UTC)
	data, err = m.ToJSON()
	require.NoError(t, err)
	assert.Contains(t, string(data), `"not_before": "2026-03-11T00:30:00Z"`)

	// The Manifest struct as it was before v0.57.0: every exported field
	// but NotBefore.
	mt := reflect.TypeOf(Manifest{})
	var fields []reflect.StructField
	for i := range mt.NumField() {
		if f := mt.Field(i); f.IsExported() && f.Name != "NotBefore" {
			fields = append(fields, f)
		}
	}
	old := reflect.New(reflect.StructOf(fields))
	require.NoError(t, json.Unmarshal(data, old.Interface()), "an older reader decodes it")
	again, err := json.Marshal(old.Interface())
	require.NoError(t, err)
	back, err := FromJSON(again)
	require.NoError(t, err)
	assert.True(t, back.NotBefore.IsZero(), "an older reader doesn't know it")
	back.NotBefore = m.NotBefore
	assert.Equal(t, m.UploadID, back.UploadID)
	assert.Equal(t, m.ReplacesManifestID, back.ReplacesManifestID)
	assert.True(t, m.CreatedAt.Equal(back.CreatedAt))
	assert.Equal(t, m.Files, back.Files)

	// The schema documents it, and a manifest that records it validates.
	violations, err := ValidateAgainstSchema(data)
	require.NoError(t, err)
	assert.Empty(t, violations)
}
