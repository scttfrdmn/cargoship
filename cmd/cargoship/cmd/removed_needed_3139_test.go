package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// direct3139 is a direct version of upload id under prefix, built on prev,
// with a file at each of paths, each "name" (its own object) or
// "name=owner" (the object upload owner stored, as a compaction or a dedup
// names one).
func direct3139(prefix, id, prev string, paths ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, PreviousManifestID: prev, Prefix: prefix, Version: manifest.ManifestVersion}
	for _, p := range paths {
		name, owner, ok := strings.Cut(p, "=")
		if !ok {
			owner = id
		}
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + name, Size: 1,
			S3Key: "uploads/" + owner + "/files/" + name})
	}
	return m
}

// gone3139 is what a run that deleted each of ms, read from prefix, may have
// removed: its objects and its manifests.
func gone3139(prefix string, ms ...*manifest.Manifest) map[string]bool {
	gone := map[string]bool{}
	for _, m := range ms {
		for _, k := range slices.Concat(manifest.OwnObjectKeys(m, prefix), manifest.ManifestObjectKeys(prefix, m.UploadID)) {
			gone[k] = true
		}
	}
	return gone
}

// TestJudge_NamesWhatNeedsWhatTheRunMayHaveRemoved pins #3139 review round
// 2's rule for each version and interrupted upload stored since a run's last
// check before its deletes: judged as restore reads it, by its whole chain
// and the view of its dataset that chain merges to, it needs what the run
// may have removed when its chain runs through a version whose manifest the
// run sent a delete of, or its view reads an object the run did. One built on
// such a version needs it too, through its view, unless it replaces what that
// one reads; one whose chain can't be read can't be judged.
func TestJudge_NamesWhatNeedsWhatTheRunMayHaveRemoved(t *testing.T) {
	const p = "p"
	v1 := direct3139(p, "v1", "", "a.txt", "b.txt")
	gone := gone3139(p, v1)
	stored := []*manifest.Manifest{ // what a read finds once the deletes are done
		direct3139(p, "w1", "", "w.txt"),
		direct3139(p, "c1", "", "b.txt=v1"), // a compaction that names v1's b.txt
	}
	finals := []*manifest.Manifest{
		direct3139(p, "n1", "v1", "c.txt"),
		direct3139(p, "n2", "n1", "d.txt"),
		direct3139(p, "n3", "c1", "d.txt"),
		direct3139(p, "n4", "c1", "b.txt"), // replaces the b.txt c1 reads from v1
		direct3139(p, "n5", "w1", "e.txt"),
		direct3139(p, "n6", "u1", "e.txt"),
		direct3139(p, "n7", "", "f.txt", "a.txt=v1"),
	}
	partials := []*manifest.Manifest{direct3139(p, "i1", "v1", "g.txt"), direct3139(p, "i2", "w1", "g.txt")}
	unreadable := errors.New("AccessDenied")
	fetchOf := func(stored []*manifest.Manifest) manifest.ChainFetcher {
		return func(ctx context.Context, id string) (*manifest.Manifest, error) {
			if id == "u1" {
				return nil, unreadable
			}
			return inMemoryFetch(slices.Concat(stored, finals))(ctx, id)
		}
	}

	needs, unjudged := judge(t.Context(), p, finals, partials, gone, fetchOf(stored))
	assert.Equal(t, []neededVersion{
		{id: "n1", parent: "v1", through: "v1"},
		{id: "n2", parent: "n1", through: "v1"},
		{id: "n3", parent: "c1", reads: 1},
		{id: "n7", reads: 1},
		{id: "i1", parent: "v1", through: "v1", interrupted: true},
	}, needs)
	require.Len(t, unjudged, 1)
	assert.Equal(t, "n6", unjudged[0].UploadID)
	assert.ErrorIs(t, unjudged[0].Err, unreadable, "the read of its chain that failed is why")

	needs, unjudged = judge(t.Context(), p, finals, partials, gone3139(p, direct3139(p, "x1", "", "x.txt")),
		fetchOf(append(stored, v1)))
	assert.Empty(t, needs, "nothing needs what a run that removed nothing they read removed")
	assert.Len(t, unjudged, 1, "and one whose chain can't be read still can't be judged")
}

// TestJudge_ACleanedCopyThePruneDeletedIsWhatItRemoved pins #3139 review
// round 2: a version reads an object at its key and at every other key prune
// counts it at (namedKeysOf), the copy a resume kept under the prefix as
// path.Join cleaned it among them (manifest.CleanedCopyKey, #2126). A store
// can hold the two keys as one object, so a prune that deleted the copy may
// have deleted the object a version stored since its checks reads.
func TestJudge_ACleanedCopyThePruneDeletedIsWhatItRemoved(t *testing.T) {
	const p = "x//j"
	n := direct3139(p, "n1", "", "a.txt=o1")
	own := manifest.OwnObjectKeys(n, p)
	require.Len(t, own, 1)
	copyKey, _, ok := manifest.CleanedCopyKey(p, own[0])
	require.True(t, ok, "%s has a cleaned copy", own[0])
	require.NotEqual(t, own[0], copyKey)

	needs, unjudged := judge(t.Context(), p, []*manifest.Manifest{n}, nil, map[string]bool{copyKey: true},
		inMemoryFetch(nil))
	assert.Equal(t, []neededVersion{{id: "n1", reads: 1}}, needs, "the prune deleted %s, the copy of %s", copyKey, own[0])
	assert.Empty(t, unjudged)
}

// failingDeletes is a DeleteObjects whose every request fails, as one whose
// answer timed out does, whether S3 applied it or not.
type failingDeletes struct{ manifest.DeleteAPI }

// DeleteObjects fails.
func (failingDeletes) DeleteObjects(context.Context, *s3.DeleteObjectsInput, ...func(*s3.Options)) (*s3.DeleteObjectsOutput,
	error) {
	return nil, errors.New("cargoship-test 3139: the answer timed out")
}

// TestSentDeletes_RecordsEachKeySentWhateverTheAnswer pins that the keys a
// run may have removed are every key of every DeleteObjects it sent: a
// request that failed outright may have been applied.
func TestSentDeletes_RecordsEachKeySentWhateverTheAnswer(t *testing.T) {
	sent := &sentDeletes{DeleteAPI: failingDeletes{}}
	confirmed, _, err := deleteKeyBatches(t.Context(), sent, "b", []string{"k1", "k2"}, 0, nil)
	require.Error(t, err)
	assert.Empty(t, confirmed, "S3 confirmed nothing")
	assert.Equal(t, []string{"k1", "k2"}, sent.keys, "but both were sent")

	_, err = sent.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: aws.String("b")})
	require.Error(t, err)
	assert.Len(t, sent.keys, 2, "a request that names no key adds none")
}

// TestRemoval_RefusalNamesEachVersionAndWhatToDo pins #3139's error: it
// names each version with its URL and why it needs what the run removed, what
// still restores, and what to do. It never says to delete a version it names
// (review round 1, finding 1): a full version stores the source as it is now,
// so one named may hold the only copy of a file.
func TestRemoval_RefusalNamesEachVersionAndWhatToDo(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the delete of upload v1", by: "this delete"}
	assert.NoError(t, r.refusal(2, nil), "nothing needs it")

	err := r.refusal(2, []neededVersion{{id: "v2", parent: "v1", through: "v1"},
		{id: "v3", parent: "v2", through: "v1"}, {id: "c1", reads: 1},
		{id: "i1", parent: "v1", through: "v1", interrupted: true}})
	require.Error(t, err)
	msg := err.Error()
	for _, want := range []string{
		"the delete of upload v1 deleted 2 object(s), but 4 version(s) stored under s3://b/p since its checks before " +
			"the deletes need what it removed, counting each object it sent a delete of, whether or not S3 confirmed " +
			"it:\n",
		"  - v2 (s3://b/p/uploads/v2) builds on upload v1, whose manifest this delete removed\n",
		"  - v3 (s3://b/p/uploads/v3) builds on upload v2, whose chain runs through upload v1, whose manifest this " +
			"delete removed\n",
		"  - c1 (s3://b/p/uploads/c1) reads 1 object(s) this delete removed\n",
		"  - i1 (s3://b/p/uploads/i1) is an interrupted upload, with a partial manifest only, that builds on upload " +
			"v1, whose manifest this delete removed: a resume of it would record a version that doesn't restore\n",
		"Each version those checks saw is as they found it, and every other one stored since restores as before.",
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

// TestRemoval_AVersionItCantJudgeIsAnIncompleteCheck pins review round 1,
// finding 2, as round 2 has it: a version stored since the run's checks that
// can't be read, or whose chain can't, as a throttle, a KMS failure or a
// denial leaves it, is no version that needs what the run removed, but the
// check couldn't rule it out, so it says that, and doesn't name it among
// those that need it.
func TestRemoval_AVersionItCantJudgeIsAnIncompleteCheck(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the prune of dataset d", by: "this prune"}
	assert.NoError(t, r.unjudgedRefusal(3, nil))

	err := r.unjudgedRefusal(3, []unreadableManifest{{UploadID: "u1", Err: errors.New("SlowDown")}})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "the prune of dataset d deleted 3 object(s), but couldn't confirm that no version needs "+
		"what it removed: 1 manifest(s) stored under s3://b/p since its checks before the deletes couldn't be read")
	assert.Contains(t, msg, "  - u1 (s3://b/p/uploads/u1): SlowDown")
	assert.Contains(t, msg, "`cargoship verify --deep`")
	assert.NotContains(t, msg, "need what it removed", "it isn't named among the versions that need it")
}

// TestRemoval_CheckedWithNothingSentListsNothing pins that a run that sent no
// delete makes no listing, and ends as its deletes did.
func TestRemoval_CheckedWithNothingSentListsNothing(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", sent: &sentDeletes{}}
	assert.NoError(t, r.checked(context.Background(), nil, nil))
	failure := errors.New("deletion incomplete")
	assert.Equal(t, failure, r.checked(context.Background(), nil, failure))
}

// TestSeenOf is the IDs of the manifests and the IDs given.
func TestSeenOf(t *testing.T) {
	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true},
		seenOf([]*manifest.Manifest{{UploadID: "a"}, {UploadID: "b"}}, "c"))
	r := removal{seen: seenOf(nil, "a")}
	assert.Equal(t, []string{"b"}, r.unseen([]string{"a", "b"}))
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
