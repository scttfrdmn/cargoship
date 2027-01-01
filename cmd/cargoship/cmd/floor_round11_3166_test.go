package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3166 review round 11. Item 1: each resume refuses a head the format floor
// refuses. Item 2: no nested upload root is deleted past a manifest there a
// later release wrote, --allow-nested-uploads included. Item 3: a message
// whose own step supersedes an item's way on shows that item's fact only.

// belowPartial3166 is the reader's refusal of upload id's partial manifest as
// a release before v0.58.0 wrote it, as the partial read gives it.
func belowPartial3166(t *testing.T, id string) error {
	t.Helper()
	_, err := manifest.FromJSON([]byte(`{"version":"2.3","upload_id":"` + id + `","required_features":[]}`))
	require.ErrorIs(t, err, floor.ErrBelow)
	return floor.PartialManifestRefusal(fmt.Errorf("partial manifest s3://b/p/uploads/%s/%s can't be read: %w", id,
		manifest.PartialManifestFileNameGZ, err))
}

// TestFloorRefusals_TheCheckAfterTheDeletesShowsAPartialsFactUnderItsDontResume
// pins item 3: the check after a delete's or a prune's deletes says not to
// resume an interrupted upload it names, and a partial manifest a release
// before v0.58.0 wrote said to finish that upload, with
// `cargoship resume <upload-id>`, in the same message. The step supersedes
// that way on, so the partial shows its fact only; a later release's
// partial keeps its way on, to upgrade.
func TestFloorRefusals_TheCheckAfterTheDeletesShowsAPartialsFactUnderItsDontResume(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the prune of dataset d", by: "this prune"}
	laterPartial := func(id string) unjudgedUpload {
		return unjudgedUpload{id: id, partial: true, err: laterManifest3166(t, id)}
	}
	belowPartial := func(id string) unjudgedUpload {
		return unjudgedUpload{id: id, partial: true, err: belowPartial3166(t, id)}
	}
	const dontResume = "Don't resume an interrupted upload named here: it may need what was removed."
	const takesFlag = "That delete takes --allow-unreadable for one a release before v0.58.0 wrote"
	const upgraded = "Run that delete with the upgraded cargoship"

	for _, tc := range []struct {
		name      string
		unjudged  []unjudgedUpload
		ways      []string
		want, not []string
	}{
		{name: "a pre-floor partial", unjudged: []unjudgedUpload{belowPartial("i1")},
			want: []string{takesFlag}, not: []string{upgraded}},
		{name: "two pre-floor partials", unjudged: []unjudgedUpload{belowPartial("i1"), belowPartial("i2")},
			want: []string{takesFlag}, not: []string{upgraded}},
		{name: "a later release's partial", unjudged: []unjudgedUpload{laterPartial("l1")},
			ways: []string{floor.NewerWayOn}, want: []string{upgraded}, not: []string{takesFlag}},
		{name: "a pre-floor partial beside a later release's version",
			unjudged: []unjudgedUpload{belowPartial("i1"), {id: "l1", err: laterManifest3166(t, "l1")}},
			ways:     []string{floor.NewerWayOn}, want: []string{upgraded}, not: []string{takesFlag}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := r.unjudgedRefusal(3, tc.unjudged)
			require.Error(t, err)
			msg := err.Error()
			t.Log(msg)
			floortest.AssertEachWayOnOnce(t, msg, append([]string{dontResume, interruptedRemedy()}, tc.ways...)...)
			assert.NotContains(t, msg, floor.PartialManifestWayOn, "the step supersedes finishing the upload")
			assert.NotContains(t, msg, "`cargoship resume")
			assert.NotContains(t, msg, "`cargoship upload --resume`")
			assert.NotContains(t, msg, "Fix what stops", "the floor refused each one")
			for _, u := range tc.unjudged {
				if errors.Is(u.err, floor.ErrBelow) {
					assert.Contains(t, msg, "  - "+u.id+" (s3://b/p/uploads/"+u.id+"), an interrupted upload: "+
						floor.Fact(u.err)+"\n", "it keeps its fact")
				}
			}
			for _, want := range tc.want {
				assert.Contains(t, msg, want)
			}
			for _, not := range tc.not {
				assert.NotContains(t, msg, not)
			}
		})
	}
}

// TestNestedFloor_JudgesEachRootsManifests pins item 2's read, as rounds 12
// and 13 have it: each nested root a command touches has each manifest it
// holds read at the key listed, the final ones first. A later release's
// makes the root one of later; one whose read fails for another reason, one
// of unreadable, as it may be a later release's too; one gone since the
// listing by its GET and its HEAD is judged, and the flag deletes it. A
// GET's no such key alone is no answer of gone. Round 15, rule J: a
// pre-floor one is one of unreadable too, the reader's refusal of it raw
// (floor.ErrBelow) included.
func TestNestedFloor_JudgesEachRootsManifests(t *testing.T) {
	type read struct {
		key          string
		id           string
		sealedBeside bool
	}
	var reads []read
	at := func(id, name string) string { return "/p/uploads/A/sub/uploads/" + id + "/" + name }
	denied := func(id string) error {
		return &manifest.ListedManifestError{Bucket: "b", Key: at(id, manifest.ManifestFileNameGZ),
			Fault: manifest.ListedGetDenied, Err: errors.New("AccessDenied")}
	}
	gone := &manifest.ListedManifestError{Bucket: "b", Key: at("G", manifest.ManifestFileNameGZ),
		Fault: manifest.ListedGone, Err: errors.New("gone")}
	errs := map[string]error{
		at("L", manifest.ManifestFileNameGZ): laterManifest3166(t, "L"),
		at("B", manifest.ManifestFileNameGZ): &manifest.ListedManifestError{Bucket: "b",
			Key: at("B", manifest.ManifestFileNameGZ), Fault: manifest.ListedPreFloor,
			Err: errors.New("manifest: " + floor.Message)},
		at("RB", manifest.ManifestFileNameGZ):                belowManifest3166(t, "RB"),
		at("D", manifest.EncryptedManifestFileNameGZ):        denied("D"),
		at("D", manifest.PartialManifestFileNameGZ):          laterManifest3166(t, "D"),
		at("P", manifest.PartialEncryptedManifestFileNameGZ): laterManifest3166(t, "P"),
		at("LP", manifest.ManifestFileNameGZ):                laterManifest3166(t, "LP"),
		at("LP", manifest.PartialManifestFileNameGZ):         laterManifest3166(t, "LP"),
		at("U", manifest.ManifestFileNameGZ):                 denied("U"),
		at("UB", manifest.ManifestFileNameGZ):                denied("UB"),
		at("UB", manifest.PartialManifestFileNameGZ):         belowPartial3166(t, "UB"),
		at("G", manifest.ManifestFileNameGZ):                 gone,
		at("NK", manifest.ManifestFileNameGZ):                &s3types.NoSuchKey{},
		at("S", manifest.ManifestFileNameGZ):                 nil,
		at("S", manifest.EncryptedManifestFileName):          nil,
		at("N", "manifest.json.gz.backup"): &manifest.ListedManifestError{Bucket: "b",
			Key: at("N", "manifest.json.gz.backup"), Fault: manifest.ListedNotJudged, Err: errors.New("not judged")},
	}
	f := &nestedFloor{bucket: "b", read: func(_ context.Context, key, id string, sealedBeside bool) error {
		reads = append(reads, read{key, id, sealedBeside})
		return errs[key]
	}}
	root := func(id string, names ...string) nestedTouch {
		n := nestedTouch{root: "/p/uploads/A/sub/uploads/" + id + "/"}
		for _, name := range names {
			n.objects = append(n.objects, n.root+name)
		}
		return n
	}
	j := f.judge(context.Background(), nestedTouched{roots: []nestedTouch{
		root("L", manifest.ManifestFileNameGZ, "shard-0/c1"),
		root("B", manifest.ManifestFileNameGZ),
		root("RB", manifest.ManifestFileNameGZ),
		root("D", manifest.PartialManifestFileNameGZ, manifest.EncryptedManifestFileNameGZ),
		root("P", manifest.PartialEncryptedManifestFileNameGZ),
		root("LP", manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		root("N", "shard-0/c1", manifest.ManifestFileNameGZ+".backup"),
		root("U", manifest.ManifestFileNameGZ),
		root("UB", manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		root("G", manifest.ManifestFileNameGZ),
		root("NK", manifest.ManifestFileNameGZ),
		root("S", manifest.ManifestFileNameGZ, manifest.EncryptedManifestFileName),
	}})
	require.Len(t, j.later, 4)
	assert.Equal(t, "upload L, its manifest s3://b/"+at("L", manifest.ManifestFileNameGZ)+": "+
		laterManifest3166(t, "L").Error(), j.later[0].Error(), "each names the key listed")
	assert.Equal(t, "upload D, its partial manifest s3://b/"+at("D", manifest.PartialManifestFileNameGZ)+": "+
		laterManifest3166(t, "D").Error(), j.later[1].Error(), "a later release's partial outweighs a final it can't read")
	assert.Contains(t, j.later[2].Error(), "upload P, its partial manifest s3://b/"+
		at("P", manifest.PartialEncryptedManifestFileNameGZ)+": ")
	assert.Equal(t, "upload LP, its manifest s3://b/"+at("LP", manifest.ManifestFileNameGZ)+": "+
		laterManifest3166(t, "LP").Error(), j.later[3].Error(), "one refusal for each root")
	for _, err := range j.later {
		assert.ErrorIs(t, err, floor.ErrNewer)
	}
	require.Len(t, j.unreadable, 6)
	for i, tc := range []struct{ id, name, text string }{
		{"B", manifest.ManifestFileNameGZ, "manifest: " + floor.Message},
		{"RB", manifest.ManifestFileNameGZ, belowManifest3166(t, "RB").Error()},
		{"N", "manifest.json.gz.backup", "not judged"}, {"U", manifest.ManifestFileNameGZ, "AccessDenied"},
		{"UB", manifest.ManifestFileNameGZ, "AccessDenied"},
		{"NK", manifest.ManifestFileNameGZ, (&s3types.NoSuchKey{}).Error()},
	} {
		u := j.unreadable[i]
		assert.Equal(t, "/p/uploads/A/sub/uploads/"+tc.id+"/", u.root)
		assert.Equal(t, at(tc.id, tc.name), u.key)
		assert.Equal(t, "upload "+tc.id+", its manifest s3://b/"+u.key+": "+tc.text, u.err.Error())
		assert.False(t, u.interrupted, "%s holds a final manifest, or a manifest of another name", tc.id)
	}
	assert.Equal(t, []read{
		{at("L", manifest.ManifestFileNameGZ), "L", false}, {at("B", manifest.ManifestFileNameGZ), "B", false},
		{at("RB", manifest.ManifestFileNameGZ), "RB", false},
		{at("D", manifest.EncryptedManifestFileNameGZ), "D", true}, {at("D", manifest.PartialManifestFileNameGZ), "D", true},
		{at("P", manifest.PartialEncryptedManifestFileNameGZ), "P", false}, {at("LP", manifest.ManifestFileNameGZ), "LP", false},
		{at("N", "manifest.json.gz.backup"), "N", false}, {at("U", manifest.ManifestFileNameGZ), "U", false}, {at("UB", manifest.ManifestFileNameGZ), "UB", false},
		{at("UB", manifest.PartialManifestFileNameGZ), "UB", false}, {at("G", manifest.ManifestFileNameGZ), "G", false},
		{at("NK", manifest.ManifestFileNameGZ), "NK", false},
		{at("S", manifest.EncryptedManifestFileName), "S", true}, {at("S", manifest.ManifestFileNameGZ), "S", true},
	}, reads, "each object named as a manifest is read at the key listed, whatever its name, sealed finals first; "+
		"a root with none is not read")

	var none *nestedFloor
	assert.Equal(t, nestedJudged{}, none.judge(context.Background(), nestedTouched{roots: []nestedTouch{root("L",
		manifest.ManifestFileNameGZ)}}))

	assert.NoError(t, nestedLaterRefusal("refusing to delete upload A", nil))
	err := nestedLaterRefusal("refusing to delete upload A, so nothing was deleted", j.later)
	require.ErrorIs(t, err, floor.ErrNewer)
	msg := err.Error()
	t.Log(msg)
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	assert.Contains(t, msg, "4 upload root(s) inside its own")
	assert.Contains(t, msg, "No flag of this release's deletes past it, --allow-nested-uploads included")
	assert.NotContains(t, msg, "--allow-unreadable")

	assert.NoError(t, nestedUnreadableRefusal("refusing to delete upload A", false, "b", nil))
	err = nestedUnreadableRefusal("refusing to delete upload A, so nothing was deleted", false, "b", j.unreadable)
	require.Error(t, err)
	msg = err.Error()
	t.Log(msg)
	assert.Contains(t, msg, "6 upload root(s) inside its own, uploads/<id>/ below it, whose manifest it couldn't "+
		"read, so it can't tell whether a later release stored the upload there, and --allow-nested-uploads alone "+
		"doesn't delete one it can't judge:\nupload B, its manifest s3://b//p/uploads/A/sub/uploads/B/")
	assert.Contains(t, msg, "upload B, its manifest s3://b/"+at("B", manifest.ManifestFileNameGZ)+": manifest: "+
		floor.Message+"; "+nestedNotJudgedUpgrade+"pass --allow-unreadable as well, which deletes it unjudged, or "+
		"delete the upload stored there with "+nestedBelowDelete, "round 15: a pre-floor one needs the flag too")
	floortest.AssertEachWayOnOnce(t, msg, "allow s3:GetObject on s3://b/"+at("U", manifest.ManifestFileNameGZ),
		"allow s3:GetObject on s3://b/"+at("UB", manifest.ManifestFileNameGZ), "retry once S3 serves it",
		nestedBelowDelete, "which deletes it unjudged\n")
	assert.NotContains(t, msg, "Fix what stops each read", "no way on is given that its kind doesn't take")
}

// TestNestedWayOn_GivesTheWayOnFromWhatStoppedTheLook pins #3166 review
// round 13: each nested-look refusal gives the way on for what stopped it,
// from one helper. A listing S3 refuses names the grant on that root, a
// manifest whose GET S3 refuses the grant on its key, a sealed one KMS
// won't unwrap kms:Decrypt; one read whole that isn't a manifest is delete's
// --allow-unreadable, and prune's delete first; anything else is a retry.
func TestNestedWayOn_GivesTheWayOnFromWhatStoppedTheLook(t *testing.T) {
	deniedAPI := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	slow := &smithy.GenericAPIError{Code: "SlowDown", Message: "slow down"}
	listed := func(fault manifest.ListedFault, key string) error {
		return fmt.Errorf("upload B: %w", &manifest.ListedManifestError{Bucket: "b", Key: key, Fault: fault,
			Err: errors.New("read")})
	}
	const partial = "p/uploads/A/x/uploads/B/" + manifest.PartialManifestFileNameGZ
	const final = "p/uploads/A/x/uploads/B/" + manifest.ManifestFileNameGZ
	const unknown = "p/uploads/A/x/uploads/B/manifest.v3.json.zst"
	const unsafeFinal = "p/uploads/A/x\ny/uploads/B/" + manifest.ManifestFileNameGZ
	const unsafePartial = "p/uploads/A/x\ny/uploads/B/" + manifest.PartialManifestFileNameGZ
	for _, tc := range []struct {
		name  string
		prune bool
		err   error
		way   string
	}{
		{"a listing S3 refuses", false, &nestedListError{root: "x/y/uploads/A/", err: fmt.Errorf("list: %w", deniedAPI)},
			`allow s3:ListBucket on bucket "b" for the prefix "x/y/uploads/A/", then run it again`},
		{"a multipart listing S3 refuses", true, &nestedListError{root: "p/uploads/A/", multiparts: true, err: deniedAPI},
			`allow s3:ListBucketMultipartUploads on bucket "b" for the prefix "p/uploads/A/", then run it again`},
		{"a listing S3 throttles", false, &nestedListError{root: "p/uploads/A/", err: slow}, "retry once S3 lists it"},
		{"a GET S3 refuses", false, listed(manifest.ListedGetDenied, final),
			"allow s3:GetObject on s3://b/" + final + ", then run it again"},
		{"a Decrypt KMS refuses", true, listed(manifest.ListedKMSDenied, final),
			"allow kms:Decrypt on the KMS key that encrypts s3://b/" + final + ", then run it again"},
		{"a read that may pass", true, listed(manifest.ListedPassing, final), "retry once S3 and KMS serve it"},
		{"a manifest it doesn't judge, for delete", false, listed(manifest.ListedNotJudged, final),
			nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged"},
		{"an interrupted upload's partial manifest it doesn't judge, for prune", true,
			listed(manifest.ListedNotJudged, partial), nestedNotJudgedUpgrade + "delete the upload stored there " +
				"first, unjudged, with `cargoship delete s3://b/p/uploads/A/x/uploads/B --allow-unreadable`, then " +
				"prune again"},
		// Round 17, rule K: prune says to remove nothing by hand.
		{"a partial manifest it doesn't judge beside a final one, for prune", true,
			listed(manifest.ListedNotJudged, partial), nestedNotJudgedUpgrade + nestedPruneCantPass},
		{"a final manifest it doesn't judge, for prune", true, listed(manifest.ListedNotJudged, final),
			nestedNotJudgedUpgrade + nestedPruneCantPass},
		{"a manifest's name it doesn't know, for prune", true, listed(manifest.ListedNotJudged, unknown),
			nestedNotJudgedUpgrade + nestedPruneCantPass},
		{"a manifest's name it doesn't know, for delete", false, listed(manifest.ListedNotJudged, unknown),
			nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged"},
		{"a GET S3 refuses of a key a terminal acts on", false, listed(manifest.ListedGetDenied, unsafeFinal),
			"allow s3:GetObject on that object (" + unsafeKeyWhy + "), then run it again"},
		{"a Decrypt KMS refuses of a key a terminal acts on", true, listed(manifest.ListedKMSDenied, unsafeFinal),
			"allow kms:Decrypt on the KMS key that encrypts that object (" + unsafeKeyWhy + "), then run it again"},
		{"a listing S3 refuses of a root a terminal acts on", false, &nestedListError{root: "p/uploads/A/x\ny/",
			err: deniedAPI}, `allow s3:ListBucket on bucket "b" for that prefix (` + unsafeKeyWhy + "), then run it again"},
		{"a final manifest it doesn't judge of a key a terminal acts on, for prune", true,
			listed(manifest.ListedNotJudged, unsafeFinal), nestedNotJudgedUpgrade + nestedPruneCantPass},
		{"an interrupted upload's partial manifest it doesn't judge of a key a terminal acts on, for prune", true,
			listed(manifest.ListedNotJudged, unsafePartial), nestedNotJudgedUpgrade + "delete the upload stored " +
				"there first, unjudged, with a `cargoship delete --allow-unreadable` of s3://b/" +
				termsafe.Line("p/uploads/A/x\ny/uploads/B") + escapedKey + ", then prune again"},
		// Round 15, rule J: each class its own way on.
		{"a KMS key disabled", false, listed(manifest.ListedKeyDisabled, final),
			"enable the KMS key that encrypts s3://b/" + final + ", then run it again"},
		{"a KMS key pending deletion", true, listed(manifest.ListedKeyPendingDeletion, final),
			"cancel the deletion of the KMS key that encrypts s3://b/" + final + ", and enable it, then run it again"},
		{"a KMS key unavailable", false, listed(manifest.ListedKeyUnavailable, final),
			"retry once KMS can use the KMS key that encrypts s3://b/" + final},
		{"an archived object", true, listed(manifest.ListedArchived, final),
			"restore s3://b/" + final + " from its archive storage class, then run it again once S3 has restored it"},
		{"an archived object of a key a terminal acts on", false, listed(manifest.ListedArchived, unsafeFinal),
			"restore that object (" + unsafeKeyWhy + ") from its archive storage class, then run it again once S3 has " +
				"restored it"},
		{"a later release's", false, listed(manifest.ListedLater, final), floor.NewerWayOn},
		{"a pre-floor manifest, for delete", false, listed(manifest.ListedPreFloor, final),
			nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged, or delete the upload " +
				"stored there with that release's `cargoship delete`"},
		{"an interrupted upload's pre-floor partial manifest, for prune", true, listed(manifest.ListedPreFloor, partial),
			nestedNotJudgedUpgrade + "delete the upload stored there first, unjudged, with `cargoship delete " +
				"s3://b/p/uploads/A/x/uploads/B --allow-unreadable`, or with that release's `cargoship delete`, then " +
				"prune again"},
		{"a pre-floor final manifest, for prune", true, listed(manifest.ListedPreFloor, final),
			nestedNotJudgedUpgrade + nestedPruneCantPass},
		{"another failure", false, errors.New("other"), "retry once S3 serves it"},
	} {
		interrupted := strings.HasPrefix(tc.name, "an interrupted upload's")
		way := nestedUnreadWay(tc.prune, "b", nestedUnread{err: tc.err, interrupted: interrupted})
		assert.Equal(t, tc.way, way, tc.name)
		if !interrupted {
			assert.Equal(t, tc.way, nestedWayOn(tc.prune, "b", tc.err), tc.name)
		}
		if tc.prune {
			for _, hand := range []string{"aws s3api", "delete-object", "remove that object"} {
				assert.NotContains(t, way, hand, "%s: a prune says to remove nothing by hand", tc.name)
			}
		}
	}
	assert.Equal(t, nestedNotJudgedUpgrade+nestedPruneCantPass, nestedWayOn(true, "b",
		listed(manifest.ListedNotJudged, partial)), "with no word of the root, the root is no interrupted upload's")
	assert.Equal(t, nestedLookFact+": retry once S3 lists it", nestedLookWay(false, "b",
		&nestedListError{root: "p/", err: slow}))

	u := func(id string, fault manifest.ListedFault) nestedUnread {
		root := "p/uploads/A/uploads/" + id + "/"
		return nestedUnread{root: root, key: root + manifest.ManifestFileNameGZ, err: listed(fault, root+manifest.ManifestFileNameGZ)}
	}
	out := nestedWays(false, "b", []nestedUnread{u("C", manifest.ListedNotJudged), u("D", manifest.ListedGetDenied),
		u("E", manifest.ListedNotJudged), u("F\nG", manifest.ListedNotJudged)})
	t.Log(out)
	assert.Equal(t, "upload B: read\nupload B: read; allow s3:GetObject on s3://b/p/uploads/A/uploads/D/"+
		manifest.ManifestFileNameGZ+", then run it again\nupload B: read\nupload B: read\nFor each of "+
		"s3://b/p/uploads/A/uploads/C/; s3://b/p/uploads/A/uploads/E/; s3://b/p/uploads/A/uploads/F\\nG/"+escapedKey+
		": "+nestedNotJudgedUpgrade+"pass --allow-unreadable as well, which deletes it unjudged", out)
	floortest.AssertEachWayOnOnce(t, out, "upgrade cargoship", "pass --allow-unreadable as well", "allow s3:GetObject")
	assert.NotContains(t, out, "G/\n", "no root is shown with a newline of its own")

	// Round 17, rule K: a prune's way on past one it doesn't judge is the
	// delete of an interrupted upload there, and otherwise that it can't go
	// past it; never a removal by hand.
	partialOf := func(id string, interrupted bool) nestedUnread {
		root := "p/uploads/A/uploads/" + id + "/"
		key := root + manifest.PartialManifestFileNameGZ
		return nestedUnread{root: root, key: key, err: listed(manifest.ListedNotJudged, key), interrupted: interrupted}
	}
	out = nestedWays(true, "b", []nestedUnread{u("C", manifest.ListedNotJudged), partialOf("E", true),
		u("D", manifest.ListedGetDenied), partialOf("H", false)})
	t.Log(out)
	assert.Contains(t, out, "For each of s3://b/p/uploads/A/uploads/C/; s3://b/p/uploads/A/uploads/H/: "+
		nestedNotJudgedUpgrade+nestedPruneCantPass)
	assert.Contains(t, out, "upload B: read; "+nestedNotJudgedUpgrade+"delete the upload stored there first, unjudged, "+
		"with `cargoship delete s3://b/p/uploads/A/uploads/E --allow-unreadable`, then prune again\n")
	floortest.AssertEachWayOnOnce(t, out, nestedPruneCantPass, "cargoship delete", "allow s3:GetObject")
	for _, hand := range []string{"aws s3api", "delete-object", "remove that object", "keep it"} {
		assert.NotContains(t, out, hand, "a prune says to remove nothing by hand")
	}
}

// TestNestedFloor_MarksAnInterruptedUploadsRoot pins #3166 review round 17:
// only a root whose objects named as a manifest is are partial manifests
// alone, as an interrupted upload's root holds, gets prune's way on of the
// delete of the upload there (nestedNotJudgedWay). One with a final
// manifest, its compaction backup or a manifest of another name beside
// them may hold a completed upload, or a later release's.
func TestNestedFloor_MarksAnInterruptedUploadsRoot(t *testing.T) {
	notJudged := func(key string) error {
		return &manifest.ListedManifestError{Bucket: "b", Key: key, Fault: manifest.ListedNotJudged, Err: errors.New("junk")}
	}
	f := &nestedFloor{bucket: "b", read: func(_ context.Context, key, _ string, _ bool) error { return notJudged(key) }}
	for _, tc := range []struct {
		name        string
		objects     []string
		interrupted bool
	}{
		{"a partial manifest", []string{manifest.PartialManifestFileNameGZ, "shard-0/c1", "files/a"}, true},
		{"both partial manifests", []string{manifest.PartialManifestFileNameGZ,
			manifest.PartialEncryptedManifestFileNameGZ}, true},
		{"a partial manifest and a final one", []string{manifest.PartialManifestFileNameGZ,
			manifest.ManifestFileNameGZ}, false},
		{"a partial manifest and a final one's backup", []string{manifest.PartialManifestFileNameGZ,
			manifest.ManifestFileNameGZ + manifest.CompactionBackupSuffix}, false},
		{"a partial manifest and one of another name", []string{manifest.PartialManifestFileNameGZ,
			"manifest.v3.json.zst"}, false},
		{"a final manifest", []string{manifest.ManifestFileNameGZ}, false},
	} {
		r := nestedTouch{root: "p/uploads/A/uploads/B/"}
		for _, o := range tc.objects {
			r.objects = append(r.objects, r.root+o)
		}
		j := f.judge(context.Background(), nestedTouched{roots: []nestedTouch{r}})
		require.Len(t, j.unreadable, 1, tc.name)
		assert.Equal(t, tc.interrupted, j.unreadable[0].interrupted, tc.name)
		way := nestedWays(true, "b", j.unreadable)
		assert.Equal(t, tc.interrupted, strings.Contains(way, "cargoship delete s3://b/p/uploads/A/uploads/B "+
			"--allow-unreadable"), "%s:\n%s", tc.name, way)
		assert.Equal(t, !tc.interrupted, strings.Contains(way, nestedPruneCantPass), "%s:\n%s", tc.name, way)
	}
}

// TestNestedRootUpload pins where a nested root's manifests are read from.
func TestNestedRootUpload(t *testing.T) {
	for _, tc := range []struct{ root, prefix, id string }{
		{"p/a/uploads/B/", "p/a", "B"},
		{"p/a//uploads/B/", "p/a", "B"},
		{"uploads/B/", "", "B"},
		{"p/uploads/x/uploads/B/", "p/uploads/x", "B"},
	} {
		prefix, id := nestedRootUpload(tc.root)
		assert.Equal(t, tc.prefix, prefix, tc.root)
		assert.Equal(t, tc.id, id, tc.root)
	}
}

// TestFloorRefusals_EachResumeNamesTheRunItRefusesBefore pins item 1's text:
// the refusal of a head the floor refuses names the run before which to
// remove a pre-floor upload, the command that resumes for a resume.
func TestFloorRefusals_EachResumeNamesTheRunItRefusesBefore(t *testing.T) {
	unread := []manifest.UnreadableManifest{{UploadID: "old", Err: belowManifest3166(t, "old")},
		{UploadID: "new", Err: laterManifest3166(t, "new")}, {UploadID: "dmg", Err: errors.New("AccessDenied")}}
	for _, tc := range []struct {
		way  incrementalWay
		next string
	}{
		{incrementalWay{}, "before the next `cargoship upload --incremental` to this destination, also remove"},
		{incrementalWay{resumed: "r1", by: resumeByCommand, flags: " --allow-unsigned"},
			"before you run `cargoship resume r1 --allow-unsigned` again, also remove"},
		{incrementalWay{resumed: "r1", by: resumeByCreate},
			"before you run the same `cargoship create upload --resume` command again, also remove"},
		{incrementalWay{resumed: "r1"},
			"before you run the same `cargoship upload --resume --incremental` command again, also remove"},
	} {
		err := refuseFloorUnread(unread, tc.way)
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, tc.next)
		assert.Contains(t, msg, "2 manifest(s) under the destination can't be read")
		assert.NotContains(t, msg, "dmg", "the caller's checks judge the rest")
		floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn, floor.NewerWayOn)
		assert.NotRegexp(t, `(?i)\bfix\b`, msg)
	}

	c := &versionCheck{state: &resume.UploadState{UploadID: "r1", Settings: &resume.UploadSettings{
		DatasetID: "ds", VersionOrdinal: 3, PreviousUploadID: "old"}}}
	assert.NoError(t, c.floorRefusal(unread[:1]), "the version it builds on is judged by its own checks")
	assert.NoError(t, c.floorRefusal([]manifest.UnreadableManifest{{UploadID: "r1", Err: laterManifest3166(t, "r1")}}),
		"its own manifest is judged by its own checks")
	assert.NoError(t, c.floorRefusal(unread[2:]), "one the floor doesn't refuse is warned of")
	err := c.floorRefusal(unread)
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	assert.Contains(t, msg, "resume refused: 1 manifest(s) under the destination can't be read, so one of them could "+
		"already be version 3 of dataset ds, the number upload r1 resumes as. Nothing was stored:\nupload new: ")
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	assert.NotContains(t, msg, floor.ManifestWayOn)
}
