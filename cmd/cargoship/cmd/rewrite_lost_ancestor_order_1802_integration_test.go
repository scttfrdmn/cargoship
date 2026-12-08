//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRewriteLostWarning_TheDeleteOrderIsTheChainsNotTheRefusals pins #1802's
// review round 2 (F1): delete's refusal names the versions that build on an
// upload in S3 list order, by upload ID, which is the oldest day first and
// random within a day, not chain order. The ancestor's warning said to delete
// them "in the order the refusal names them". With X←Y1←Y2 and Y1's ID sorting
// first, that is Y1 first, which delete refuses, and a user may then pass
// --allow-dependents and strand Y2. The warning says the furthest down the
// chain first, which works whatever the IDs.
func TestRewriteLostWarning_TheDeleteOrderIsTheChainsNotTheRefusals(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1802 a\n", "b.txt": "cargoship-test 1802 b\n"})
	const prefix = "ancestor-order-1802"
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }
	incremental := func(on, body string, known ...string) string {
		t.Helper()
		touchFile(t, src, "a.txt", "cargoship-test 1802 a, "+body+"\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on))
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}

	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	x := e.newUploadID(t, prefix)
	// Y2 builds on Y1. An ID's random part is drawn per upload, so draw both
	// until Y1's sorts first, as one of two versions of a day does: the
	// refusal then names Y1 first, against the chain. A pair that sorts the
	// other way is deleted, Y2 first, as a delete refuses a version another
	// builds on. Each pair sorts so half the time, so no cap is needed.
	// Drawing Y2 alone against one Y1 failed whenever Y1's random part was
	// high: 31 draws all sorted first in about 1 run in 32 (#1985).
	var y1, y2 string
	for i := 0; ; i++ {
		y1 = incremental(x, fmt.Sprintf("two, draw %d", i), x)
		y2 = incremental(y1, fmt.Sprintf("three, draw %d", i), x, y1)
		if y1 < y2 {
			t.Logf("pair %d: Y1 %s sorts before Y2 %s", i+1, y1, y2)
			break
		}
		for _, id := range []string{y2, y1} {
			out, err := runOut(t, NewDeleteCmd(), url(id), "--region", testRegion, "--yes")
			require.NoError(t, err, "delete of %s:\n%s", id, out)
		}
	}

	k := prefix + "/uploads/" + x + "/k"
	warning := rewriteLostWarning(syncRunParams{bucket: e.bucket, prefix: prefix},
		manifestcache.Rewrite{UploadID: x, At: time.Unix(0, 0), Objects: []string{k, "x"}}, []string{k}, true)
	t.Log(warning)
	assert.Contains(t, warning, "then delete those you don't need, the furthest down the chain first (a delete "+
		"refuses one another version builds on, and names it), and upload "+x+" last.")
	assert.NotContains(t, warning, "order the refusal names", "the refusal's order is the IDs', not the chain's")

	// The refusal of X names Y1 first.
	out, err := runOut(t, NewDeleteCmd(), url(x), "--region", testRegion, "--yes")
	require.Error(t, err, "delete removed a version two build on:\n%s", out)
	assert.Contains(t, err.Error(), "2 dependent upload(s) ("+y1+", "+y2+")", "in ID order")

	// Deleting in that order is refused at Y1, naming Y2, as the warning says.
	out, err = runOut(t, NewDeleteCmd(), url(y1), "--region", testRegion, "--yes")
	require.Error(t, err, "delete removed a version another builds on:\n%s", out)
	assert.Contains(t, err.Error(), "1 dependent upload(s) ("+y2+")")

	// The warning's order works: Y2, then Y1, then X.
	for _, id := range []string{y2, y1, x} {
		out, err = runOut(t, NewDeleteCmd(), url(id), "--region", testRegion, "--yes")
		require.NoError(t, err, "delete of %s:\n%s", id, out)
		assert.NotContains(t, strings.Join(e.keys(t, prefix), "\n"), manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
	}
}
