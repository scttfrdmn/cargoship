package cmd

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// laterManifest3166 is the listing's error for upload id's manifest, which
// a later release wrote, as the reader refuses it: it requires a format
// feature this release doesn't know, that release's floor.
func laterManifest3166(t *testing.T, id string) error {
	t.Helper()
	_, err := manifest.FromJSON([]byte(`{"version":"2.3","upload_id":"` + id + `","required_features":["` +
		manifest.FormatFeatureFloor + `","floor-v0.59"]}`))
	require.ErrorIs(t, err, manifest.ErrNeedsNewerCargoship)
	return fmt.Errorf("manifest s3://b/p/uploads/%s/manifest.json.gz exists but could not be parsed: %w", id, err)
}

// laterManifests3166 are the manifests the listing of s3://b/p/uploads/
// can't read: damaged ones, then later ones a later release wrote.
func laterManifests3166(t *testing.T, damaged, later int) []manifest.UnreadableManifest {
	t.Helper()
	var ms []manifest.UnreadableManifest
	for i := 1; i <= damaged; i++ {
		ms = append(ms, manifest.UnreadableManifest{UploadID: fmt.Sprintf("damaged%d", i),
			Err: errors.New("manifest JSON: unexpected end of JSON input")})
	}
	for i := 1; i <= later; i++ {
		id := fmt.Sprintf("later%d", i)
		ms = append(ms, manifest.UnreadableManifest{UploadID: id, Err: laterManifest3166(t, id)})
	}
	return ms
}

// TestFloorRefusals_ALaterReleasesManifestsGiveTheUpgradeOnce pins #3166
// review round 9: the refusal of a manifest a later release wrote put
// "upgrade cargoship to read it" into its text itself, not through
// floor.WithWay, so the listing of six such, and delete's summary, gave it
// five times, and, for one beside five damaged ones, none: the listing
// counts the sixth. Each gives it once now, and sync's way, which said it
// again as "run that cargoship, or a later one", doesn't.
func TestFloorRefusals_ALaterReleasesManifestsGiveTheUpgradeOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		damaged, later int
		after          string
	}{
		{"six a later release wrote", 0, 6, "and 1 more; for each one a later release wrote: " + floor.NewerWayOn},
		{"five damaged and one a later release wrote", 5, 1, "and 1 more; for the one a later release wrote: " +
			floor.NewerWayOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := laterManifests3166(t, tc.damaged, tc.later)
			u := &manifest.UnreadableManifestsError{Bucket: "b", ListPrefix: "p/uploads/", Manifests: ms}
			t.Run("the listing", func(t *testing.T) {
				msg := u.Error()
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
				assert.Contains(t, msg, tc.after)
			})
			t.Run("sync's refusal", func(t *testing.T) {
				msg := previousManifestReadError("b", "p", fmt.Errorf("failed to find latest manifest: %w", u)).Error()
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn, "upgrade cargoship")
				assert.NotContains(t, msg, "run that cargoship")
			})
			t.Run("delete's summary", func(t *testing.T) {
				var um []unreadableManifest
				for _, m := range ms {
					um = append(um, unreadableManifest{UploadID: m.UploadID, Err: m.Err})
				}
				msg := unreadableSummaryFor(io.Discard, um)
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
				assert.Contains(t, msg, tc.after)
			})
		})
	}
}

// TestFloorRefusals_DeletesGuardDoesntSayToFixAccessForALaterRelease pins
// round 9 for delete's guard: of a manifest a later release wrote, it said
// to fix access and retry, which does nothing for it. Round 10, rule A: nor
// does it offer --allow-unreadable, which deleted an upload a later
// release's version may build on, and no flag gets past it.
func TestFloorRefusals_DeletesGuardDoesntSayToFixAccessForALaterRelease(t *testing.T) {
	later := unreadableManifest{UploadID: "later", Err: laterManifest3166(t, "later")}
	damaged := unreadableManifest{UploadID: "damaged", Err: errors.New("AccessDenied")}
	for _, tc := range []struct {
		name       string
		unreadable []unreadableManifest
	}{
		{"a later release's alone", []unreadableManifest{later}},
		{"beside another", []unreadableManifest{later, damaged}},
	} {
		for _, o := range []guardOverrides{{}, {unreadable: true}, {unreadable: true, dependents: true}} {
			t.Run(fmt.Sprintf("%s, %+v", tc.name, o), func(t *testing.T) {
				err := (&deleteGuard{unreadable: tc.unreadable}).refusal("u1", o)
				require.Error(t, err, "a flag got past a later release's manifest")
				msg := err.Error()
				t.Log(msg)
				assert.Contains(t, msg, "refusing to delete u1, so nothing was deleted")
				assert.Contains(t, msg, "No flag of this release's deletes past a later release's manifest")
				assert.NotContains(t, msg, "--allow-unreadable")
				assert.NotContains(t, msg, "fix access")
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
			})
		}
	}
}
