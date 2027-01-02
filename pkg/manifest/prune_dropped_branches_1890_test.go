package manifest

import (
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diamondDataset is #1890's review round 2 probe (I2): v1 stores a and b,
// and two forks build on it. "u2" records b deleted with its sync tracking
// deletes; "u3" stores only a new a, so its fork still reads v1's b. "u4"
// is a full version without b, kept, whose sync doesn't track deletes.
// u2First says which fork was written first.
func diamondDataset(u2First bool) []*Manifest {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u1", tracked(true), nil, "b")
	v3 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3)})
	v3.UploadID = "u3"
	v2.CreatedAt, v3.CreatedAt = t0.Add(time.Hour), t0.Add(2*time.Hour)
	if !u2First {
		v2.CreatedAt, v3.CreatedAt = v3.CreatedAt, v2.CreatedAt
	}
	v4 := datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4)})
	v4.UploadID = "u4"
	return []*Manifest{v1, v2, v3, v4}
}

// TestUnrecordedDrops_EveryBranchBelowTheCopyMustRecordTheDelete pins
// #1890's review round 2 (I2). The fork point's copy, v1's b, was judged by
// the newest mention among all the versions that build on v1, so u2's
// tombstone excused it, though u3's fork still reads that b and records no
// delete of it: the prune dropped b's only copy with only the "Drop:" line.
// Each branch below the copy is judged on its own, and the copy is excused
// only when, on every one, the newest mention after it is a tombstone that
// counts.
func TestUnrecordedDrops_EveryBranchBelowTheCopyMustRecordTheDelete(t *testing.T) {
	for _, u2First := range []bool{false, true} {
		plan, dropped := planOf(t, diamondDataset(u2First), 1)
		require.Equal(t, []string{"b"}, dropped, "u2 first: %v", u2First)
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "v1's b, read on u3's fork: u2 first: %v", u2First)
	}
}

// TestUnrecordedDrops_EachPrunedCopyIsJudged (#1890 review round 2, M2):
// u3 stores a new b on one fork, and u4 records it deleted, so u3's copy is
// excused; v1's b is still read on u2's fork, which records no delete of
// it. The newest pruned copy isn't the only one judged.
func TestUnrecordedDrops_EachPrunedCopyIsJudged(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
	v3 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry("b", "uploads/u3/files/d3b", 3)})
	v3.UploadID = "u3"
	v2.CreatedAt, v3.CreatedAt = time.Unix(1, 0), time.Unix(2, 0)
	v4 := datasetVersion(3, "u3", tracked(true), nil, "b")
	v4.UploadID = "u4"
	v5 := datasetVersion(4, "u4", tracked(false), []FileEntry{fileEntry("c", "uploads/u5/files/d5c", 5)})
	v5.UploadID = "u5"
	plan, dropped := planOf(t, []*Manifest{v1, v2, v3, v4, v5}, 1)
	require.Equal(t, []string{"b"}, dropped)
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "v1's b, read on u2's fork")
}

// TestUnrecordedDrops_AFullVersionContinuesTheLineItReplaced pins #1890's
// review round 2 (I3) as round 3 decided it. v1 holds b, and the versions
// after it record b deleted with their syncs tracking deletes, but the
// version after v1 doesn't build on it: it is a full version (`sync
// --force`). v1's copy had no version building on it, so the drop counted
// as unrecorded and the prune was refused, where main excused it. A full
// version continues the version it records it replaced, or, when it records
// none and was written before v0.52.0, the line of versions below it when
// there is one line. A version whose parent was deleted with `delete
// --allow-dependents` continues nothing (round 3): it is no longer known
// which line it continues, so the prune is refused, failing closed, and
// `--allow-dropping-files` prunes it. So does a full version a sync wrote
// since v0.52.0 that records none (round 4), since then it wasn't known.
func TestUnrecordedDrops_AFullVersionContinuesTheLineItReplaced(t *testing.T) {
	ab := func(n int) []FileEntry {
		d := "d" + strconv.Itoa(n)
		return []FileEntry{fileEntry("a", d+"a", int64(n)), fileEntry("b", d+"b", int64(n))}
	}
	for _, c := range []struct {
		name     string
		td       *bool  // what the full version records of its sync's deletes; nil before v0.52.0
		replaces string // what the full version records it continues
		want     []string
	}{
		{"a full version written before v0.52.0, above one line", nil, "", nil},
		{"a full version that records the version it replaced", tracked(true), "u1", nil},
		{"a full version since v0.52.0 that records none", tracked(true), "", []string{"b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v1 := datasetVersion(1, "", tracked(false), ab(1))
			v2 := datasetVersion(2, "", c.td, ab(2))
			v2.ReplacesManifestID = c.replaces
			v3 := datasetVersion(3, "u2", tracked(true), nil, "b")
			v4 := datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("c", "uploads/u4/files/d4c", 4)})
			plan, dropped := planOf(t, []*Manifest{v1, v2, v3, v4}, 1)
			require.Equal(t, []string{"b"}, dropped)
			assert.Equal(t, c.want, plan.UnrecordedDrops(dropped), "v1's b and v2's, under v3's tombstone")
		})
	}
	t.Run("a missing link", func(t *testing.T) {
		v1 := datasetVersion(1, "", tracked(false), ab(1))
		v3 := datasetVersion(3, "u2", tracked(true), nil, "b") // u2 was deleted
		v4 := datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("c", "uploads/u4/files/d4c", 4)})
		plan := &PrunePlan{Keep: []*Manifest{v4}, Prune: []*Manifest{v3, v1}}
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "v1's b: v3 continues nothing")
	})
	t.Run("a full version that leaves the file out", func(t *testing.T) {
		v1 := datasetVersion(1, "", tracked(false), ab(1))
		v2 := datasetVersion(2, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
		plan, dropped := planOf(t, []*Manifest{v1, v2}, 1)
		require.Equal(t, []string{"b"}, dropped)
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "no version records b deleted")
	})
}

// TestUnrecordedDrops_ACycleOfParentsExcusesNothing (#1890 review round 2):
// versions whose parents name each other, which no sync writes, are no line
// to judge a copy along, so a copy under them isn't excused, though a
// tombstone that counts is among them.
func TestUnrecordedDrops_ACycleOfParentsExcusesNothing(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u3", tracked(true), nil, "b")
	v3 := datasetVersion(3, "u2", tracked(true), nil, "b")
	v1.PreviousManifestID = "u3"
	v4 := datasetVersion(4, "", tracked(false), []FileEntry{fileEntry("c", "uploads/u4/files/d4c", 4)})
	plan := &PrunePlan{Keep: []*Manifest{v4}, Prune: []*Manifest{v3, v2, v1}}
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}))
}

// TestUnrecordedDrops_ALongChainTakesLinearMemory pins #1890's review round
// 2 (I1): each version held a set of its whole chain, so a dataset of V
// versions took O(V²) memory, 2.68 GB and 3.6 s at 8,000, on prune's default
// path. A busy ghostship writer passes 8,000 versions in about a month.
func TestUnrecordedDrops_ALongChainTakesLinearMemory(t *testing.T) {
	const n = 5000
	vs := make([]*Manifest, n)
	for i := range vs {
		prev := ""
		if i > 0 {
			prev = vs[i-1].UploadID
		}
		files := []FileEntry{fileEntry("f"+strconv.Itoa(i), "k"+strconv.Itoa(i), 1)}
		if i == 0 {
			files = append(files, fileEntry("b", "kb", 1))
		}
		vs[i] = datasetVersion(i+1, prev, tracked(false), files)
	}
	plan := &PrunePlan{Keep: []*Manifest{vs[n-1]}}
	for i := n - 2; i >= 0; i-- {
		plan.Prune = append(plan.Prune, vs[i])
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got := plan.UnrecordedDrops([]string{"b"})
	runtime.ReadMemStats(&after)
	t.Logf("UnrecordedDrops over %d versions allocated %d KiB", n, (after.TotalAlloc-before.TotalAlloc)>>10)
	assert.Equal(t, []string{"b"}, got)
	const limit = 32 << 20
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(limit),
		"UnrecordedDrops over %d versions allocated %d MiB", n, (after.TotalAlloc-before.TotalAlloc)>>20)
}
