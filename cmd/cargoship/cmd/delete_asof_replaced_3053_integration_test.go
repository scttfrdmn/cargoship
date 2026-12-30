//go:build integration

package cmd

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteURL3053 is the delete URL of upload id under prefix.
func (e *uploadEmulator) deleteURL3053(prefix, id string) string {
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

// TestDelete_AsOfAfterDeletingAReplacedVersion pins #3053's first item, the
// rest of #3005 for delete: a full version counts from the version it
// records it replaced (#2886), only while that version is a member. A delete
// of that version left the full version dated by its own clock, which was
// behind, so restore --as-of a date before the deleted version picked the
// full version, or a version built on it. Now delete stores the full version
// again recording the time it counted from (not_before), as prune does since
// #3035, before it deletes anything.
func TestDelete_AsOfAfterDeletingAReplacedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053"
	ids, dataset := e.asOfFullChain3005(t, prefix)
	v3, v4 := ids[2], ids[3]
	require.Equal(t, ids[1], e.asOf3005(t, prefix, dataset, "2026-03-10"), "before the delete")
	url := e.deleteURL3053(prefix, v3)

	// The dry run names the stamp, and stores nothing.
	keys, body := e.keys(t, prefix), e.manifestBody(t, prefix, v4)
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "   Stamp:            upload "+v4+" is stored again recording that --as-of counts it from "+
		"2026-03-11T00:30:00Z, the time of upload "+v3+", which it records it replaced, and which this delete removes", out)
	assert.ElementsMatch(t, keys, e.keys(t, prefix))
	assert.Equal(t, body, e.manifestBody(t, prefix, v4))

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "✅ Stored upload "+v4+" again, recording that --as-of counts it from 2026-03-11T00:30:00Z.")
	for _, k := range e.keys(t, prefix) {
		assert.NotContains(t, k, "/uploads/"+v3+"/", "v3 is deleted")
	}
	assert.Equal(t, ids[1], e.asOf3005(t, prefix, dataset, "2026-03-10"),
		"v4 and v5 hold v3's change of 2026-03-11, so v2 is the version of 2026-03-10")
	assert.Contains(t, e.asOf3005(t, prefix, dataset, "2001-01-01"), "has no version at or before")
	assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))

	m4 := e.manifestOf(t, prefix, v4)
	assert.Equal(t, "2026-03-11T00:30:00Z", m4.NotBefore.UTC().Format(time.RFC3339), "v3's time, recorded on v4")
	assert.Equal(t, "2000-01-01T00:00:00Z", m4.CreatedAt.UTC().Format(time.RFC3339), "v4's own time is kept")
	assert.Equal(t, v3, m4.ReplacesManifestID, "v4 still records the version it replaced")
}

// TestDelete_RefusesAStampItCantStore pins #3053's refusal: a full version
// whose manifest delete can't store again with the time it counts from
// stops the delete before anything is deleted, and the refusal names the
// version, says why, and names the time.
func TestDelete_RefusesAStampItCantStore(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053-refused"
	ids, dataset := e.asOfFullChain3005(t, prefix)
	v3, v4 := ids[2], ids[3]
	url := e.deleteURL3053(prefix, v3)
	before, body := e.keys(t, prefix), e.manifestBody(t, prefix, v4)
	step := &raceStep{every: true, match: isManifestWrite(v4), status: http.StatusForbidden}
	raceProxy(t, step)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, "the dry run writes nothing, so S3 refuses nothing:\n%s", out)

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	msg := err.Error()
	t.Log(msg)
	for _, w := range []string{
		"refusing to delete " + v3 + ", so nothing was deleted",
		"version 4 (upload " + v4 + ")",
		"from 2026-03-11T00:30:00Z, the time of version 3 (upload " + v3 + "), which it records it replaced",
		"Delete can't store it: ",
		"storing its manifest again failed", "AccessDenied", "s3:PutObject on s3://",
		"run delete again",
	} {
		assert.Contains(t, msg, w)
	}
	assert.NotContains(t, msg, "prune", "the refusal is delete's")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is deleted")
	assert.Equal(t, body, e.manifestBody(t, prefix, v4), "v4's manifest is as it was")
	assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))
	step.off.Store(true)

	// Once S3 takes the write, the delete goes ahead.
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Equal(t, ids[1], e.asOf3005(t, prefix, dataset, "2026-03-10"))
	assert.True(t, strings.Contains(out, "✅ Stored upload "+v4+" again"), out)
}
