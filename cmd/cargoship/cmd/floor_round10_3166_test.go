package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 10. Rule G: a manifest a later release wrote is
// floor.ErrNewer. Rule A: no deletion goes past a later release's manifest,
// whatever the flags, and a pre-floor one keeps --allow-unreadable, with no
// advice to fix access. Rule H: advice to fix access is for errors
// floor.Refused isn't.

// belowManifest3166 is the reader's refusal of upload id's manifest as a
// release before v0.58.0 wrote it, as a listing wraps it.
func belowManifest3166(t *testing.T, id string) error {
	t.Helper()
	_, err := manifest.FromJSON([]byte(`{"version":"2.3","upload_id":"` + id + `","required_features":[]}`))
	require.ErrorIs(t, err, floor.ErrBelow)
	return fmt.Errorf("manifest s3://b/p/uploads/%s/manifest.json.gz exists but could not be parsed: %w", id, err)
}

// TestFloorRefusals_ALaterReleasesManifestIsErrNewer pins rule G: the
// reader's refusal of a manifest a later release wrote is floor.ErrNewer,
// as well as manifest.ErrNeedsNewerCargoship, so the later-release paths
// see it with no code of their own.
func TestFloorRefusals_ALaterReleasesManifestIsErrNewer(t *testing.T) {
	err := laterManifest3166(t, "later")
	require.ErrorIs(t, err, floor.ErrNewer)
	require.ErrorIs(t, err, manifest.ErrNeedsNewerCargoship)
	assert.True(t, floor.Refused(err))
	assert.Equal(t, 1, otherRelease([]unreadableManifest{{UploadID: "later", Err: err}}))
	assert.Equal(t, 1, laterReleases([]unreadableManifest{{UploadID: "later", Err: err}}))
	assert.Empty(t, fixAccessWay([]unreadableManifest{{UploadID: "later", Err: err}}))
}

// TestFloorRefusals_PrunesPartialsGiveTheirWayOnOnce pins prune's refusal
// of the interrupted uploads whose partial manifests it can't read: a
// pre-floor one's way on, a partial manifest's, once for them all, and
// this release's delete with --allow-unreadable, but no advice to fix the
// access; and, while a later release's is there, no delete of any, as
// delete refuses then.
func TestFloorRefusals_PrunesPartialsGiveTheirWayOnOnce(t *testing.T) {
	below := func(id string) unreadableManifest {
		return unreadableManifest{UploadID: id, Err: floor.PartialManifestRefusal(belowManifest3166(t, id))}
	}
	later := unreadableManifest{UploadID: "later", Err: laterManifest3166(t, "later")}
	damaged := unreadableManifest{UploadID: "damaged", Err: errors.New("AccessDenied")}

	t.Run("two before v0.58.0", func(t *testing.T) {
		err := unreadablePartialsRefusal("b", "p", []unreadableManifest{below("u1"), below("u2")})
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		floortest.AssertEachWayOnOnce(t, msg, floor.PartialManifestWayOn)
		assert.NotContains(t, msg, floor.ManifestWayOn, "an interrupted upload has no final manifest to restore")
		assert.NotContains(t, msg, "Fix the access")
		assert.Contains(t, msg, "For each one a release before v0.58.0 wrote: "+floor.PartialManifestWayOn)
		assert.Contains(t, msg, "If the upload is abandoned, this release deletes it too: `cargoship delete "+
			"s3://b/p/uploads/u1 --allow-unreadable`")
	})
	t.Run("one before v0.58.0, one damaged", func(t *testing.T) {
		err := unreadablePartialsRefusal("b", "p", []unreadableManifest{below("u1"), damaged})
		require.Error(t, err)
		msg := err.Error()
		floortest.AssertEachWayOnOnce(t, msg, floor.PartialManifestWayOn, "Fix the access")
		assert.Contains(t, msg, "  - damaged: AccessDenied. Fix the access")
	})
	t.Run("a later release's beside them", func(t *testing.T) {
		err := unreadablePartialsRefusal("b", "p", []unreadableManifest{below("u1"), later, damaged})
		require.Error(t, err)
		msg := err.Error()
		t.Log(msg)
		floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn, floor.PartialManifestWayOn)
		assert.NotContains(t, msg, "--allow-unreadable", "delete refuses while a later release's manifest is there")
		assert.Contains(t, msg, "  - later: manifest s3://b/p/uploads/later/manifest.json.gz exists but could not be "+
			"parsed: this archive needs a newer cargoship")
		assert.Contains(t, msg, "  - damaged: AccessDenied. Fix the access (s3:GetObject, or kms:Decrypt on its key) "+
			"and run prune again.")
	})
}

// TestFloorRefusals_TheCheckAfterTheDeletesGivesNoAccessAdviceForTheFloor
// pins the check after a delete's or a prune's deletes: of a version stored
// since that the floor refuses, it said to fix the read, and gave each
// one's way on again.
func TestFloorRefusals_TheCheckAfterTheDeletesGivesNoAccessAdviceForTheFloor(t *testing.T) {
	r := removal{bucket: "b", prefix: "p", what: "the prune of dataset d", by: "this prune"}
	later := func(id string) unjudgedUpload { return unjudgedUpload{id: id, err: laterManifest3166(t, id)} }

	err := r.unjudgedRefusal(3, []unjudgedUpload{later("l1"), later("l2")})
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	assert.NotContains(t, msg, "Fix what stops")
	assert.Contains(t, msg, "Then run `cargoship verify --deep` on each version named here, with a release that reads it.")

	err = r.unjudgedRefusal(3, []unjudgedUpload{later("l1"), {id: "u1", err: errors.New("SlowDown")}})
	require.Error(t, err)
	msg = err.Error()
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	assert.Contains(t, msg, "Fix what stops the read of each one the format floor didn't refuse")
}

// TestFloorRefusals_DatasetDiffOfALaterReleasesVersion pins item 7 for
// dataset diff: a selector that names a version a later release wrote said
// to fix access and retry.
func TestFloorRefusals_DatasetDiffOfALaterReleasesVersion(t *testing.T) {
	err := unreadableSelected("later", laterManifest3166(t, "later"))
	require.ErrorIs(t, err, floor.ErrNewer)
	assert.NotContains(t, err.Error(), "fix access")
	floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)

	err = unreadableSelected("damaged", errors.New("AccessDenied"))
	assert.Contains(t, err.Error(), "fix access and retry")
}

// TestFloorRefusals_UploadIncrementalRefusesWhatTheFloorRefuses pins
// `upload --incremental`: a manifest under the destination the floor
// refuses, which may be a version the upload follows as its newest, was a
// warning, and the upload went on, or a usage error that said to make it
// readable. It is a refusal, exit 1, each way on once, with the step
// before the next run for a pre-floor one.
func TestFloorRefusals_UploadIncrementalRefusesWhatTheFloorRefuses(t *testing.T) {
	assert.NoError(t, refuseFloorUnread([]manifest.UnreadableManifest{{UploadID: "d", Err: errors.New("AccessDenied")}},
		incrementalWay{}))
	err := refuseFloorUnread([]manifest.UnreadableManifest{
		{UploadID: "old1", Err: belowManifest3166(t, "old1")}, {UploadID: "old2", Err: belowManifest3166(t, "old2")},
		{UploadID: "later", Err: laterManifest3166(t, "later")}, {UploadID: "d", Err: errors.New("AccessDenied")}},
		incrementalWay{})
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	assert.True(t, floor.Refused(err))
	assert.False(t, errors.Is(err, ErrUsage), "a refused read, exit 1")
	floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn, floor.NewerWayOn, "that release's `cargoship delete`")
	assert.Contains(t, msg, "upload refused: 3 manifest(s) under the destination can't be read")
	assert.Contains(t, msg, "also remove each such upload with that release's `cargoship delete`")
	assert.NotContains(t, msg, "readable and retry")
	assert.NotContains(t, msg, "upload d:", "a manifest the floor didn't refuse is the downgrade check's")
}

// TestFloorRefusals_DeletesDropReportGivesNoAccessAdviceForTheFloor pins
// delete's report of a version whose chain runs through a manifest the
// floor refused: it said to fix access to that manifest.
func TestFloorRefusals_DeletesDropReportGivesNoAccessAdviceForTheFloor(t *testing.T) {
	g := &deleteGuard{unreadable: []unreadableManifest{{UploadID: "old", Err: belowManifest3166(t, "old")},
		{UploadID: "damaged", Err: errors.New("AccessDenied")}}}
	for _, tc := range []struct {
		through string
		fix     bool
	}{{"old", false}, {"damaged", true}} {
		var w bytes.Buffer
		(&deleteDrops{uploadID: "u1", unreadable: tc.through, unreadableRefused: g.refusedByFloor(tc.through)}).report(&w, false)
		assert.Equal(t, tc.fix, strings.Contains(w.String(), "fix access"), "%s: %s", tc.through, w.String())
	}
}

// TestFloorRefusals_FleetStatusKMSHintIsNotOfTheFloors pins the hint of
// fleet status's refusal: a fleet with a KMS key needs kms:Decrypt to read
// the heartbeats, which said so of those the floor refused too, each read.
func TestFloorRefusals_FleetStatusKMSHintIsNotOfTheFloors(t *testing.T) {
	refused := fmt.Errorf("writers/w1/status.json: %w", floor.Check("heartbeat", "v0.59"))
	for _, tc := range []struct {
		writers map[string]error
		hint    string
	}{
		{map[string]error{"w1": refused}, ""},
		{map[string]error{"w1": refused, "w2": errors.New("AccessDenied")},
			"needs kms:Decrypt on it to read those the format floor didn't refuse"},
		{map[string]error{"w2": errors.New("AccessDenied")}, "needs kms:Decrypt on it to read them)"},
	} {
		msg := (&fleet.UnreadableHeartbeatsError{Writers: tc.writers}).Error()
		if tc.hint == "" {
			assert.NotContains(t, msg, "kms:Decrypt", msg)
			continue
		}
		assert.Contains(t, msg, tc.hint)
	}
}

// TestFloorRefusals_AResumesReplanGivesNoAccessAdviceForTheFloor pins the
// refusal of a resume whose version's manifest can't be read: it said to fix
// the read of one the format floor refused.
func TestFloorRefusals_AResumesReplanGivesNoAccessAdviceForTheFloor(t *testing.T) {
	assert.Empty(t, fixTheReadAndRun(belowManifest3166(t, "v"), "the resume"))
	assert.Empty(t, fixTheReadAndRun(laterManifest3166(t, "v"), "the resume"))
	assert.Equal(t, "; fix that and run the resume again", fixTheReadAndRun(errors.New("AccessDenied"), "the resume"))
}
