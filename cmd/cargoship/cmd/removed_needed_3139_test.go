package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunked3139 is a version of upload id under prefix p, built on prev, with
// the chunks keys.
func chunked3139(id, prev string, keys ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, PreviousManifestID: prev, Prefix: "p"}
	for i, k := range keys {
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: i, S3Key: k})
	}
	return m
}

// TestRemoval_NeedingNamesWhatNeedsTheRemovedObjects pins the rule of
// #3139's check after a delete or a prune: a version whose own entries name
// an object it deleted needs what it removed, and so does each version whose
// chain runs through a version it removed, through one of those, or through
// one it was let strand, however far down (review round 1, finding 3), and an
// interrupted upload's partial manifest counts as a version does (finding 5).
// The removed versions aren't named, nor those the run was let strand or go
// past unread.
func TestRemoval_NeedingNamesWhatNeedsTheRemovedObjects(t *testing.T) {
	const prefix = "p"
	gone := chunked3139("v1", "", "p/uploads/v1/shard-0/chunk-0.tar.zst")
	keys := manifest.OwnObjectKeys(gone, prefix)
	require.NotEmpty(t, keys)
	finals := []*manifest.Manifest{
		gone,
		chunked3139("v2", "v1", "p/uploads/v2/shard-0/chunk-0.tar.zst"),
		chunked3139("v3", "v2"),
		chunked3139("c1", "", keys...), // a compaction, or a copy, that names v1's chunk
		chunked3139("c2", "c1"),        // built on c1: its chain is whole, and reads v1's chunk through c1
		chunked3139("w1", "", "p/uploads/w1/shard-0/chunk-0.tar.zst"),
		chunked3139("w2", "w1"),
	}
	partials := []*manifest.Manifest{chunked3139("i1", "v2")}

	for _, c := range []struct {
		name string
		r    removal
		keys []string
		want []neededVersion
	}{
		{"each that needs it, however far down", removal{prefix: prefix, ids: []string{"v1"}}, keys, []neededVersion{
			{id: "c1", named: 1}, {id: "v2", on: "v1"}, {id: "c2", on: "c1"}, {id: "v3", on: "v2"},
			{id: "i1", on: "v2", interrupted: true}}},
		{"through the ones it was let strand, not those", removal{prefix: prefix, ids: []string{"v1"},
			stranded: []string{"v2", "c1"}}, keys, []neededVersion{
			{id: "v3", on: "v2"}, {id: "i1", on: "v2", interrupted: true}, {id: "c2", on: "c1"}}},
		{"none it was let go past unread", removal{prefix: prefix, ids: []string{"v1"},
			unread: []unreadableManifest{{UploadID: "v3"}, {UploadID: "i1"}}}, keys, []neededVersion{
			{id: "c1", named: 1}, {id: "v2", on: "v1"}, {id: "c2", on: "c1"}}},
		{"none when nothing builds on it or names it", removal{prefix: prefix, ids: []string{"x1"}},
			[]string{"p/uploads/x1/shard-0/chunk-0.tar.zst"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.r.needing(finals, partials, c.keys))
		})
	}
}

// TestBuiltOn_AVersionNamedAndBuiltOnGetsBoth: a version that names a removed
// object and builds on a removed version is named once, with both.
func TestBuiltOn_AVersionNamedAndBuiltOnGetsBoth(t *testing.T) {
	all := []*manifest.Manifest{chunked3139("v2", "v1"), chunked3139("v3", "v2")}
	got := builtOn(all, []neededVersion{{id: "v2", named: 2}}, []string{"v1"})
	assert.Equal(t, []neededVersion{{id: "v2", on: "v1", named: 2}, {id: "v3", on: "v2"}}, got)
}

// TestStrandedBy_TheVersionsBuiltOnAStrandedOneAreStrandedToo pins that the
// versions delete --allow-dependents lets it strand are the ones its re-check
// names and each it read that builds on one of those: a version built on an
// upload that reuses the target's objects doesn't restore either, and it was
// there before the deletes, so the check after them doesn't name it.
func TestStrandedBy_TheVersionsBuiltOnAStrandedOneAreStrandedToo(t *testing.T) {
	g := &deleteGuard{deps: []string{"d1"}, refs: []string{"r1"}, all: []*manifest.Manifest{
		chunked3139("d1", "v1"), chunked3139("r1", ""), chunked3139("c1", "r1"), chunked3139("c2", "c1"),
		chunked3139("d2", "d1"), chunked3139("w1", "")}}
	assert.Equal(t, []string{"d1", "r1", "d2", "c1", "c2"}, strandedBy(g))
	assert.Empty(t, strandedBy(&deleteGuard{all: g.all}), "nothing stranded")
}

// TestRemoval_RefusalNamesEachVersionAndWhatToDo pins #3139's error: it
// names each version with its URL and why it needs what the run removed, what
// still restores, the versions --allow-dependents let it strand, and what to
// do. It never says to delete a version it names (review round 1, finding 1):
// a full version stores the source as it is now, so one named may hold the
// only copy of a file.
func TestRemoval_RefusalNamesEachVersionAndWhatToDo(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the delete of upload v1", by: "this delete", ids: []string{"v1"},
		stranded: []string{"s1"}}
	assert.NoError(t, r.refusal(2, nil), "nothing needs it")

	err := r.refusal(2, []neededVersion{{id: "v2", on: "v1"}, {id: "v3", on: "v2", named: 2}, {id: "c1", named: 1},
		{id: "c2", on: "s1"}, {id: "i1", on: "v2", interrupted: true}})
	require.Error(t, err)
	msg := err.Error()
	for _, want := range []string{
		"the delete of upload v1 deleted 2 object(s), but 5 version(s) under s3://b/p that its checks before the " +
			"deletes didn't name need what it removed:\n",
		"  - v2 (s3://b/p/uploads/v2) builds on upload v1, whose objects this delete removed\n",
		"  - v3 (s3://b/p/uploads/v3) builds on upload v2, which is named here, and names 2 object(s) this delete removed\n",
		"  - c1 (s3://b/p/uploads/c1) names 1 object(s) this delete removed\n",
		"  - c2 (s3://b/p/uploads/c2) builds on upload s1, which --allow-dependents let this delete strand\n",
		"  - i1 (s3://b/p/uploads/i1) is an interrupted upload, with a partial manifest only, that builds on upload v2",
		"Every other version there restores as before, but s1, which --allow-dependents let it strand.",
		"`cargoship sync --force`",
		"Keep the versions named here.",
		"`cargoship verify --deep`",
		"Remove one only once the source or a newer version holds what it stored.",
		"/PREFIX/uploads/",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "cargoship delete", "it never says to delete a version it names")
}

// TestRemoval_AnUnreadableManifestIsAnIncompleteCheck pins review round 1,
// finding 2: a manifest the listing after the deletes can't read, as a
// throttle, a KMS failure or a denial leaves it, is no version that needs
// what the run removed, but the check couldn't rule it out, so it says that,
// and doesn't name it among those that need it. One the run was let go past
// unread, and the run's own, aren't named.
func TestRemoval_AnUnreadableManifestIsAnIncompleteCheck(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the prune of dataset d", by: "this prune", ids: []string{"v1"},
		unread: []unreadableManifest{{UploadID: "u0"}}}
	assert.NoError(t, r.unreadableRefusal(3, nil))
	assert.NoError(t, r.unreadableRefusal(3, []unreadableManifest{{UploadID: "u0"}, {UploadID: "v1"}}))

	err := r.unreadableRefusal(3, []unreadableManifest{{UploadID: "u1", Err: errors.New("SlowDown")},
		{UploadID: "u0", Err: errors.New("AccessDenied")}})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "the prune of dataset d deleted 3 object(s), but couldn't confirm that no version needs "+
		"what it removed: 1 manifest(s) under s3://b/p couldn't be read")
	assert.Contains(t, msg, "  - u1 (s3://b/p/uploads/u1): SlowDown")
	assert.NotContains(t, msg, "u0")
	assert.Contains(t, msg, "`cargoship verify --deep`")
	assert.NotContains(t, msg, "need what it removed:", "it isn't named among the versions that need it")
}

// TestRemoval_CheckedWithNothingDeletedListsNothing pins that a run that
// deleted nothing makes no listing, and ends as its deletes did.
func TestRemoval_CheckedWithNothingDeletedListsNothing(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", ids: []string{"v1"}}
	assert.NoError(t, r.checked(context.Background(), nil, nil))
	failure := errors.New("deletion incomplete")
	assert.Equal(t, failure, r.checked(context.Background(), nil, failure))
}

// TestPrintDeleteOutcome_SaysWhenAVersionNeedsWhatItRemoved pins delete's
// outcome line: incomplete, done, or, when a version stored while it ran
// needs what it removed (#3139), not "Deletion complete!".
func TestPrintDeleteOutcome_SaysWhenAVersionNeedsWhatItRemoved(t *testing.T) {
	needed := errors.New("needed")
	for _, c := range []struct {
		name         string
		left         int
		needed       error
		want, absent string
	}{
		{"done", 0, nil, "✅ Deletion complete!", "Deleted, but"},
		{"a version needs what it removed", 0, needed, "⛔ Deleted, but a version stored while the delete ran", "Deletion complete"},
		{"incomplete", 1, needed, "⚠️  Deletion incomplete: 1 object(s) could not be deleted", "Deleted, but"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := captureStdout(t, func() { printDeleteOutcome(c.left, nil, c.needed) })
			assert.Contains(t, out, c.want)
			assert.NotContains(t, out, c.absent)
		})
	}
}

// TestPrintPruneOutcome_SaysWhetherTheDeletesWereDone pins prune's outcome
// line (#2015): a failed delete doesn't say the versions are pruned.
func TestPrintPruneOutcome_SaysWhetherTheDeletesWereDone(t *testing.T) {
	var b strings.Builder
	printPruneOutcome(&b, 2, 5, 5, nil)
	assert.Equal(t, "✅ Pruned 2 version(s); deleted 5 object(s).\n", b.String())
	b.Reset()
	printPruneOutcome(&b, 2, 3, 5, errors.New("throttled"))
	assert.Equal(t, "⚠️  Prune incomplete: deleted 3 of 5 object(s); the error names the rest.\n", b.String())
}

// TestUploadIDsOf returns each version's upload ID, in order.
func TestUploadIDsOf(t *testing.T) {
	assert.Equal(t, []string{"b", "a"}, uploadIDsOf([]*manifest.Manifest{{UploadID: "b"}, {UploadID: "a"}}))
	assert.Empty(t, uploadIDsOf(nil))
}
