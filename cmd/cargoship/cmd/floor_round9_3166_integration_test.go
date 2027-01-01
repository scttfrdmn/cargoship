//go:build integration

package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 9, rule F: the refusal of a manifest a later release
// wrote, whose required_features hold a format feature this release doesn't
// know, such as that release's floor, put "upgrade cargoship to read it"
// into its text itself, not through floor.WithWay, so a list of them gave
// it once for each, and counted ones none. And sync's way gave it again, as
// "run that cargoship, or a later one".

// putLaterManifest3166 stores upload id's manifest under prefix as a later
// release wrote it: with this release's floor, and that release's.
func putLaterManifest3166(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	e.putRawManifest(t, prefix, id, map[string]any{"version": "2.3", "upload_id": id,
		"required_features": []any{manifest.FormatFeatureFloor, "floor-v0.59"}})
}

// laterManifestsCases are the manifests under a prefix of each case: some
// damaged, then some a later release wrote, which list after them.
var laterManifestsCases = []struct {
	name           string
	damaged, later int
	after          string // what the listing says after those it names
}{
	{"six a later release wrote", 0, 6, "and 1 more; for each one a later release wrote: " + floor.NewerWayOn},
	{"five damaged and one a later release wrote", 5, 1, "and 1 more; for the one a later release wrote: " +
		floor.NewerWayOn},
}

// putLaterManifests3166 stores the manifests of case damaged, later under
// prefix.
func putLaterManifests3166(t *testing.T, e *uploadEmulator, prefix string, damaged, later int) {
	t.Helper()
	for i := 1; i <= damaged; i++ {
		damageManifest1849(t, e, prefix, fmt.Sprintf("20261201-3166d0000000000%d", i))
	}
	for i := 1; i <= later; i++ {
		putLaterManifest3166(t, e, prefix, fmt.Sprintf("20261231-3166c0000000000%d", i))
	}
}

// TestSync_ALaterReleasesManifestsGiveTheUpgradeOnce pins it for sync: the
// listing states the upgrade once, after the manifests it names, and sync's
// way doesn't say it again.
func TestSync_ALaterReleasesManifestsGiveTheUpgradeOnce(t *testing.T) {
	for _, tc := range laterManifestsCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("r9sync%d%d", tc.damaged, tc.later)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r9\n"})
			putLaterManifests3166(t, e, prefix, tc.damaged, tc.later)
			err := e.sync(t, src, prefix)
			require.ErrorIs(t, err, manifest.ErrNeedsNewerCargoship)
			msg := err.Error()
			t.Log(msg)
			floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn, "upgrade cargoship")
			assert.Contains(t, msg, tc.after)
			assert.NotContains(t, msg, "run that cargoship", "the way on again, in other words")
		})
	}
}

// TestDelete_ALaterReleasesManifestsGiveTheUpgradeOnce pins it for delete's
// guard, whose summary of the manifests under the prefix it can't read
// names five: it gave the upgrade for each of them, and none for one it
// counted. And it said to fix access for them, which does nothing for a
// later release's manifest: it says so only for the others.
func TestDelete_ALaterReleasesManifestsGiveTheUpgradeOnce(t *testing.T) {
	for _, tc := range laterManifestsCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("r9delete%d%d", tc.damaged, tc.later)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r9 delete\n"})
			require.NoError(t, e.sync(t, src, prefix))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			putLaterManifests3166(t, e, prefix, tc.damaged, tc.later)

			c := NewDeleteCmd()
			c.SetArgs([]string{"--bucket", e.bucket, "--prefix", prefix, "--upload-id", ids[0], "--region", testRegion,
				"--yes"})
			c.SilenceUsage, c.SilenceErrors = true, true
			err := c.Execute()
			require.Error(t, err, "delete went ahead past manifests it can't read")
			msg := err.Error()
			t.Log(msg)
			floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn, "upgrade cargoship")
			assert.Contains(t, msg, tc.after)
			// Fixing access does nothing for a later release's manifest.
			if tc.damaged == 0 {
				assert.Contains(t, msg, "); re-run with --allow-unreadable to delete it anyway")
				assert.NotContains(t, msg, "fix access")
			} else {
				assert.Contains(t, msg, "); for those a release before v0.58.0 or a later release didn't write, fix "+
					"access and retry, or re-run with --allow-unreadable")
			}
			assert.NotEmpty(t, e.keys(t, prefix+"/uploads/"+ids[0]), "the upload is kept")
		})
	}
}
