//go:build integration

package cmd

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #3167 removed the layouts a release before v0.58.0 stored uploads in and
// no release since writes: the key before #1012 (p//uploads/, /uploads/ at a
// bucket root) and the rooted one of s3://b//p (/p/uploads/, and its sync's
// /p//uploads/). Each reader reads one prefix. A removed layout keeps its
// detection and loses only its interpretation (CS-13(b)): a command that
// meets an upload stored in one refuses it as the format floor refuses what
// such a release wrote, exit 1 before its first write, naming it, and never
// takes it for absent, for another upload's, or for deletable; a command
// that only passes over it warns so, and acts on nothing it holds.

// preFloorID3167 is the upload a release before v0.58.0 stored.
const preFloorID3167 = "20261101-3167a1b2c3d4e5f6"

// preFloorForms3167 are the removed layouts, each by the key of the
// manifest of preFloorID3167 an upload to prefix stored there.
func preFloorForms3167(prefix string) []struct{ name, key string } {
	name := manifest.ManifestFileNameGZ
	if prefix == "" {
		return []struct{ name, key string }{{"before #1012, at a bucket root", "/uploads/" + preFloorID3167 + "/" + name}}
	}
	return []struct{ name, key string }{
		{"before #1012", prefix + "//uploads/" + preFloorID3167 + "/" + name},
		{"rooted", "/" + prefix + "/uploads/" + preFloorID3167 + "/" + name},
		{"rooted, of a sync", "/" + prefix + "//uploads/" + preFloorID3167 + "/" + name},
	}
}

// bucketKeys3167 lists every key in e's bucket.
func bucketKeys3167(t *testing.T, e *uploadEmulator) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// plantPreFloor3167 stores key, the manifest of an upload a release before
// v0.58.0 stored, and checks the emulator keeps it as spelled.
func plantPreFloor3167(t *testing.T, e *uploadEmulator, key string) {
	t.Helper()
	e.putObject(t, key, "cargoship-test 3167: a manifest no release since reads\n")
	require.Contains(t, bucketKeys3167(t, e), key, "the emulator stores the key as spelled")
}

// assertPreFloorRefusal3167 fails t unless err, of a run that printed out,
// is the floor's refusal of key, exit 1, with its way on once, and not a
// not-found.
func assertPreFloorRefusal3167(t *testing.T, e *uploadEmulator, out string, err error, key string) {
	t.Helper()
	require.Error(t, err, "an upload a release before v0.58.0 stored at %s refuses the run:\n%s", key, out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	msg := err.Error()
	assert.Contains(t, msg, floor.Message)
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+key, "it names the object")
	assert.NotContains(t, msg, "not found")
	floortest.AssertEachWayOnOnce(t, msg, manifest.PreFloorLayoutWayOn)
}

// syncTwice3167 stores two versions of a dataset at prefix, and returns its
// dataset ID and the upload ID of each, oldest first.
func syncTwice3167(t *testing.T, e *uploadEmulator, prefix string) (string, []string) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 3167 a, v2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	return vs[0].DatasetID, []string{vs[0].UploadID, vs[1].UploadID}
}

// TestReads_RefuseAnUploadStoredInARemovedLayout pins the reads by ID: an
// upload whose canonical keys all miss is looked for in each removed tree,
// with one LIST of one key of its root there, and what is found is refused
// as the floor refuses it, never read, nor reported not found. A delete of
// it deletes nothing.
func TestReads_RefuseAnUploadStoredInARemovedLayout(t *testing.T) {
	for _, prefix := range []string{"p3167r", ""} {
		for _, form := range preFloorForms3167(prefix) {
			t.Run(form.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				plantPreFloor3167(t, e, form.key)
				before := bucketKeys3167(t, e)
				url := "s3://" + e.bucket + "/" + manifest.UploadsPrefix(prefix) + preFloorID3167
				for _, run := range []struct {
					name string
					cmd  *cobra.Command
					args []string
				}{
					{"restore", NewRestoreCmd(), []string{url, filepath.Join(t.TempDir(), "out"), "--all"}},
					{"verify", NewVerifyCmd(), []string{url}},
					{"list", NewListCmd(), []string{url}},
					{"info", NewInfoCmd(), []string{url}},
					{"delete", NewDeleteCmd(), []string{url, "--yes"}},
					{"delete --allow-unreadable", NewDeleteCmd(), []string{url, "--yes", "--allow-unreadable"}},
				} {
					out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
					t.Log(run.name, out, err)
					assertPreFloorRefusal3167(t, e, out, err, form.key)
					assert.Equal(t, before, bucketKeys3167(t, e), "%s changes nothing", run.name)
				}
			})
		}
	}
}

// TestDestroyers_RefuseBesideAnUploadStoredInARemovedLayout pins the
// commands that delete, rewrite or tag what they act on: each refuses, exit
// 1 before its first write, while a removed tree of the prefix holds an
// upload a release before v0.58.0 stored, naming it; nothing is deleted, nor
// tagged. Scuttle, which lists all of the prefix, finds the one under it in
// its listing too.
func TestDestroyers_RefuseBesideAnUploadStoredInARemovedLayout(t *testing.T) {
	const prefix = "p3167d"
	for _, form := range preFloorForms3167(prefix) {
		t.Run(form.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ds, ids := syncTwice3167(t, e, prefix)
			plantPreFloor3167(t, e, form.key)
			before := bucketKeys3167(t, e)
			at := "s3://" + e.bucket + "/" + prefix
			for _, run := range []struct {
				name string
				cmd  *cobra.Command
				args []string
			}{
				{"delete", NewDeleteCmd(), []string{at + "/uploads/" + ids[1], "--yes", "--allow-dependents"}},
				{"delete --dry-run", NewDeleteCmd(), []string{at + "/uploads/" + ids[1], "--dry-run"}},
				{"dataset prune", NewDatasetCmd(), []string{"prune", at, "--dataset-id", ds, "--keep-last", "1", "--force"}},
				{"lifecycle tag-existing", NewLifecycleCmd(), []string{"tag-existing", at}},
				{"balance --execute", NewBalanceCmd(), []string{at + "/uploads/" + ids[1], "--execute", "--yes",
					"--threshold", "1.01"}},
				{"scuttle", NewScuttleCmd(), []string{"--bucket", e.bucket, "--prefix", prefix, "--force"}},
			} {
				out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
				t.Log(run.name, out, err)
				assertPreFloorRefusal3167(t, e, out, err, form.key)
				assert.Equal(t, before, bucketKeys3167(t, e), "%s deletes nothing", run.name)
			}
			for _, k := range e.keys(t, prefix) {
				tags, err := e.s3.GetObjectTagging(context.Background(), &s3.GetObjectTaggingInput{Bucket: aws.String(e.bucket),
					Key: aws.String(k)})
				require.NoError(t, err)
				assert.Empty(t, tags.TagSet, "%s is tagged", k)
			}
		})
	}
}

// TestGhostshipPurge_RefusesBesideAnUploadStoredInARemovedLayout pins
// scuttle --purge-data of a writer whose data prefix holds, in a removed
// tree, an upload a release before v0.58.0 stored: it is refused before the
// IAM identity is revoked, and nothing is deleted.
func TestGhostshipPurge_RefusesBesideAnUploadStoredInARemovedLayout(t *testing.T) {
	at := pipeline.WriterPrefix("nas3167", "w1")
	for _, form := range preFloorForms3167(at) {
		t.Run(form.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 purge\n"})
			out, err := e.upload(t, src, "nas3167", "--writer-id", "w1")
			require.NoError(t, err, out)
			plantPreFloor3167(t, e, form.key)
			before := bucketKeys3167(t, e)
			out, err = runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas3167", "--yes", "--region", testRegion)
			t.Log(out, err)
			assertPreFloorRefusal3167(t, e, out, err, form.key)
			assert.NotContains(t, out, "Revoked IAM identity")
			assert.Equal(t, before, bucketKeys3167(t, e))
		})
	}
}

// TestSync_RefusesBesideADatasetStoredInARemovedLayout pins the writes that
// destroy nothing: a sync to a prefix a removed tree of holds an upload a
// release before v0.58.0 stored would start another dataset beside it, so
// it is refused, --force too, and stores nothing.
func TestSync_RefusesBesideADatasetStoredInARemovedLayout(t *testing.T) {
	const prefix = "p3167s"
	for _, form := range preFloorForms3167(prefix) {
		t.Run(form.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			plantPreFloor3167(t, e, form.key)
			before := bucketKeys3167(t, e)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 sync\n"})
			for _, args := range [][]string{nil, {"--force"}} {
				out, err := runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region",
					testRegion}, args...)...)
				t.Log(args, out, err)
				assertPreFloorRefusal3167(t, e, out, err, form.key)
				assert.Equal(t, before, bucketKeys3167(t, e), "%v stores nothing", args)
			}
		})
	}
}

// TestRunOneSync_RefusesBesideADatasetStoredInARemovedLayout pins a fleet
// writer's cycle, which lists its versions as sync does: it is refused with
// the floor's way on alone, since no full version gets past the upload.
func TestRunOneSync_RefusesBesideADatasetStoredInARemovedLayout(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3167 cycle\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	form := preFloorForms3167(p.prefix)[0]
	plantPreFloor3167(t, e, form.key)
	before := bucketKeys3167(t, e)
	_, err := runOneSync(context.Background(), p)
	require.Error(t, err)
	assertPreFloorRefusal3167(t, e, "", err, form.key)
	assert.NotContains(t, err.Error(), "--force")
	assert.Equal(t, before, bucketKeys3167(t, e))
}

// TestPassOver_WarnsOfAnUploadStoredInARemovedLayout pins the commands that
// pass over the trees: dataset versions, list and diff, and a restore of a
// dataset, warn of the upload in the floor's terms, read nothing of it, and
// go on.
func TestPassOver_WarnsOfAnUploadStoredInARemovedLayout(t *testing.T) {
	const prefix = "p3167p"
	e := newUploadEmulator(t)
	ds, ids := syncTwice3167(t, e, prefix)
	form := preFloorForms3167(prefix)[1]
	plantPreFloor3167(t, e, form.key)
	at := "s3://" + e.bucket + "/" + prefix
	for _, run := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"dataset versions", NewDatasetCmd(), []string{"versions", at, "--dataset-id", ds}},
		{"dataset list", NewDatasetCmd(), []string{"list", at}},
		{"dataset diff", NewDatasetCmd(), []string{"diff", at, "--dataset-id", ds, "--from", ids[0], "--to", ids[1]}},
		{"restore --dataset-id", NewRestoreCmd(), []string{at, filepath.Join(t.TempDir(), "out"), "--dataset-id", ds, "--all"}},
	} {
		out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
		t.Log(run.name, out, err)
		require.NoError(t, err, "%s passes over it:\n%s", run.name, out)
		assert.Contains(t, out, "⚠️  s3://"+e.bucket+"/"+form.key, "%s names it", run.name)
		assert.Contains(t, out, floor.Message)
	}
}

// TestFleetStatus_NamesAnUploadStoredInARemovedLayout pins fleet status of
// a writer with no heartbeat whose listing finds an upload a release before
// v0.58.0 stored under writers/<id>//uploads/: it is named, as the floor
// refuses it, and not counted a backup.
func TestFleetStatus_NamesAnUploadStoredInARemovedLayout(t *testing.T) {
	e := newUploadEmulator(t)
	key := pipeline.WriterPrefix("fleet3167", "w1") + "//uploads/" + preFloorID3167 + "/" + manifest.ManifestFileNameGZ
	plantPreFloor3167(t, e, key)
	for _, json := range []bool{false, true} {
		args := []string{"status", "s3://" + e.bucket + "/fleet3167", "--region", testRegion}
		if json {
			args = append(args, "--json")
		}
		out, err := runOut(t, NewFleetCmd(), args...)
		t.Log(out, err)
		require.NoError(t, err, out)
		assert.Contains(t, out, floor.Message)
		assert.Contains(t, out, "s3://"+e.bucket+"/"+key)
		if json {
			assert.Contains(t, out, `"pre_floor_upload"`)
			assert.Contains(t, out, `"completed_backup": false`)
		} else {
			assert.Contains(t, out, "no backup completed yet")
		}
	}
}

// preFloorDenied3167 fronts the emulator with a proxy that denies every
// listing of a removed tree (one with a leading slash, or an empty segment
// before uploads/), as a policy that scopes s3:ListBucket to the prefix
// denies the rooted ones.
func preFloorDenied3167(t *testing.T) {
	t.Helper()
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		p := r.URL.Query().Get("prefix")
		if r.URL.Query().Has("list-type") && (strings.HasPrefix(p, "/") || strings.Contains(p, "//uploads/")) {
			answerS3Error3139(w, http.StatusForbidden, "AccessDenied")
			return
		}
		forward.ServeHTTP(w, r)
	})
}

// TestPreFloorDenied_DestroyersRefuseAndTheRestGoOn pins the split of a look
// S3 denies (the design approved on #3167): the unknown never authorizes a
// deletion, so a command that destroys refuses, naming the grant, unless it
// may leave the trees unchecked (delete's --allow-unreadable), when it says
// it left them; a write that destroys nothing warns and goes on; a read by
// ID isn't a not-found; and a command that passes over the trees warns.
func TestPreFloorDenied_DestroyersRefuseAndTheRestGoOn(t *testing.T) {
	const prefix = "p3167x"
	e := newUploadEmulator(t)
	ds, ids := syncTwice3167(t, e, prefix)
	preFloorDenied3167(t)
	at := "s3://" + e.bucket + "/" + prefix
	grant := "Allow s3:ListBucket on s3://" + e.bucket + " for the prefixes " + prefix + "//uploads/, /" + prefix +
		"/uploads/ and /" + prefix + "//uploads/"

	t.Run("destroyers refuse", func(t *testing.T) {
		before := bucketKeys3167(t, e)
		for _, run := range []struct {
			name string
			cmd  *cobra.Command
			args []string
			way  string // the flag its refusal names, "" for none
		}{
			{"delete", NewDeleteCmd(), []string{at + "/uploads/" + ids[1], "--yes", "--allow-dependents"}, "--allow-unreadable"},
			{"dataset prune", NewDatasetCmd(), []string{"prune", at, "--dataset-id", ds, "--keep-last", "1", "--force"}, ""},
			{"lifecycle tag-existing", NewLifecycleCmd(), []string{"tag-existing", at}, ""},
			{"balance --execute", NewBalanceCmd(), []string{at + "/uploads/" + ids[1], "--execute", "--yes", "--threshold",
				"1.01"}, ""},
			{"scuttle", NewScuttleCmd(), []string{"--bucket", e.bucket, "--prefix", prefix, "--force"}, ""},
		} {
			out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
			t.Log(run.name, out, err)
			require.Error(t, err, "%s: whether a removed tree holds an upload is unknown:\n%s", run.name, out)
			assert.Equal(t, ExitError, ExitCode(err), out)
			msg := err.Error()
			assert.Contains(t, msg, "couldn't be checked: S3 denied the listing")
			assert.Contains(t, msg, "Nothing was changed. "+grant)
			if run.way != "" {
				assert.Contains(t, msg, "or re-run with "+run.way+" to leave them unchecked")
			} else {
				assert.NotContains(t, msg, "re-run with")
			}
			assert.False(t, floor.Refused(err), "nothing was found to refuse")
			assert.Equal(t, before, bucketKeys3167(t, e), "%s deletes nothing", run.name)
		}
	})

	t.Run("a read by ID isn't a not-found", func(t *testing.T) {
		out, err := runOut(t, NewInfoCmd(), at+"/uploads/20261101-ffffffffffffffff", "--region", testRegion)
		t.Log(out, err)
		require.Error(t, err)
		assert.True(t, manifest.IsPreFloorUnread(err), "%v", err)
		assert.False(t, manifest.IsNotFound(err), "%v", err)
		assert.Contains(t, err.Error(), "isn't stored where this release reads it")
		assert.Contains(t, err.Error(), "Allow s3:ListBucket")
	})

	t.Run("pass-over commands warn", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "versions", at, "--dataset-id", ds, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "couldn't be checked: S3 denied the listing")
	})

	t.Run("a sync warns and goes on", func(t *testing.T) {
		src := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 3167 denied sync\n"})
		out, err := runOut(t, NewSyncCmd(), src, at+"-new", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "couldn't be checked: S3 denied the listing")
		assert.Len(t, deletionTestVersions(t, e, prefix+"-new"), 1, "the sync stores its version")
	})

	t.Run("delete --allow-unreadable goes on, saying so", func(t *testing.T) {
		out, err := runOut(t, NewDeleteCmd(), at+"/uploads/"+ids[1], "--yes", "--allow-dependents", "--allow-unreadable",
			"--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "were not checked for an upload a release before v0.58.0 stored there (--allow-unreadable)")
		assert.Len(t, deletionTestVersions(t, e, prefix), 1, "the upload is deleted")
	})
}
