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

// #3166 review round 13. The nested look read a nested root's manifest at
// a key it rebuilt from the root's prefix and upload ID, normalized, not at
// the key it listed, so a later release's manifest in a rooted or a
// pre-#1012 root went unjudged, and --allow-nested-uploads deleted it. And
// each nested-look refusal said "retry" or "fix the access" whatever
// stopped it, which no retry or grant gets past for an object that isn't a
// manifest, or for a listing S3 refuses for good.

// TestDelete_ANestedRootsManifestIsReadAtTheKeyListed pins item 1: a later
// release's manifest in a nested root, as listed under a rooted root,
// /p/uploads/A/sub/uploads/B/, and under a pre-#1012 one,
// p/uploads/A/inner//uploads/C/ beside a pre-floor manifest at
// p/uploads/A/inner/uploads/C/, was read at p/... and at the current
// spelling: the one answered NoSuchKey, which counted as gone, and the other
// the pre-floor manifest. --allow-nested-uploads alone deleted it, exit 0.
// It is refused now, exit 1, whatever the flags, and saying to upgrade,
// once; nothing is deleted.
func TestDelete_ANestedRootsManifestIsReadAtTheKeyListed(t *testing.T) {
	t.Run("a pre-#1012 root", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "r13legacy", false)
		const c = "20261227-c3166c3166c3166d"
		below := n.bPrefix + "/uploads/" + c + "/" + manifest.ManifestFileNameGZ
		later := n.bPrefix + "//uploads/" + c + "/" + manifest.ManifestFileNameGZ
		e.putBytes(t, below, rawGz3166(t, belowRaw3166(c)))
		e.putBytes(t, later, rawGz3166(t, laterRaw3166(c)))
		before := e.keys(t, n.prefix)

		for _, args := range deleteFlags3166 {
			out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
			t.Log(out, err)
			require.Error(t, err, "%v: a later release's manifest, read at the key listed, refuses:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			msg := err.Error()
			assert.Contains(t, msg, "whose manifest a later release wrote")
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+later, "it names the key listed")
			floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
			assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted:\n%s", args, out)
		}
	})
}

// TestPrune_ADamagedNestedManifestNamesNoDeletionPastIt pins item 2: prune
// refused over a nested manifest that isn't a manifest at all said to fix
// s3:GetObject or kms:Decrypt and retry, which no grant gets past. Its way
// on was then the delete that deletes it first. A final manifest's upload is
// one no cargoship command deletes (#3226), so round 17, rule K, made its way
// on that this release's prune can't go past it. Round 18, rule K': so is a
// partial manifest's, whose way on was `cargoship delete --allow-unreadable`
// of its root, which takes whatever else the root holds, a file a kept
// version reads too. Past either, a prune names no deletion of any kind.
func TestPrune_ADamagedNestedManifestNamesNoDeletionPastIt(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := map[bool]string{false: "a final manifest", true: "a partial manifest"}[partial]
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2935(t, fmt.Sprintf("r13damaged%v", partial), false)
			beside := n.bPrefix + "/x.txt" // beside B's root, where a direct upload before v0.31.0 stored its files
			e.putObject(t, beside, "cargoship-test 3166 r13 beside\n")
			e.plantKey2662(t, n.prefix, n.v1, beside)
			damaged := n.bRoot() + manifest.ManifestFileNameGZ
			if partial {
				e.deleteKeys(t, damaged)
				damaged = n.bRoot() + manifest.PartialManifestFileNameGZ
			}
			e.putObject(t, damaged, "cargoship-test 3166 r13: not a manifest")
			// Round 14, rule I: it may be a later release's, so the way on
			// begins with the upgrade; rule K', it ends there.
			way := nestedNotJudgedUpgrade + nestedPruneCantPass
			before := e.keys(t, n.prefix)

			for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--" + allowNestedUploadsFlag}} {
				stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
				t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
				require.Error(t, err, "%v", args)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				msg := err.Error()
				assert.Contains(t, msg, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
				assert.Contains(t, msg, "\nupload "+n.b.UploadID+": manifest s3://"+e.bucket+"/"+damaged+
					" exists but could not be read: ")
				assert.Contains(t, msg, "; "+way, "the way on is the upgrade, and no deletion")
				floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
				for _, not := range []string{"s3:GetObject", "kms:Decrypt", "retry"} {
					assert.NotContains(t, msg, not, "no grant or retry reads it")
				}
				noRemovalByHand3166(t, msg, stdout, stderr)
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
			}
		})
	}
}
