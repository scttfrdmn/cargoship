//go:build integration

package cmd

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 13. The nested look read a nested root's manifest at
// a key it rebuilt from the root's prefix and upload ID, normalized, not at
// the key it listed, so a later release's manifest in a rooted or a
// pre-#1012 root went unjudged, and --allow-nested-uploads deleted it. And
// each nested-look refusal said "retry" or "fix the access" whatever
// stopped it, which no retry or grant gets past for an object that isn't a
// manifest, or for a listing S3 refuses for good.

// deniedListOf3166 is a proxy step that denies each listing of root, as a
// policy whose s3:ListBucket doesn't cover that prefix does.
func deniedListOf3166(root string) *raceStep {
	return &raceStep{every: true, match: isListOf(root), serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		denied3166(w, r)
	}}
}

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
	t.Run("a rooted root", func(t *testing.T) {
		e := newVersionedUploadEmulator(t)
		prefix := "r13rooted"
		id := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r13 a\n"}), prefix,
			"--direct-upload=false")
		e.rootUpload(t, prefix, id)
		const b = "20261227-c3166c3166c3166c"
		later := "/" + prefix + "/uploads/" + id + "/sub/uploads/" + b + "/" + manifest.ManifestFileNameGZ
		e.put2141(t, later, rawGz3166(t, laterRaw3166(b)))
		before := allBucketKeys(t, e)

		for _, args := range deleteFlags3166 {
			out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id,
				"--region", testRegion}, args...)...)
			t.Log(out, err)
			require.Error(t, err, "%v: a later release's manifest, read at the key listed, refuses:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			msg := err.Error()
			assert.Contains(t, msg, "whose manifest a later release wrote")
			assert.Contains(t, msg, "s3://"+e.bucket+"/"+later, "it names the key listed")
			floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
			assert.NotContains(t, msg, "--allow-unreadable", "no flag gets past it")
			assert.Equal(t, before, allBucketKeys(t, e), "%v: nothing is deleted:\n%s", args, out)
		}
	})
	t.Run("a pre-#1012 root", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "r13legacy", false)
		const c = "20261227-c3166c3166c3166d"
		below := n.bPrefix + "/uploads/" + c + "/" + manifest.ManifestFileNameGZ
		later := n.bPrefix + "//uploads/" + c + "/" + manifest.ManifestFileNameGZ
		e.put2141(t, below, rawGz3166(t, belowRaw3166(c)))
		e.put2141(t, later, rawGz3166(t, laterRaw3166(c)))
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

// TestPrune_ADamagedNestedManifestGivesTheDeleteThatDeletesIt pins item 2:
// prune refused over a nested manifest that isn't a manifest at all said to
// fix s3:GetObject or kms:Decrypt and retry, which no grant gets past, so it
// refused for good. Its way on is the delete that deletes it first, and
// following it, the prune goes ahead. A partial manifest's upload is one
// `cargoship delete --allow-unreadable` deletes; a final manifest's is one no
// cargoship command deletes, so its object is removed by hand.
func TestPrune_ADamagedNestedManifestGivesTheDeleteThatDeletesIt(t *testing.T) {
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
			url := "s3://" + e.bucket + "/" + n.bPrefix + "/uploads/" + n.b.UploadID
			// Round 14, rule I: it may be a later release's, so the way on
			// begins with the upgrade.
			way := nestedNotJudgedUpgrade + "remove that object first, unjudged, as no cargoship command deletes an " +
				"upload whose final manifest it can't read, with " + keyCommand("delete-object", "--key", e.bucket, damaged) +
				", then prune again"
			if partial {
				way = nestedNotJudgedUpgrade + "delete the upload stored there first, unjudged, with `cargoship delete " +
					shellarg.Quote(url) + " --allow-unreadable`, then prune again"
			}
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
				assert.Contains(t, msg, "; "+way, "the way on is the delete that deletes it")
				floortest.AssertEachWayOnOnce(t, msg, way)
				for _, not := range []string{"s3:GetObject", "kms:Decrypt", "retry"} {
					assert.NotContains(t, msg, not, "no grant or retry reads it")
				}
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
			}

			// The way on, followed.
			if partial {
				staleListing(t, nil) // its partial manifest was saved over 5 minutes ago
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-unreadable")
				require.NoError(t, err, "the delete the way on names deletes it:\n%s", out)
				assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.bRoot()), "B is deleted:\n%s", out)
			} else {
				e.deleteKeys(t, damaged)
			}
			stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.NoError(t, err, "then the prune goes ahead")
			assert.NotContains(t, e.keys(t, n.prefix), beside, "what the pruned version named is pruned")
		})
	}
}

// TestDelete_ADeniedListingOfTheCleanedRootNamesTheGrant pins item 3: a
// delete whose role's s3:ListBucket covers the prefix as typed, x//y, and
// not the root under it path.Join cleaned, x/y/uploads/<id>/, is refused by
// the nested look, whatever the flags, as the unknown authorizes no
// deletion; but it said to retry once S3 lists it, which S3 never does for
// that role. It names the grant on that root now, once, and no retry.
func TestDelete_ADeniedListingOfTheCleanedRootNamesTheGrant(t *testing.T) {
	e := newUploadEmulator(t)
	top := fmt.Sprintf("delete-3166-r13-%d", time.Now().UnixNano())
	prefix := top + "//y"
	id := e.uploadedIDWith(t, writeSourceTree(t, maps.Clone(files2052)), prefix, "--force-direct-upload")
	e.asBeforeTheFix2052(t, prefix, id)
	cleaned := top + "/y/uploads/" + id + "/"
	require.NotEmpty(t, e.keys(t, strings.TrimSuffix(cleaned, "/")), "its files are under the prefix cleaned")
	raceProxy(t, deniedListOf3166(cleaned))
	before := e.keys(t, top)

	for _, args := range [][]string{{"--yes"}, deleteFlags3166[0], deleteFlags3166[1]} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id,
			"--region", testRegion}, args...)...)
		t.Log(out, err)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		msg := err.Error()
		grant := fmt.Sprintf("allow s3:ListBucket on bucket %q for the prefix %q, then run it again", e.bucket, cleaned)
		assert.Contains(t, msg, nestedLookFact+": "+grant, "it names the grant on that root")
		floortest.AssertEachWayOnOnce(t, msg, grant)
		assert.NotContains(t, msg, "retry once S3 lists it", "no retry lists it")
		assert.Equal(t, before, e.keys(t, top), "%v: nothing is deleted:\n%s", args, out)
	}
}
