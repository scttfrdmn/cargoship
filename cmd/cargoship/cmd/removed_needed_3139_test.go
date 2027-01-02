package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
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

// after3139 is ms as the check after the deletes lists them, each final, or
// partial.
func after3139(partial bool, ms ...*manifest.Manifest) []afterManifest {
	out := make([]afterManifest, 0, len(ms))
	for _, m := range ms {
		out = append(out, afterManifest{m: m, partial: partial})
	}
	return out
}

// TestJudge_NamesWhatNeedsWhatTheRunMayHaveRemoved pins #3139 review round
// 2's rule for each version and interrupted upload new or changed since a
// run's last check before its deletes: judged as restore reads it, by its
// whole chain and the view of its dataset that chain merges to, it needs what
// the run may have removed when its chain runs through a version whose
// manifest the run sent a delete of, or its view reads an object the run did.
// One built on such a version needs it too, through its view, unless it
// replaces what that one reads; one whose chain can't be read can't be judged.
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
	listed := slices.Concat(after3139(false, finals...), after3139(true, direct3139(p, "i1", "v1", "g.txt"),
		direct3139(p, "i2", "w1", "g.txt"), direct3139(p, "i3", "u1", "g.txt")))
	unreadable := errors.New("AccessDenied")
	fetchOf := func(stored []*manifest.Manifest) manifest.ChainFetcher {
		return func(ctx context.Context, id string) (*manifest.Manifest, error) {
			if id == "u1" {
				return nil, unreadable
			}
			return inMemoryFetch(slices.Concat(stored, finals))(ctx, id)
		}
	}

	needs, unjudged := judge(t.Context(), p, listed, gone, fetchOf(stored))
	assert.Equal(t, []neededVersion{
		{id: "n1", parent: "v1", through: "v1"},
		{id: "n2", parent: "n1", through: "v1"},
		{id: "n3", parent: "c1", reads: 1},
		{id: "n7", reads: 1},
		{id: "i1", parent: "v1", through: "v1", interrupted: true},
	}, needs)
	require.Len(t, unjudged, 2)
	assert.Equal(t, "n6", unjudged[0].id)
	assert.False(t, unjudged[0].partial)
	assert.ErrorIs(t, unjudged[0].err, unreadable, "the read of its chain that failed is why")
	assert.Equal(t, unjudgedUpload{id: "i3", partial: true, err: unjudged[1].err}, unjudged[1],
		"an interrupted upload it can't judge is said to be one")

	needs, unjudged = judge(t.Context(), p, listed, gone3139(p, direct3139(p, "x1", "", "x.txt")),
		fetchOf(append(stored, v1)))
	assert.Empty(t, needs, "nothing needs what a run that removed nothing they read removed")
	assert.Len(t, unjudged, 2, "and one whose chain can't be read still can't be judged")
}

// TestCheckedBefore_NewOrChanged pins #3139 review round 3's widened rule:
// the check after the deletes judges each manifest it lists that is new or
// changed since the last check before them, by upload ID, kind and where it
// was read from, with its ETag, not by upload ID alone. A version that check
// saw that a prune, a balance or a stamp stored again since, or an
// interrupted upload a resume finished since, is judged again; one stored at
// the same key with the same ETag isn't. A partial manifest's read gives no
// ETag, so one is compared by what it records.
func TestCheckedBefore_NewOrChanged(t *testing.T) {
	const p = "p"
	src := func(id, etag string) manifest.ManifestSource {
		return manifest.ManifestSource{Key: manifest.UploadKey(p, id, manifest.ManifestFileNameGZ), ETag: etag}
	}
	same, restamped, rekeyed, untagged, unseen, finished :=
		direct3139(p, "same", ""), direct3139(p, "restamped", ""), direct3139(p, "rekeyed", ""),
		direct3139(p, "untagged", ""), direct3139(p, "unseen", ""), direct3139(p, "finished", "v1")
	keptPartial, grownPartial, newPartial :=
		direct3139(p, "kept", "v1", "a.txt"), direct3139(p, "grown", "v1", "a.txt"), direct3139(p, "new", "v1")
	b := checkedBefore{
		finals: map[string]manifest.ManifestSource{"same": src("same", `"e1"`), "restamped": src("restamped", `"e1"`),
			"rekeyed": src("rekeyed", `"e1"`), "untagged": src("untagged", "")},
		partials: map[string]*manifest.Manifest{"kept": direct3139(p, "kept", "v1", "a.txt"),
			"grown": direct3139(p, "grown", "v1"), "finished": direct3139(p, "finished", "v1")},
		passed: map[string]bool{"allowed": true},
	}
	now := map[string]manifest.ManifestSource{"same": src("same", `"e1"`), "restamped": src("restamped", `"e2"`),
		"rekeyed":  {Key: manifest.UploadKey(p, "rekeyed", manifest.ManifestFileName), ETag: `"e1"`},
		"untagged": src("untagged", ""), "unseen": src("unseen", `"e1"`), "finished": src("finished", `"e3"`)}

	got := b.newOrChanged([]*manifest.Manifest{same, restamped, rekeyed, untagged, unseen, finished}, now,
		[]*manifest.Manifest{keptPartial, grownPartial, newPartial})
	assert.Equal(t, slices.Concat(after3139(false, restamped, rekeyed, untagged, unseen, finished),
		after3139(true, grownPartial, newPartial)), got)
	assert.Equal(t, []string{"a", "b"}, b.unpassed([]string{"a", "allowed", "b"}), "one it was let past isn't read")
}

// TestVanished pins which listed interrupted uploads a read found gone: those
// it neither read nor couldn't read, whose final manifest the check reads
// then (#3139 review round 3, removal.promoted).
func TestVanished(t *testing.T) {
	assert.Equal(t, []string{"c"}, vanished([]string{"a", "b", "c"}, []*manifest.Manifest{{UploadID: "a"}},
		[]unreadableManifest{{UploadID: "b"}}))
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

	needs, unjudged := judge(t.Context(), p, after3139(false, n), map[string]bool{copyKey: true}, inMemoryFetch(nil))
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
// it judged and what it can't see, and what to do. It never says to delete a
// version it names (review round 1, finding 1): a full version stores the
// source as it is now, so one named may hold the only copy of a file. An
// interrupted upload restores nothing, so it says how to delete one once a
// full version holds its files.
//
// Review round 3, finding 3: it claimed "every other one stored since
// restores as before", which a version stored after its listing belies.
func TestRemoval_RefusalNamesEachVersionAndWhatToDo(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the delete of upload v1", by: "this delete"}
	assert.NoError(t, r.refusal(2, nil, 0), "nothing needs it")

	err := r.refusal(2, []neededVersion{{id: "v2", parent: "v1", through: "v1"},
		{id: "v3", parent: "v2", through: "v1"}, {id: "c1", reads: 1},
		{id: "i1", parent: "v1", through: "v1", interrupted: true}}, 0)
	require.Error(t, err)
	msg := err.Error()
	for _, want := range []string{
		"the delete of upload v1 deleted 2 object(s), but 4 version(s) or interrupted upload(s) under s3://b/p, " +
			"stored or stored again since its checks before the deletes, need what it removed, counting each object " +
			"it sent a delete of, whether or not S3 confirmed it:\n",
		"  - v2 (s3://b/p/uploads/v2) builds on upload v1, whose manifest this delete removed\n",
		"  - v3 (s3://b/p/uploads/v3) builds on upload v2, whose chain runs through upload v1, whose manifest this " +
			"delete removed\n",
		"  - c1 (s3://b/p/uploads/c1) reads 1 object(s) this delete removed\n",
		"  - i1 (s3://b/p/uploads/i1) is an interrupted upload, with a partial manifest only, that builds on upload " +
			"v1, whose manifest this delete removed: no resume of it can record a version that restores\n",
		"Of the others this check listed, none stored or stored again since its checks before the deletes needs " +
			"it, and those checks judged the rest. This check can't see a version or an interrupted upload whose manifest is " +
			"stored after its listing, and may miss one stored while it lists: nothing keeps one from being stored " +
			"while a delete or a prune runs, and the fence that will is planned (#3112).",
		"`cargoship sync --force`",
		"Keep the versions named here.",
		"`cargoship verify --deep`",
		"Remove one only once the source or a newer version holds what it stored.",
		"Don't resume an interrupted upload named here. An interrupted upload has a partial manifest only, so " +
			"nothing restores from it, and verify can't check it. Store its files in full from the machine that ran " +
			"it (`cargoship sync --force`, or the upload, without --incremental), and then `cargoship delete` of its " +
			"URL removes what it stored, once nothing of it is newer than 5 minutes.",
		"/PREFIX/uploads/",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "restores as before", "it doesn't claim what it can't see")

	err = r.refusal(2, []neededVersion{{id: "v2", parent: "v1", through: "v1"}}, 0)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "cargoship delete", "naming versions only, it never says to delete one")
	assert.NotContains(t, err.Error(), "  4. ")
}

// TestRemoval_RefusalBesideOnesItCouldntJudgeSaysSo pins #3147 review round
// 4, finding 3: checked joins the refusal with unjudgedRefusal, so an error
// that said none of the others needs what was removed then named some it
// couldn't judge. Beside those, it speaks only of the others it could judge.
func TestRemoval_RefusalBesideOnesItCouldntJudgeSaysSo(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the delete of upload v1", by: "this delete"}
	err := r.refusal(2, []neededVersion{{id: "v2", parent: "v1", through: "v1"}}, 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Of the others this check listed and could judge, none stored or stored again "+
		"since its checks before the deletes needs it, and those checks judged the rest; 1 it couldn't judge are "+
		"named below.")
	assert.NotContains(t, err.Error(), "Of the others this check listed, none")
}

// TestRemoval_AVersionItCantJudgeIsAnIncompleteCheck pins review round 1,
// finding 2, as rounds 2 and 3 have it: a version or an interrupted upload
// new or changed since the run's checks that can't be read, or whose chain
// can't, as a throttle, a KMS failure or a denial leaves it, is no version
// that needs what the run removed, but the check couldn't rule it out, so it
// says that, and doesn't name it among those that need it. verify reads a
// final manifest only, so it says what to do about an interrupted upload
// instead (review round 3, finding 4).
func TestRemoval_AVersionItCantJudgeIsAnIncompleteCheck(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the prune of dataset d", by: "this prune"}
	assert.NoError(t, r.unjudgedRefusal(3, nil))

	err := r.unjudgedRefusal(3, []unjudgedUpload{{id: "u1", err: errors.New("SlowDown")},
		{id: "i1", partial: true, err: errPartialGone}})
	require.Error(t, err)
	msg := err.Error()
	for _, want := range []string{
		"the prune of dataset d deleted 3 object(s), but couldn't confirm that no version needs what it removed: " +
			"2 upload(s) under s3://b/p, stored or stored again since its checks before the deletes, couldn't be " +
			"read, or their chains couldn't",
		"  - u1 (s3://b/p/uploads/u1): SlowDown\n",
		"  - i1 (s3://b/p/uploads/i1), an interrupted upload: its partial manifest is gone, and no final manifest " +
			"is stored\n",
		"then run `cargoship verify --deep` on each version named here. " + goneRemedy(),
		"the fence that will is planned (#3112).",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "need what it removed", "it isn't named among the versions that need it")

	assert.NotContains(t, msg, interruptedRemedy(), "i1 has no partial manifest now")

	err = r.unjudgedRefusal(3, []unjudgedUpload{{id: "i2", partial: true, err: errors.New("SlowDown")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Don't resume an interrupted upload named here: it may need what was removed. "+
		interruptedRemedy())
	assert.NotContains(t, err.Error(), goneRemedy())

	err = r.unjudgedRefusal(3, []unjudgedUpload{{id: "u1", err: errors.New("SlowDown")}})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "cargoship delete", "naming versions only, it never says to delete one")
}

// TestRemedies_NameTheWaitDeleteApplies pins #3147 review round 4, finding 1:
// each remedy names the wait the delete it advises applies, from its
// constant: an interrupted upload, with a partial manifest, waits
// interruptedQuietPeriod, and one whose partial manifest is gone, which
// delete takes as an upload that saved none, orphanQuietPeriod.
func TestRemedies_NameTheWaitDeleteApplies(t *testing.T) {
	assert.Contains(t, interruptedRemedy(), "once nothing of it is newer than 5 minutes.")
	assert.Contains(t, goneRemedy(), "once nothing of it is newer than 15 minutes.")
	assert.Equal(t, "15 minutes", waitOf(orphanQuietPeriod))
}

// TestRemoval_UnlistedRootedRootStopsAsDeleteStops pins #3147 review round
// 7, finding 1: the check took every failed listing of a rooted root of an
// interrupted upload whose partial manifest is gone as what it couldn't
// judge, S3's refusal to a role whose policy covers only p/* too, and said to
// run `cargoship delete`, which S3 refuses the same. It stops where delete
// stops (rootedOrphanProbe.stop): on S3's refusal only when something says
// a release that stored there stored the upload, and then it names each
// permission delete's listings there take; on any other failure, to fix it.
func TestRemoval_UnlistedRootedRootStopsAsDeleteStops(t *testing.T) {
	const newID = "20261231-0123456789abcdef" // the shape each release since v0.51.0 makes
	denied := &rootedListing{root: "/p/uploads/" + newID + "/",
		err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}}
	slow := &rootedListing{root: "/p/uploads/" + newID + "/", err: &smithy.GenericAPIError{Code: "SlowDown"}}
	versions := []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}
	r := removal{bucket: "b", prefix: "p"}

	assert.Nil(t, (&rootedOrphanProbe{open: []*rootedListing{denied}}).stop("b", newID, versions),
		"S3's refusal, and nothing says a release that stored there stored it: delete goes on, and so does the check")
	assert.Nil(t, (&rootedOrphanProbe{}).stop("b", newID, versions))

	f := (&rootedOrphanProbe{open: []*rootedListing{slow}}).stop("b", newID, versions)
	require.NotNil(t, f, "a failure but S3's refusal stops delete")
	assert.Empty(t, f.why)
	err := r.unlisted(newID, f)
	require.ErrorIs(t, err, errPartialGone, "the advice on an upload whose partial manifest is gone follows")
	assert.Contains(t, err.Error(), "whether multipart uploads of it are open under s3://b//p/uploads/"+newID+"/, "+
		"where a release before v0.52.0 stored an upload to s3://b//p, can't be told: the listing there failed (")
	assert.Contains(t, err.Error(), "`cargoship delete` of it can't tell either, so first fix the listing "+
		"(permissions, throttling)")

	// A version records the prefix "/p", so a release before v0.44.0 may
	// have left one open there: delete stops on S3's refusal, and the check
	// names the permissions its listings there take. (No ID is judged by its
	// shape any more, #3166.)
	denied.root = "/p/uploads/u/"
	recordsRooted := []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion, Prefix: "/p"}}
	f = (&rootedOrphanProbe{open: []*rootedListing{denied}}).stop("b", "u", recordsRooted)
	require.NotNil(t, f)
	assert.Contains(t, f.why, `upload a records the prefix "/p"`)
	err = r.unlisted("u", f)
	require.ErrorIs(t, err, errPartialGone)
	assert.Contains(t, err.Error(), `, and such a release may have left one open, as upload a records the prefix "/p"`)
	assert.Contains(t, err.Error(), "`cargoship delete` of it can't tell either, so first allow it "+
		"s3:ListBucketMultipartUploads on the bucket b, and s3:ListBucket on each of the prefixes /p/uploads/u/, "+
		"/p//uploads/u/, which it lists for what an earlier release stored of the upload")
	assert.Equal(t, []string{"/p/uploads/u/", "/p//uploads/u/"}, rootedOrphanRoots("p", "u"))

	// Round 8: under a prefix path.Join changes, delete lists the root it
	// cleans to as well (notStoredRoots), so the list names it.
	r.prefix = "a//b"
	err = r.unlisted("u", f)
	rooted, cleaned := notStoredRoots("a//b", "u")
	require.Equal(t, "a/b/uploads/u/", cleaned)
	assert.Contains(t, err.Error(), "s3:ListBucket on each of the prefixes "+strings.Join(rooted, ", ")+", "+cleaned+
		", which it lists")
}

// TestRemoval_ListAdviceChecksEveryVersionAndInterruptedUpload pins #3139
// review round 3, finding 4: once the listing after the deletes fails, the
// check can't tell which versions were stored since, so its advice lists every
// upload there, as listUploadIDs tells versions from interrupted uploads, and
// checks every version, a fork of an older one too, and says what to do about
// each interrupted upload, which verify can't check. It named the newest
// version of each dataset only, which misses a fork.
func TestRemoval_ListAdviceChecksEveryVersionAndInterruptedUpload(t *testing.T) {
	r := removal{bucket: "b", prefix: "p/q"}
	assert.Equal(t, "Once S3 lists it, list every upload there, as `aws s3 ls s3://b/p/q/ --recursive` does: "+
		"each uploads/<id>/ that holds manifest.json.gz, manifest.json, manifest.encrypted.json.gz or "+
		"manifest.encrypted.json is a version, and each that holds only manifest.partial.json.gz or "+
		"manifest.partial.encrypted.json.gz is an interrupted upload. Run `cargoship verify --deep "+
		"s3://b/p/q/uploads/<id>` on each version, every fork and older version too, as this check can't tell which "+
		"were stored since. Don't resume an interrupted upload: it may need what was removed. "+interruptedRemedy(),
		r.listAdvice())
	for _, name := range []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName} {
		assert.True(t, isFinalManifestName(name), "%s is a version's, as listUploadIDs reads it", name)
	}
	for _, name := range []string{manifest.PartialManifestFileNameGZ, manifest.PartialEncryptedManifestFileNameGZ} {
		assert.True(t, isPartialManifestName(name), "%s is an interrupted upload's, as listUploadIDs reads it", name)
	}
}

// TestRemoval_CheckedWithNothingSentListsNothing pins that a run that sent no
// delete makes no listing, and ends as its deletes did.
func TestRemoval_CheckedWithNothingSentListsNothing(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", sent: &sentDeletes{}}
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
