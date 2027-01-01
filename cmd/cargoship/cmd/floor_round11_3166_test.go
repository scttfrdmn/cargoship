package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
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

// TestNestedFloor_JudgesEachRootsManifests pins item 2's read, as round 12
// has it: each nested root a command touches has its final manifest, then
// its partial one, read. A later release's makes the root one of later; one
// whose read fails for another reason, one of unreadable, as it may be a
// later release's too; a pre-floor one, or one gone since the listing, is
// judged, and the flag deletes it.
func TestNestedFloor_JudgesEachRootsManifests(t *testing.T) {
	type read struct {
		prefix, id string
		partial    bool
	}
	var reads []read
	denied := errors.New("AccessDenied")
	errs := map[read]error{
		{"p", "L", false}:  laterManifest3166(t, "L"),
		{"p", "B", false}:  belowManifest3166(t, "B"),
		{"p", "D", false}:  denied,
		{"p", "D", true}:   laterManifest3166(t, "D"),
		{"p", "P", true}:   laterManifest3166(t, "P"),
		{"p", "LP", false}: laterManifest3166(t, "LP"),
		{"p", "LP", true}:  laterManifest3166(t, "LP"),
		{"p", "U", false}:  denied,
		{"p", "UB", false}: denied,
		{"p", "UB", true}:  belowPartial3166(t, "UB"),
		{"p", "G", false}:  &s3types.NoSuchKey{},
	}
	f := &nestedFloor{bucket: "b", read: func(_ context.Context, prefix, id string, partial bool) error {
		r := read{prefix, id, partial}
		reads = append(reads, r)
		return errs[r]
	}}
	root := func(id string, names ...string) nestedTouch {
		n := nestedTouch{root: "p/uploads/" + id + "/"}
		for _, name := range names {
			n.objects = append(n.objects, n.root+name)
		}
		return n
	}
	j := f.judge(context.Background(), nestedTouched{roots: []nestedTouch{
		root("L", manifest.ManifestFileNameGZ, "shard-0/c1"),
		root("B", manifest.ManifestFileNameGZ),
		root("D", manifest.EncryptedManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		root("P", manifest.PartialEncryptedManifestFileNameGZ),
		root("LP", manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		root("N", "shard-0/c1"),
		root("U", manifest.ManifestFileNameGZ),
		root("UB", manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		root("G", manifest.ManifestFileNameGZ),
	}})
	require.Len(t, j.later, 4)
	assert.Equal(t, "upload L: "+laterManifest3166(t, "L").Error(), j.later[0].Error(), "its read names the object")
	assert.Equal(t, "upload D, its partial manifest s3://b/p/uploads/D/"+manifest.PartialManifestFileNameGZ+": "+
		laterManifest3166(t, "D").Error(), j.later[1].Error(), "a later release's partial outweighs a final it can't read")
	assert.Contains(t, j.later[2].Error(), "upload P, its partial manifest s3://b/p/uploads/P/"+
		manifest.PartialEncryptedManifestFileNameGZ+": ")
	assert.Equal(t, "upload LP: "+laterManifest3166(t, "LP").Error(), j.later[3].Error(), "one refusal for each root")
	for _, err := range j.later {
		assert.ErrorIs(t, err, floor.ErrNewer)
	}
	require.Len(t, j.unreadable, 2)
	assert.Equal(t, "upload U, its manifest s3://b/p/uploads/U/"+manifest.ManifestFileNameGZ+": AccessDenied",
		j.unreadable[0].Error())
	assert.Equal(t, "upload UB, its manifest s3://b/p/uploads/UB/"+manifest.ManifestFileNameGZ+": AccessDenied",
		j.unreadable[1].Error(), "a pre-floor partial doesn't judge a final it can't read")
	assert.Equal(t, []read{{"p", "L", false}, {"p", "B", false}, {"p", "D", false}, {"p", "D", true},
		{"p", "P", true}, {"p", "LP", false}, {"p", "U", false}, {"p", "UB", false}, {"p", "UB", true},
		{"p", "G", false}}, reads, "a root with no manifest is not read")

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

	assert.NoError(t, nestedUnreadableRefusal("refusing to delete upload A", nil, ""))
	err = nestedUnreadableRefusal("refusing to delete upload A, so nothing was deleted", j.unreadable, "; or pass X")
	require.Error(t, err)
	msg = err.Error()
	t.Log(msg)
	assert.Contains(t, msg, "2 upload root(s) inside its own, uploads/<id>/ below it, whose manifest it couldn't "+
		"read, so it can't tell whether a later release stored the upload there, and --allow-nested-uploads alone "+
		"doesn't delete one it can't judge:\nupload U, its manifest s3://b/p/uploads/U/")
	assert.True(t, strings.HasSuffix(msg, "Fix what stops each read (s3:GetObject, or kms:Decrypt on its key) and "+
		"retry; or pass X"), msg)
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
