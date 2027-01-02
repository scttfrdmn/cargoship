package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forkVersion is datasetVersion with upload id, so two versions can share an
// ordinal, as two forks' do.
func forkVersion(id string, n int, prev string, td *bool, files []FileEntry, deleted ...string) *Manifest {
	m := datasetVersion(n, prev, td, files, deleted...)
	m.UploadID = id
	return m
}

// TestUnrecordedDrops_AFullVersionContinuesNoOtherAgentsFork pins #1890's
// review round 3, probe (a): two agents under one writer id, as sync.md
// names the case. v1 holds a. Agent A's v2 builds on v1, and agent B's x2
// builds on v1 too and holds the only copy of b, and x3 builds on x2. A's
// manifest cache expires, so A uploads a full version, F, with a and b, and
// v5 records b deleted with A's sync tracking deletes; v6 is kept. Round 2
// took the versions numbered just below F for its parents, x3 alone, so v5's
// tombstone excused B's only copy of b. A full version continues a line only
// when it is known to be the line it replaced, and the versions below F fork.
// Each is pinned with F written before v0.52.0, which records nothing, and
// with F written since by a sync that recorded none (round 4).
func TestUnrecordedDrops_AFullVersionContinuesNoOtherAgentsFork(t *testing.T) {
	for _, td := range []*bool{nil, tracked(true)} {
		v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
		v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
		x2 := forkVersion("x2", 2, "u1", tracked(false), []FileEntry{fileEntry("b", "dx2b", 2)})
		x3 := forkVersion("x3", 3, "x2", tracked(false), []FileEntry{fileEntry("c", "dx3c", 3)})
		f := datasetVersion(4, "", td, []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4), fileEntry("b", "uploads/u4/files/d4b", 4)})
		v5 := datasetVersion(5, "u4", tracked(true), nil, "b")
		v6 := datasetVersion(6, "u5", tracked(false), []FileEntry{fileEntry("e", "uploads/u6/files/d6e", 6)})
		plan, dropped := planOf(t, []*Manifest{v1, v2, x2, x3, f, v5, v6}, 1)
		require.Contains(t, dropped, "b")
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "x2's b, read on B's fork: F records %v", td != nil)
	}
}

// TestUnrecordedDrops_AFullVersionAboveTiedTipsContinuesNeither pins #1890's
// review round 3, probe (b): v1 holds a and b, and two forks build on it at
// version 2: X, older, with a new b, and v2, newer, the HEAD. `sync --force`
// writes a full version F, then v4 records b deleted with its sync tracking
// deletes, and v5 is kept. Round 2 took both version-2 tips for F's parents,
// so v4's tombstone excused X's b, though F replaced v2.
// Each is pinned with F written before v0.52.0, which records nothing, and
// with F written since by a sync that recorded none (round 4).
func TestUnrecordedDrops_AFullVersionAboveTiedTipsContinuesNeither(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, td := range []*bool{nil, tracked(true)} {
		v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
		x := forkVersion("x2", 2, "u1", tracked(true), []FileEntry{fileEntry("b", "dxb", 2)})
		v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
		x.CreatedAt, v2.CreatedAt = t0, t0.Add(time.Hour)
		f := datasetVersion(3, "", td, []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3), fileEntry("b", "uploads/u3/files/d3b", 3)})
		v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
		v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("c", "uploads/u5/files/d5c", 5)})
		plan, dropped := planOf(t, []*Manifest{v1, x, v2, f, v4, v5}, 1)
		require.Contains(t, dropped, "b")
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "X's b, read on X's fork: F records %v", td != nil)
	}
}

// TestUnrecordedDrops_AMissingLinkContinuesNothing pins #1890's review round
// 3, probe (c): v1 holds a and b, and X, version 2, builds on it with a new
// b. v3 builds on u2, which `delete --allow-dependents` deleted, and records
// b deleted with its sync tracking deletes. Round 2 took X, the version
// numbered just below v3, for its parent. A version numbered below a missing
// parent can be the parent's sibling, never known to be its ancestor.
// PlanKeepLast can't resolve a chain whose parent is gone, so the plan is
// built directly.
func TestUnrecordedDrops_AMissingLinkContinuesNothing(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	x := forkVersion("x2", 2, "u1", tracked(true), []FileEntry{fileEntry("b", "dxb", 2)})
	v3 := datasetVersion(3, "u2", tracked(true), nil, "b") // u2 was deleted
	v4 := datasetVersion(4, "u3", tracked(false), []FileEntry{fileEntry("c", "uploads/u4/files/d4c", 4)})
	plan := &PrunePlan{Keep: []*Manifest{v4}, Prune: []*Manifest{v3, x, v1}}
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "X's b and v1's")
}

// TestUnrecordedDrops_AVersionThatIsItsOwnParentExcusesNothing pins #1890's
// review round 3 (N1): a version that names itself its parent was taken for
// one that builds on nothing, so it continued v1, and its tombstone excused
// v1's b. It is a cycle of parents, which no sync writes, and excuses
// nothing.
func TestUnrecordedDrops_AVersionThatIsItsOwnParentExcusesNothing(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("b", "uploads/u1/files/d1b", 1)})
	s := datasetVersion(2, "u2", tracked(true), nil, "b")
	k := datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)})
	plan := &PrunePlan{Keep: []*Manifest{k}, Prune: []*Manifest{s, v1}}
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}))
}

// TestUnrecordedDrops_EachPathIsJudgedByItsOwnMentions (#1890 review round
// 3, N2): v2 records a deleted, and nothing records b deleted, so of the two
// paths v1's copies of the prune drops, only b is unrecorded. A mention of
// one path is no mention of the next.
func TestUnrecordedDrops_EachPathIsJudgedByItsOwnMentions(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u1", tracked(true), nil, "a")
	v3 := datasetVersion(3, "", tracked(false), []FileEntry{fileEntry("c", "uploads/u3/files/d3c", 3)})
	plan, dropped := planOf(t, []*Manifest{v1, v2, v3}, 1)
	require.Equal(t, []string{"a", "b"}, dropped)
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped))
}

// TestUnrecordedDrops_AKeptCopyAtAnotherPlaceIsntJudged (#1890 review round
// 3, N3): m, under /abs/src, holds /abs/src/b, which a restore writes at b;
// its child records it deleted with its sync tracking deletes, and that
// child's child is kept. On another line, a kept version under /other holds
// /abs/src/b too, outside its root, so a restore writes it at /abs/src/b:
// another file, at another place, and DroppedPaths drops m's copy. The
// tombstone excuses that copy. The other line's copy is kept, not dropped,
// so it isn't judged.
func TestUnrecordedDrops_AKeptCopyAtAnotherPlaceIsntJudged(t *testing.T) {
	m := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/abs/src/a", "uploads/u1/files/d1a", 1), fileEntry("/abs/src/b", "uploads/u1/files/d1b", 1)})
	m.SourcePath = "/abs/src"
	y := forkVersion("y1", 1, "", tracked(true), []FileEntry{fileEntry("/other/z", "dyz", 1)})
	y.SourcePath = "/other"
	c := datasetVersion(2, "u1", tracked(true), nil, "/abs/src/b")
	c.SourcePath = "/abs/src"
	g := datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("/abs/src/c", "uploads/u3/files/d3c", 3)})
	g.SourcePath = "/abs/src"
	o := forkVersion("o4", 4, "y1", tracked(false), []FileEntry{fileEntry("/abs/src/b", "dob", 4)})
	o.SourcePath = "/other"
	plan, dropped := planOf(t, []*Manifest{m, y, c, g, o}, 2)
	require.Equal(t, []string{"/abs/src/b"}, dropped, "m's copy, which a restore writes at b")
	assert.Empty(t, plan.UnrecordedDrops(dropped))
}

// TestUnrecordedDrops_ACopyUnderAnotherSpellingOfTheRootIsJudged pins
// #1890's review round 3 (P1), from before #1842. v1 and its fork X are
// under "./src", as a ghostship agent before v0.52.0 recorded a relative
// root, and X holds the only copy of src/b. The main line goes on to v3, and
// a full version F under "/abs/src" holds /abs/src/b, which G records
// deleted. DroppedPaths takes the two for one file, b, and returns F's
// spelling, but mentions were matched by the path as spelled, so X's copy
// was never judged.
func TestUnrecordedDrops_ACopyUnderAnotherSpellingOfTheRootIsJudged(t *testing.T) {
	under := func(m *Manifest, root string) *Manifest {
		m.SourcePath = root
		return m
	}
	v1 := under(datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("src/a", "uploads/u1/files/d1a", 1)}), "./src")
	x := under(forkVersion("x2", 2, "u1", tracked(true), []FileEntry{fileEntry("src/b", "dxb", 2)}), "./src")
	v2 := under(datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("src/a", "uploads/u2/files/d2a", 2)}), "./src")
	v3 := under(datasetVersion(3, "u2", tracked(true), []FileEntry{fileEntry("src/a", "uploads/u3/files/d3a", 3)}), "./src")
	f := under(datasetVersion(4, "", tracked(true), []FileEntry{fileEntry("/abs/src/a", "uploads/u4/files/d4a", 4),
		fileEntry("/abs/src/b", "uploads/u4/files/d4b", 4)}), "/abs/src")
	g := under(datasetVersion(5, "u4", tracked(true), nil, "/abs/src/b"), "/abs/src")
	k := under(datasetVersion(6, "u5", tracked(false), []FileEntry{fileEntry("/abs/src/c", "uploads/u6/files/d6c", 6)}), "/abs/src")
	plan, dropped := planOf(t, []*Manifest{v1, x, v2, v3, f, g, k}, 1)
	require.Equal(t, []string{"/abs/src/b"}, dropped, "X's src/b and F's /abs/src/b are one file, b")
	assert.Equal(t, dropped, plan.UnrecordedDrops(dropped), "X's copy, read on X's fork")
}

// TestUnrecordedDrops_AFullVersionContinuesTheVersionItRecordsItReplaced
// (#1890 review round 3): since v0.52.0 a full version records the version
// it continues when that is known (ReplacesManifestID), and continues it,
// though the versions below it fork. Agent A's v2 holds b, and agent B's
// x2, on a fork, holds c. A's manifest cache expires, and its cycle writes
// F in place of v2, the version the entry names, and v4 records b deleted
// with its sync tracking deletes. v2's b is excused by v4's tombstone, on
// the line F continues; x2's c, on B's fork, isn't.
func TestUnrecordedDrops_AFullVersionContinuesTheVersionItRecordsItReplaced(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
	v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("b", "uploads/u2/files/d2b", 2)})
	x2 := forkVersion("x2", 2, "u1", tracked(false), []FileEntry{fileEntry("c", "dx2c", 2)})
	f := datasetVersion(3, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3), fileEntry("b", "uploads/u3/files/d3b", 3)})
	f.ReplacesManifestID = "u2"
	v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
	v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)})
	plan, dropped := planOf(t, []*Manifest{v1, v2, x2, f, v4, v5}, 1)
	require.Equal(t, []string{"b", "c"}, dropped)
	assert.Equal(t, []string{"c"}, plan.UnrecordedDrops(dropped), "v2's b is excused on the line F continues")
}

// TestUnrecordedDrops_AFullVersionWhoseReplacedVersionIsGoneContinuesNothing
// (#1890 review round 3): F records it replaced x2, agent B's version on a
// fork off v1, which was deleted since. The versions left below F, v1 and
// A's v2, form one line, but F didn't replace its tip, so v4's tombstone
// says nothing of v1's b, which v2 reads. A record of a version the dataset
// no longer holds is a missing link, and continues nothing.
func TestUnrecordedDrops_AFullVersionWhoseReplacedVersionIsGoneContinuesNothing(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1), fileEntry("b", "uploads/u1/files/d1b", 1)})
	v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
	f := datasetVersion(3, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3), fileEntry("b", "uploads/u3/files/d3b", 3)})
	f.ReplacesManifestID = "x2" // deleted
	v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
	v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)})
	plan, dropped := planOf(t, []*Manifest{v1, v2, f, v4, v5}, 1)
	require.Equal(t, []string{"b"}, dropped)
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "v1's b, read on v2's line")
}

// TestUnrecordedDrops_ALineRunsThroughAFullVersionThatRecordsTheOneBelow
// (#1890 review round 3): two writers, one at v0.52.0 and one before. R2 is
// a full version that records it replaced v1, so the line below L3, a full
// version from before v0.52.0, which records nothing, is v1 and R2, and L3
// continues R2: v4's tombstone excuses R2's copy of b. When R2 records it
// replaced a version the dataset doesn't hold, the versions below L3 form
// no line, so L3 continues nothing, and R2's copy is read on no line that
// records it deleted.
func TestUnrecordedDrops_ALineRunsThroughAFullVersionThatRecordsTheOneBelow(t *testing.T) {
	for _, c := range []struct {
		replaces string
		want     []string
	}{
		{"u1", nil},
		{"x9", []string{"b"}},
	} {
		v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
		r2 := datasetVersion(2, "", tracked(true), []FileEntry{fileEntry("b", "uploads/u2/files/d2b", 2)})
		r2.ReplacesManifestID = c.replaces
		l3 := datasetVersion(3, "", nil, []FileEntry{fileEntry("b", "uploads/u3/files/d3b", 3)})
		v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
		v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)})
		plan := &PrunePlan{Keep: []*Manifest{v5}, Prune: []*Manifest{v4, l3, r2, v1}}
		assert.Equal(t, c.want, plan.UnrecordedDrops([]string{"b"}), "R2 replaces %s", c.replaces)
	}
}

// TestUnrecordedDrops_AFullVersionAboveAForkNumberedHigherContinuesNeither
// (#1890 review round 3): v2 builds on v1, and x3, numbered after it, builds
// on v1 too, as `upload --incremental --prev-manifest` with an older version
// numbers a version after the dataset's newest (#1652). x3 holds the only
// copy of b. The full version F, numbered 4, records nothing; the versions
// below it have distinct numbers but fork, so F continues neither tip, and
// v5's tombstone says nothing of x3's b.
// Each is pinned with F written before v0.52.0, which records nothing, and
// with F written since by a sync that recorded none (round 4).
func TestUnrecordedDrops_AFullVersionAboveAForkNumberedHigherContinuesNeither(t *testing.T) {
	for _, td := range []*bool{nil, tracked(true)} {
		v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
		v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2)})
		x3 := forkVersion("x3", 3, "u1", tracked(true), []FileEntry{fileEntry("b", "dx3b", 3)})
		f := datasetVersion(4, "", td, []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4), fileEntry("b", "uploads/u4/files/d4b", 4)})
		v5 := datasetVersion(5, "u4", tracked(true), nil, "b")
		v6 := datasetVersion(6, "u5", tracked(false), []FileEntry{fileEntry("e", "uploads/u6/files/d6e", 6)})
		plan := &PrunePlan{Keep: []*Manifest{v6}, Prune: []*Manifest{v5, f, x3, v2, v1}}
		assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "x3's b, read on x3's fork: F records %v", td != nil)
	}
}

// TestUnrecordedDrops_AFullVersionAboveTwoAtOneNumberContinuesNeither
// (#1890 review round 3): two agents under one writer id, before v0.52.0,
// each upload a full version numbered 2 when their manifest caches expire on
// the same cycle; B's, fb, holds b. A full version numbered 3, which records
// nothing, may have replaced either, so v4's tombstone says nothing of fb's
// b. Versions at one number are no single line, in either order. Since
// v0.52.0 such full versions, recording none, continue nothing (round 4).
func TestUnrecordedDrops_AFullVersionAboveTwoAtOneNumberContinuesNeither(t *testing.T) {
	for _, td := range []*bool{nil, tracked(true)} {
		v1 := datasetVersion(1, "", td, []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
		fa := forkVersion("fa", 2, "", td, []FileEntry{fileEntry("a", "dfa", 2)})
		fb := forkVersion("fb", 2, "", td, []FileEntry{fileEntry("a", "dfb", 2), fileEntry("b", "dfbb", 2)})
		f3 := datasetVersion(3, "", td, []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3), fileEntry("b", "uploads/u3/files/d3b", 3)})
		v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
		v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)})
		for _, tied := range [][]*Manifest{{fa, fb}, {fb, fa}} {
			plan := &PrunePlan{Keep: []*Manifest{v5}, Prune: []*Manifest{v4, f3, tied[0], tied[1], v1}}
			assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}),
				"fb's b, %s listed first: they record %v", tied[0].UploadID, td != nil)
		}
	}
}

// TestUnrecordedDrops_AFullVersionThatRecordsNoneContinuesNothing pins
// #1890's review round 4 (N1): two agents under one writer id. v1 holds a.
// Agent B's x2 builds on v1 and holds the only copy of b, and x3 builds on
// x2. Agent A's v2, on v1 too, was deleted. A's manifest cache entry, at an
// older schema, names no version, so its cycle writes F, a full version with
// a and b, that records none, and v5 records b deleted with A's sync
// tracking deletes; v6 is kept. The versions left below F form one line,
// B's, so F was taken to continue x3, as a full version written before
// v0.52.0 is, and v5's tombstone excused B's only copy of b. A sync since
// v0.52.0 records the version a full version continues whenever it is known,
// so one that records none continues nothing.
func TestUnrecordedDrops_AFullVersionThatRecordsNoneContinuesNothing(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(false), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
	x2 := forkVersion("x2", 2, "u1", tracked(false), []FileEntry{fileEntry("b", "dx2b", 2)})
	x3 := forkVersion("x3", 3, "x2", tracked(false), []FileEntry{fileEntry("c", "dx3c", 3)})
	f := datasetVersion(4, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u4/files/d4a", 4), fileEntry("b", "uploads/u4/files/d4b", 4)})
	v5 := datasetVersion(5, "u4", tracked(true), nil, "b")
	v6 := datasetVersion(6, "u5", tracked(false), []FileEntry{fileEntry("e", "uploads/u6/files/d6e", 6)})
	plan, dropped := planOf(t, []*Manifest{v1, x2, x3, f, v5, v6}, 1)
	require.Contains(t, dropped, "b")
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops([]string{"b"}), "x2's b, read on B's line")
}

// TestUnrecordedDrops_ALineBreaksAtAFullVersionThatRecordsNone (#1890
// review round 4, N1): F2, a full version a sync wrote since v0.52.0 that
// records none, continues nothing, so v1 and F2 are no single line, and L3,
// a full version written before v0.52.0, continues neither: v4's tombstone
// says nothing of F2's copy of b, which no version builds on.
func TestUnrecordedDrops_ALineBreaksAtAFullVersionThatRecordsNone(t *testing.T) {
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u1/files/d1a", 1)})
	f2 := datasetVersion(2, "", tracked(true), []FileEntry{fileEntry("a", "uploads/u2/files/d2a", 2), fileEntry("b", "uploads/u2/files/d2b", 2)})
	l3 := datasetVersion(3, "", nil, []FileEntry{fileEntry("a", "uploads/u3/files/d3a", 3), fileEntry("b", "uploads/u3/files/d3b", 3)})
	v4 := datasetVersion(4, "u3", tracked(true), nil, "b")
	v5 := datasetVersion(5, "u4", tracked(false), []FileEntry{fileEntry("e", "uploads/u5/files/d5e", 5)})
	plan, dropped := planOf(t, []*Manifest{v1, f2, l3, v4, v5}, 1)
	require.Equal(t, []string{"b"}, dropped)
	assert.Equal(t, []string{"b"}, plan.UnrecordedDrops(dropped), "F2's b")
}

// TestUnrecordedDrops_EachPlaceOfAPathIsJudged (#1890 review round 3, P1):
// m, under /abs/src, and o, under /other, each hold /abs/src/b, which a
// restore of m writes at b and one of o at /abs/src/b: two files, so
// DroppedPaths drops both copies, under one spelling. m's is excused by c's
// tombstone; o's line records no delete of it, and the full version p4 left
// it out. The path is unrecorded, whichever copy is listed first, and named
// once.
func TestUnrecordedDrops_EachPlaceOfAPathIsJudged(t *testing.T) {
	under := func(m *Manifest, root string) *Manifest {
		m.SourcePath = root
		return m
	}
	m := under(datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/abs/src/b", "uploads/u1/files/d1b", 1)}), "/abs/src")
	c := under(datasetVersion(2, "u1", tracked(true), nil, "/abs/src/b"), "/abs/src")
	y := under(forkVersion("y1", 1, "", tracked(true), []FileEntry{fileEntry("/other/z", "dyz", 1)}), "/other")
	o := under(forkVersion("o2", 2, "y1", tracked(true), []FileEntry{fileEntry("/abs/src/b", "dob", 2)}), "/other")
	p4 := under(forkVersion("p4", 4, "", tracked(false), []FileEntry{fileEntry("/other/q", "dpq", 4)}), "/other")
	byID := map[string]*Manifest{}
	for _, v := range []*Manifest{m, c, y, o, p4} {
		byID[v.UploadID] = v
	}
	for _, first := range [][]*Manifest{{m, o}, {o, m}} {
		plan := &PrunePlan{Keep: []*Manifest{p4}, Prune: []*Manifest{first[0], first[1], c, y}}
		dropped, err := plan.DroppedPaths(context.Background(), chainFetch(byID))
		require.NoError(t, err)
		require.Equal(t, []string{"/abs/src/b", "/other/z"}, dropped, "one spelling dropped at two places is named once")
		assert.Equal(t, dropped, plan.UnrecordedDrops(dropped), "o's copy, and y's z: %s listed first", first[0].UploadID)
	}
}

// TestUnrecordedDrops_AKeptPlaceOfAPathIsntJudged (#1890 review round 3,
// P1): m, under /abs/src, and o, under /other, each hold /abs/src/b, which a
// restore of m writes at b and one of o at /abs/src/b. c records m's deleted,
// and p, kept, builds on o and reads its copy, so only m's copy is dropped,
// and c's tombstone excuses it. o's copy, which p keeps, was judged as well:
// nothing below it records it deleted, so the prune was refused.
func TestUnrecordedDrops_AKeptPlaceOfAPathIsntJudged(t *testing.T) {
	under := func(m *Manifest, root string) *Manifest {
		m.SourcePath = root
		return m
	}
	m := under(datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/abs/src/b", "uploads/u1/files/d1b", 1)}), "/abs/src")
	c := under(datasetVersion(2, "u1", tracked(true), nil, "/abs/src/b"), "/abs/src")
	g := under(datasetVersion(3, "u2", tracked(false), []FileEntry{fileEntry("/abs/src/c", "uploads/u3/files/d3c", 3)}), "/abs/src")
	o := under(forkVersion("o1", 1, "", tracked(true), []FileEntry{fileEntry("/abs/src/b", "dob", 1)}), "/other")
	k := under(forkVersion("p2", 3, "o1", tracked(false), []FileEntry{fileEntry("/other/q", "dpq", 2)}), "/other")
	byID := map[string]*Manifest{}
	for _, v := range []*Manifest{m, c, g, o, k} {
		byID[v.UploadID] = v
	}
	plan := &PrunePlan{Keep: []*Manifest{g, k}, Prune: []*Manifest{c, m, o}}
	dropped, err := plan.DroppedPaths(context.Background(), chainFetch(byID))
	require.NoError(t, err)
	require.Equal(t, []string{"/abs/src/b"}, dropped, "m's copy; p keeps o's")
	assert.Empty(t, plan.UnrecordedDrops(dropped))
}
