//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// The #3167 review: a fleet writer's cycle lists one key in each tree where
// a release before v0.58.0 stored the uploads of its prefix (the rooted
// /writers/<id>/uploads/ among them), and the writer policy denied that
// listing, so every cycle of every minted writer warned of it, forever,
// with no word of how to end it. The policy now grants it, a listing
// alone; a denial that remains, as under a policy made before v0.58.0,
// names the grant and the one statement to add (#3250 review), and the
// heartbeat carries it.

// TestRunOneSync_AMintedWritersLookIsAnswered pins a cycle of a writer
// whose role is the minted policy's (fleetRoleS3 follows
// fleet.WriterIAMPolicy): with nothing in the trees it warns of nothing,
// and an upload a release before v0.58.0 stored in one refuses it, the
// rooted ones included, which the policy denied the look in.
func TestRunOneSync_AMintedWritersLookIsAnswered(t *testing.T) {
	ctx := context.Background()

	t.Run("nothing there, no warning", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 minted a\n"})
		p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
		for cycle := range 2 {
			var res *syncRunResult
			var err error
			stderr := captureStderr(t, func() { res, err = runOneSync(ctx, p) })
			require.NoError(t, err, "cycle %d", cycle)
			assert.Empty(t, res.PreFloorWarning, "cycle %d", cycle)
			assert.Empty(t, res.PreFloorUnchecked, "cycle %d", cycle)
			assert.NotContains(t, stderr, "S3 denied the listing", "cycle %d", cycle)
			touchFile(t, src, "a.txt", "cargoship-test 3167 minted a, v2\n", time.Now().Add(-time.Hour))
		}
		require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	})

	for _, form := range preFloorForms3167(pipeline.WriterPrefix("", "w1")) {
		t.Run(form.name+", refused", func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 minted b\n"})
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
			plantPreFloor3167(t, e, form.key)
			before := bucketKeys3167(t, e)
			_, err := runOneSync(ctx, p)
			assertPreFloorRefusal3167(t, e, "", err, form.key)
			assert.Equal(t, before, bucketKeys3167(t, e), "the cycle stores nothing")
		})
	}
}

// TestGhostshipRun_ADeniedLookIsInTheHeartbeat pins a writer whose policy
// was made before v0.58.0, which lets it list its own prefix and none of
// the rooted trees, so it denies the look: the agent warns of it, naming
// the s3:ListBucket grant and the one statement to add to the policy,
// which the policy WriterIAMPolicy emits now has (#3250 review); the cycle
// goes on; and its heartbeat carries the prefixes denied
// (pre_floor_unchecked) and the warning, which fleet status shows and
// --json carries.
func TestGhostshipRun_ADeniedLookIsInTheHeartbeat(t *testing.T) {
	const base = "fleet3167h"
	e := newUploadEmulator(t)
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		if r.URL.Query().Has("list-type") && strings.HasPrefix(r.URL.Query().Get("prefix"), "/") {
			answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
			return
		}
		forward.ServeHTTP(w, r)
	})
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 heartbeat\n"})
	prefix := pipeline.WriterPrefix(base, "w1")
	denied := []string{"/" + prefix + "/uploads/", "/" + prefix + "//uploads/"}
	grant := "Allow s3:ListBucket on s3://" + e.bucket + " for the prefixes " + denied[0] + " and " + denied[1]
	policy, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{Bucket: e.bucket, DataPrefix: prefix, Region: testRegion,
		WriteOnly: true})
	require.NoError(t, err)
	var doc struct{ Statement []json.RawMessage }
	require.NoError(t, json.Unmarshal([]byte(policy), &doc))
	var way string
	for _, st := range doc.Statement {
		var compact bytes.Buffer
		require.NoError(t, json.Compact(&compact, st))
		if strings.Contains(compact.String(), `"Sid":"WriterListPreFloorTrees"`) {
			way = "add this statement to the writer's policy, and change nothing else in it: " + compact.String()
		}
	}
	require.NotEmpty(t, way, policy)

	var buf bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/" + base, "--writer-id", "w1", "--once", "--ignore-budget",
		"--region", testRegion, "--manifest-cache-dir", t.TempDir()})
	stderr := captureStderr(t, func() { err = c.Execute() })
	t.Log(buf.String(), stderr)
	require.NoError(t, err, "the cycle goes on, as it destroys nothing:\n%s", buf.String())
	require.Len(t, deletionTestVersions(t, e, prefix), 1, "the cycle stores its version")
	out := buf.String() + stderr
	assert.Contains(t, out, "couldn't be checked: S3 denied the listing")
	assert.Contains(t, out, grant)
	assert.NotContains(t, out, "iam-policy")

	var jout, jerr bytes.Buffer
	fc := NewFleetCmd()
	fc.SetOut(&jout)
	fc.SetErr(&jerr)
	fc.SilenceUsage = true
	fc.SetArgs([]string{"status", "s3://" + e.bucket + "/" + base, "--json", "--region", testRegion})
	status := captureStdout(t, func() { err = fc.Execute() }) + jout.String()
	require.NoError(t, err, "%s\n%s", status, jerr.String())
	var rows []struct {
		WriterID string `json:"writer_id"`
		Sources  []struct {
			Warning           string   `json:"warning"`
			PreFloorUnchecked []string `json:"pre_floor_unchecked"`
		} `json:"sources"`
	}
	require.NoError(t, json.Unmarshal([]byte(status), &rows), status)
	require.Len(t, rows, 1, status)
	require.Len(t, rows[0].Sources, 1, status)
	assert.Equal(t, denied, rows[0].Sources[0].PreFloorUnchecked, "fleet status --json carries the prefixes denied")
	assert.Contains(t, rows[0].Sources[0].Warning, grant)
	assert.Contains(t, rows[0].Sources[0].Warning, way, "the heartbeat names the statement, as the policy has it")

	table, err := runOut(t, NewFleetCmd(), "status", "s3://"+e.bucket+"/"+base, "--region", testRegion)
	require.NoError(t, err, table)
	assert.Contains(t, table, "warning: whether a release before v0.58.0 stored an upload in", "fleet status shows it")
	assert.Contains(t, table, "S3 denied the listing")
	assert.Contains(t, table, way, "fleet status shows the statement")
}
