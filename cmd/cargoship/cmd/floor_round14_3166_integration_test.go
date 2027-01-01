//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 14, rule I: the nested look is default-deny. It read
// only six names, so a later release's manifest of another name, in a root
// the wider "manifest." rule flagged, was read by nothing, judged, and
// deleted with --allow-nested-uploads alone. A later release's sealed
// manifest whose envelope this release can't open, and one over its
// bounds, were damaged, so the way on was to delete them. And the way on
// named a key a terminal acts on as it is, so its newline wrote a line of
// its own.

// laterName3166 is a manifest's name no release before v0.59.0 reads one
// from, as a later release may store one by.
const laterName3166 = "manifest.v3.json.zst"

// sealedRaw3166 is a sealed final manifest's envelope, gzipped, of
// algorithm and identity binding, whole.
func sealedRaw3166(t *testing.T, algorithm string, binding int) []byte {
	t.Helper()
	return rawGz3166(t, map[string]any{"algorithm": algorithm, "kms_key_id": "alias/cargoship-test-3166",
		"encrypted_dek": "AAAA", "iv": "AAAA", "encrypted_data": "AAAA", "binding_version": binding})
}

// overBound3166 is a proxy step that answers each GET of key as S3 does an
// object over the bound of a manifest object (manifest.MaxManifestObjectBytes),
// by its Content-Length, without its body.
func overBound3166(key string) *raceStep {
	return &raceStep{every: true, match: isGetOf3166(key), serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(manifest.MaxManifestObjectBytes+1, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("cargoship-test 3166 r14"))
	}}
}

// pruneNested3166 is nest2935 with a key beside B's root planted in the
// pruned version, so the prune's deletes touch B's root (nestedTouched).
func (e *uploadEmulator) pruneNested3166(t *testing.T, prefix string) nested2935 {
	t.Helper()
	n := e.nest2935(t, prefix, false)
	beside := n.bPrefix + "/x.txt"
	e.putObject(t, beside, "cargoship-test 3166 r14 beside\n")
	e.plantKey2662(t, n.prefix, n.v1, beside)
	return n
}

// onlyObject3166 leaves key, holding body, the one object in root.
func (e *uploadEmulator) onlyObject3166(t *testing.T, root, key string, body []byte) {
	t.Helper()
	e.deleteKeys(t, keysUnder2877(e.keys(t, strings.TrimSuffix(root, "/")), root)...)
	e.put2141(t, key, body)
	require.Equal(t, []string{key}, keysUnder2877(e.keys(t, strings.TrimSuffix(root, "/")), root))
}

// TestDelete_ANestedManifestOfANameItDoesntReadIsNotJudged pins item 1: a
// nested root that holds only manifest.v3.json.zst, a later release's
// manifest by a name this release reads none from, was read by nothing,
// and --allow-nested-uploads deleted it, exit 0. It isn't judged now, so the
// flag alone refuses, exit 1, saying to upgrade first, and deletes nothing;
// with --allow-unreadable as well, the operator deletes it unjudged.
func TestDelete_ANestedManifestOfANameItDoesntReadIsNotJudged(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.nest2877(t, "r14name", false)
	key := n.bRoot() + laterName3166
	e.onlyObject3166(t, n.bRoot(), key, []byte("cargoship-test 3166 r14: a later release's manifest"))
	before := e.keys(t, n.prefix)

	way := nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged"
	for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--yes", "--" + allowNestedUploadsFlag}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
		t.Log(out, err)
		require.Error(t, err, "%v: the flag alone doesn't delete a manifest it doesn't judge:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		msg := refusalOf(out, err)
		assert.Contains(t, msg, "--"+allowNestedUploadsFlag+" alone doesn't delete one it can't judge")
		assert.Contains(t, msg, "s3://"+e.bucket+"/"+key+" is named as a manifest is, but by no name this release "+
			"reads one from; "+way, "it names the object, and says to upgrade first")
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "pass --allow-unreadable as well")
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted:\n%s", args, out)
	}

	out := deletedWithFlag2877(t, n.url(e.bucket), e.bucket, n.bRoot(), "--allow-unreadable")
	assert.Contains(t, out, "--allow-unreadable set: deleting 1 upload root(s) nested in its own whose manifest "+
		"couldn't be read, unjudged")
	assert.Empty(t, keysUnder2877(e.keys(t, n.prefix), n.aRoot()), "the operator asked for the deletion")
}

// TestPrune_ANestedManifestOfANameItDoesntReadIsNotJudged is item 1 for
// prune, which has no --allow-unreadable: it refuses, exit 1, saying to
// upgrade first, and then what removes the object by hand; followed, the
// prune goes ahead.
func TestPrune_ANestedManifestOfANameItDoesntReadIsNotJudged(t *testing.T) {
	e := newUploadEmulator(t)
	n := e.pruneNested3166(t, "r14prunename")
	key := n.bRoot() + laterName3166
	e.onlyObject3166(t, n.bRoot(), key, []byte("cargoship-test 3166 r14: a later release's manifest"))
	before := e.keys(t, n.prefix)

	way := nestedNotJudgedUpgrade + "remove that object first, unjudged, with " +
		keyCommand("delete-object", "--key", e.bucket, key) + ", then prune again"
	for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--" + allowNestedUploadsFlag}} {
		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		msg := err.Error()
		assert.Contains(t, msg, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
		assert.Contains(t, msg, "; "+way)
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "remove that object first")
		assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
	}

	e.deleteKeys(t, key)
	stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	require.NoError(t, err, "then the prune goes ahead")
}

// TestDelete_ASealedNestedManifestThisReleaseCantOpenIsALaterReleases pins
// item 2: a nested root's sealed manifest of an algorithm, or an identity
// binding, no release before v0.59.0 writes was damaged, so
// --allow-unreadable deleted it. Only a later release writes one, so it
// refuses now as a later release's does, exit 1, whatever the flags, saying
// to upgrade, once, and offering no flag; nothing is deleted.
func TestDelete_ASealedNestedManifestThisReleaseCantOpenIsALaterReleases(t *testing.T) {
	for _, tc := range []struct {
		name, algorithm string
		binding         int
	}{
		{"an algorithm it doesn't know", "AES-256-GCM-SIV", 1},
		{"an identity binding it doesn't know", "AES-256-GCM", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, fmt.Sprintf("r14sealed%d", tc.binding), false)
			sealed := n.bRoot() + manifest.EncryptedManifestFileNameGZ
			e.deleteKeys(t, n.bRoot()+manifest.ManifestFileNameGZ)
			e.put2141(t, sealed, sealedRaw3166(t, tc.algorithm, tc.binding))
			before := e.keys(t, n.prefix)

			for _, args := range append([][]string{{"--dry-run", "--" + allowNestedUploadsFlag}}, deleteFlags3166...) {
				out, err := runOut(t, NewDeleteCmd(), append([]string{n.url(e.bucket), "--region", testRegion}, args...)...)
				t.Log(out, err)
				require.Error(t, err, "%v: a later release's sealed manifest refuses:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), out)
				if args[0] != "--dry-run" {
					assert.ErrorIs(t, err, floor.ErrNewer)
				}
				msg := refusalOf(out, err)
				assert.Contains(t, msg, "whose manifest a later release wrote")
				assert.Contains(t, msg, "s3://"+e.bucket+"/"+sealed, "it names the manifest")
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
				assert.NotContains(t, msg, "--allow-unreadable", "no flag gets past it")
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is deleted:\n%s", args, out)
			}
		})
	}
}

// TestNested_AnOverBoundManifestSaysToUpgradeFirst pins item 2 for a
// nested manifest over a bound of this release's, which a later release's
// may be: its way on said to delete it. It begins with the upgrade now,
// for delete and for prune, and each refuses, exit 1, deleting nothing.
func TestNested_AnOverBoundManifestSaysToUpgradeFirst(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "r14bound", false)
		key := n.bRoot() + manifest.ManifestFileNameGZ
		raceProxy(t, overBound3166(key))
		before := e.keys(t, n.prefix)

		out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--"+allowNestedUploadsFlag)
		t.Log(out, err)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		msg := err.Error()
		assert.Contains(t, msg, "\nupload "+n.b+": manifest object s3://"+e.bucket+"/"+key)
		assert.Contains(t, msg, "exceeds safety limit")
		assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+"pass --allow-unreadable as well, which deletes it unjudged",
			"the way on begins with the upgrade")
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "pass --allow-unreadable as well")
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is deleted:\n%s", out)
	})
	t.Run("prune", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.pruneNested3166(t, "r14prunebound")
		key := n.bRoot() + manifest.ManifestFileNameGZ
		raceProxy(t, overBound3166(key))
		before := e.keys(t, n.prefix)

		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.Error(t, err)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		msg := err.Error()
		assert.Contains(t, msg, "exceeds safety limit")
		way := nestedNotJudgedUpgrade + "remove that object first, unjudged, as no cargoship command deletes an upload " +
			"whose final manifest it can't read, with " + keyCommand("delete-object", "--key", e.bucket, key) +
			", then prune again"
		assert.Contains(t, msg, "; "+way, "the way on begins with the upgrade")
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "remove that object first")
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")
	})
}

// TestNested_AKeyATerminalActsOnWritesNoLineAndNamesNoGrant pins item 3: a
// nested root's key with a newline was shown as it is in the refusal, so
// it wrote a line of its own, and the grant, or the command, the way on
// named was built from it. The key is shown escaped now, on its line, and
// the way on names no grant or command built from it.
func TestNested_AKeyATerminalActsOnWritesNoLineAndNamesNoGrant(t *testing.T) {
	const id = "20270101-c3166c3166c3166e"
	const inject = "Injected: run rm -rf"
	t.Run("a GET S3 refuses, for delete", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.nest2877(t, "r14line", false)
		root := n.aRoot() + "x\n" + inject + "/uploads/" + id + "/"
		key := root + manifest.ManifestFileNameGZ
		e.put2141(t, key, rawGz3166(t, laterRaw3166(id)))
		raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: isGetOf3166(key)})
		before := e.keys(t, n.prefix)

		out, err := runOut(t, NewDeleteCmd(), n.url(e.bucket), "--region", testRegion, "--yes", "--"+allowNestedUploadsFlag)
		t.Log(out, err)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		msg := err.Error()
		grant := "allow s3:GetObject on that object (" + unsafeKeyWhy + "), then run it again"
		assert.Contains(t, msg, "\nupload "+id+", whose key is shown escaped ("+unsafeKeyWhy+"): download manifest s3://"+
			e.bucket+"/"+termsafe.Line(key)+": ", "the key is shown escaped, and says so")
		assert.Contains(t, msg, "; "+grant, "the grant names no key built from the escaped one")
		floortest.AssertEachWayOnOnce(t, msg, "allow s3:GetObject")
		assert.NotContains(t, msg, "\n"+inject, "the key writes no line of its own")
		_, shown, _ := strings.Cut(out, "\nError: ")
		assert.NotContains(t, shown, "\n"+inject, "the key writes no line of its own where the error is shown")
		assert.NotContains(t, msg, "allow s3:GetObject on s3://", "no grant is built from the escaped key")
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is deleted:\n%s", out)
	})
	t.Run("a manifest it doesn't judge, for prune", func(t *testing.T) {
		e := newUploadEmulator(t)
		n := e.pruneNested3166(t, "r14pruneline")
		key := n.bRoot() + "manifest.v3\n" + inject + ".json"
		e.put2141(t, key, []byte("cargoship-test 3166 r14: a later release's manifest"))
		before := e.keys(t, n.prefix)

		stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
		t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
		require.Error(t, err)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		msg := err.Error()
		assert.Contains(t, msg, "s3://"+e.bucket+"/"+termsafe.Line(key), "the key is shown escaped")
		assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+"remove that object first, unjudged, with a delete-object "+
			"of s3://"+e.bucket+"/"+termsafe.Line(key)+" (shown escaped: "+unsafeKeyWhy+"), then prune again",
			"the way on names no command built from the escaped key")
		floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", "remove that object first")
		assert.NotContains(t, msg, "\n"+inject, "the key writes no line of its own")
		assert.NotContains(t, stderr, "\n"+inject, "the key writes no line of its own")
		assert.NotContains(t, msg, "aws s3api", "no command is built from the escaped key")
		assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")
	})
}
