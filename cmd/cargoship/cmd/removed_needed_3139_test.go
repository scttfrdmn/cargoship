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
// #3139's check after a delete or a prune: a version whose chain runs through
// a version it removed, directly or through another version, and one whose
// own entries name an object it deleted, need what it removed, and so may an
// unreadable one. The removed versions aren't named, nor those the run was
// let strand or go past unread.
func TestRemoval_NeedingNamesWhatNeedsTheRemovedObjects(t *testing.T) {
	const prefix = "p"
	gone := chunked3139("v1", "", "p/uploads/v1/shard-0/chunk-0.tar.zst")
	removedKeys := manifest.OwnObjectKeys(gone, prefix)
	require.NotEmpty(t, removedKeys)
	child := chunked3139("v2", "v1", "p/uploads/v2/shard-0/chunk-0.tar.zst")
	grandchild := chunked3139("v3", "v2")
	compacted := chunked3139("c1", "", removedKeys...)
	whole := chunked3139("w1", "", "p/uploads/w1/shard-0/chunk-0.tar.zst")
	all := []*manifest.Manifest{gone, child, grandchild, compacted, whole}
	unreadable := []unreadableManifest{{UploadID: "u1", Err: errors.New("AccessDenied")}}

	for _, c := range []struct {
		name string
		r    removal
		want []neededVersion
	}{
		{"each version that needs it", removal{ids: []string{"v1"}, keys: removedKeys}, []neededVersion{
			{id: "v2", on: "v1"}, {id: "v3", on: "v1"}, {id: "c1", named: 1}, {id: "u1", err: unreadable[0].Err}}},
		{"none it was let strand or go past unread", removal{ids: []string{"v1"}, keys: removedKeys,
			stranded: []string{"v2", "c1"}, unread: unreadable}, []neededVersion{{id: "v3", on: "v1"}}},
		{"none when nothing builds on it or names it", removal{ids: []string{"w1"},
			keys: manifest.OwnObjectKeys(whole, prefix), unread: unreadable}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, c.r.needing(all, unreadable, prefix))
		})
	}
}

// TestRemoval_RefusalNamesEachVersionAndTheRecovery pins #3139's error: it
// names each version with its URL and why it needs what the run removed, what
// still restores, the versions --allow-dependents let it strand, and how to
// back the files up again.
func TestRemoval_RefusalNamesEachVersionAndTheRecovery(t *testing.T) {
	r := removal{what: "the delete of upload v1", by: "this delete", ids: []string{"v1"}, keys: []string{"k1", "k2"},
		stranded: []string{"s1"}}
	assert.NoError(t, r.refusal("b", "p", nil), "nothing needs it")

	err := r.refusal("b", "p", []neededVersion{
		{id: "v2", on: "v1"}, {id: "v3", on: "v1", named: 2}, {id: "c1", named: 1},
		{id: "u1", err: errors.New("AccessDenied")}})
	require.Error(t, err)
	msg := err.Error()
	for _, want := range []string{
		"the delete of upload v1 deleted 2 object(s), but 4 version(s) stored under s3://b/p while it ran may not restore now",
		"v2 (s3://b/p/uploads/v2) builds on upload v1, whose objects this delete removed\n",
		"v3 (s3://b/p/uploads/v3) builds on upload v1, whose objects this delete removed, and names 2 object(s) it removed",
		"c1 (s3://b/p/uploads/c1) names 1 object(s) this delete removed",
		"u1 (s3://b/p/uploads/u1) can't be read (AccessDenied), so whether it needs what this delete removed is unknown",
		"Every other version there restores as before, but s1, which --allow-dependents let it strand.",
		"`cargoship sync --force`",
		"`cargoship delete` of its URL",
	} {
		assert.Contains(t, msg, want)
	}
}

// TestCheckRemovedUnneeded_NothingDeletedListsNothing pins that a run that
// deleted nothing makes no listing: nothing it removed can be needed.
func TestCheckRemovedUnneeded_NothingDeletedListsNothing(t *testing.T) {
	assert.NoError(t, checkRemovedUnneeded(context.Background(), nil, nil, "b", "p", removal{ids: []string{"v1"}}))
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
