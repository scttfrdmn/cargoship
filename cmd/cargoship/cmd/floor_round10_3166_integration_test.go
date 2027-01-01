//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 10, rule A: no deletion path deletes an upload or an
// object while a manifest involved, the upload's own, final or partial, or
// one under the prefix that may build on it, is a later release's, whatever
// the flags. A pre-floor one keeps the explicit --allow-unreadable path,
// with no advice to fix access (rule H).

// laterRaw3166 is upload id's manifest as a later release writes it.
func laterRaw3166(id string) map[string]any {
	return map[string]any{"version": "2.3", "upload_id": id,
		"required_features": []any{manifest.FormatFeatureFloor, "floor-v0.59"}}
}

// belowRaw3166 is upload id's manifest as a release before v0.58.0 wrote it.
func belowRaw3166(id string) map[string]any {
	return map[string]any{"version": "2.3", "upload_id": id, "required_features": []any{}}
}

// putRawPartial3166 stores raw, gzipped, as the partial manifest of upload
// id under prefix, with a chunk its run stored, as an interrupted upload
// leaves them. It returns the upload's URL.
func (e *uploadEmulator) putRawPartial3166(t *testing.T, prefix, id string, raw map[string]any) string {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	root := prefix + "/uploads/" + id + "/"
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(root + manifest.PartialManifestFileNameGZ), Body: bytes.NewReader(buf.Bytes())})
	require.NoError(t, err)
	e.putObject(t, root+"shard-0/chunk-0.tar.zst", "cargoship-test 3166 r10 chunk of an interrupted run")
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

// deleteFlagCases are the flags each delete below is run with: none of them
// gets past a later release's manifest.
var deleteFlagCases = [][]string{
	{"--yes"},
	{"--yes", "--allow-unreadable"},
	{"--yes", "--allow-unreadable", "--allow-dependents"},
	{"--dry-run", "--allow-unreadable"},
}

// assertNoDeletionAdvice checks out, all a refused delete wrote, err its
// error, for rule A: exit 1, the upgrade once, and neither a flag that
// deletes past it nor advice to fix the access. It returns the refusal: a
// dry run's is the line it prints, and its error is silent.
func assertNoDeletionAdvice(t *testing.T, out string, err error) string {
	t.Helper()
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	msg := err.Error()
	if _, refused, ok := strings.Cut(out, "⛔ This delete would be REFUSED: "); ok {
		msg, _, _ = strings.Cut(refused, "\n")
	}
	floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
	assert.NotContains(t, out, "--allow-unreadable", "no flag gets past a later release's manifest")
	assert.NotContains(t, strings.ToLower(out), "fix the access")
	assert.NotContains(t, strings.ToLower(out), "fix access")
	assert.NotContains(t, out, "proceeding anyway")
	return msg
}

// TestDelete_ALaterReleasesPartialManifestIsRefusedWhateverTheFlags pins
// item 1: an interrupted upload whose partial manifest a later release
// wrote got "Fix the access and retry", and --allow-unreadable, which then
// deleted every object under its uploads/<id>/, of an upload that release
// was running.
func TestDelete_ALaterReleasesPartialManifestIsRefusedWhateverTheFlags(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix, id = "r10laterpartial", "20261231-3166a00000000001"
	url := e.putRawPartial3166(t, prefix, id, laterRaw3166(id))
	staleListing(t, nil) // saved long ago, so only the floor refuses it
	before := e.keys(t, prefix)
	for _, flags := range deleteFlagCases {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, flags...)...)
			t.Log(out)
			msg := assertNoDeletionAdvice(t, out, err)
			assert.Contains(t, msg, "refusing to delete upload "+id+", so nothing was deleted: it has no "+
				"final manifest, and its partial manifest can't be read")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is deleted")
		})
	}
}

// TestDelete_ALaterReleasesFinalManifestIsRefusedWhateverTheFlags pins rule
// A for the upload's own final manifest: a later release's is refused as it
// is read, whatever the flags, and the refusal says to upgrade.
func TestDelete_ALaterReleasesFinalManifestIsRefusedWhateverTheFlags(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix, id = "r10laterfinal", "20261231-3166d00000000001"
	e.putRawManifest(t, prefix, id, laterRaw3166(id))
	e.putObject(t, prefix+"/uploads/"+id+"/shard-0/chunk-0.tar.zst", "cargoship-test 3166 r10 chunk of a later release")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	before := e.keys(t, prefix)
	for _, flags := range deleteFlagCases {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, flags...)...)
			t.Log(out)
			assertNoDeletionAdvice(t, out, err)
			assert.Equal(t, before, e.keys(t, prefix), "nothing is deleted")
		})
	}
}

// TestDelete_APreFloorPartialManifestGivesItsOwnWayOn pins item 3 for
// delete: the partial manifest of an interrupted upload a release before
// v0.58.0 ran was given a final manifest's way on, to restore it and upload
// it again, which an interrupted upload can't take, and "Fix the access and
// retry". Its way on is to finish or delete it with that release, once; the
// explicit --allow-unreadable still deletes it.
func TestDelete_APreFloorPartialManifestGivesItsOwnWayOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix, id = "r10belowpartial", "20261130-3166b00000000001"
	url := e.putRawPartial3166(t, prefix, id, belowRaw3166(id))
	staleListing(t, nil)
	before := e.keys(t, prefix)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	floortest.AssertEachWayOnOnce(t, err.Error(), floor.PartialManifestWayOn, "--allow-unreadable")
	assert.NotContains(t, err.Error(), floor.ManifestWayOn, "an interrupted upload has no final manifest to restore")
	assert.NotContains(t, strings.ToLower(out), "fix the access")
	assert.Contains(t, err.Error(), "If the upload is abandoned, re-run with --allow-unreadable to delete every "+
		"object under its uploads/"+id+"/")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is deleted")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-unreadable")
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+id), "the operator asked for the deletion")
	assert.NotContains(t, out, floor.PartialManifestWayOn, "a delete that goes on states the fact alone")
}

// TestDelete_ALaterReleasesVersionUnderThePrefixStopsEveryDelete pins item
// 2: with the only manifest under the prefix that can't be read a later
// release's, final or partial, delete's guard said "re-run with
// --allow-unreadable to delete it anyway", which deleted an upload that
// version may build on.
func TestDelete_ALaterReleasesVersionUnderThePrefixStopsEveryDelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		put  func(t *testing.T, e *uploadEmulator, prefix, id string)
	}{
		{"a final manifest", func(t *testing.T, e *uploadEmulator, prefix, id string) {
			e.putRawManifest(t, prefix, id, laterRaw3166(id))
		}},
		{"a partial manifest", func(t *testing.T, e *uploadEmulator, prefix, id string) {
			e.putRawPartial3166(t, prefix, id, laterRaw3166(id))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "r10laterunder" + strings.ReplaceAll(tc.name, " ", "")
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r10 delete\n"})
			require.NoError(t, e.sync(t, src, prefix))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			tc.put(t, e, prefix, "20261231-3166c00000000001")
			staleListing(t, nil)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[0]
			before := e.keys(t, prefix+"/uploads/"+ids[0])
			require.NotEmpty(t, before)
			for _, flags := range deleteFlagCases {
				t.Run(strings.Join(flags, " "), func(t *testing.T) {
					out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, flags...)...)
					t.Log(out)
					msg := assertNoDeletionAdvice(t, out, err)
					assert.Contains(t, msg, "No flag of this release's deletes past a later release's manifest")
					assert.Equal(t, before, e.keys(t, prefix+"/uploads/"+ids[0]), "the upload is intact")
				})
			}
		})
	}
}

// TestDelete_AVersionOnALaterReleasesVersionIsRefusedWhateverTheFlags pins
// rule A for the chain a version builds on: with its parent's manifest a
// later release's, --allow-unreadable judged the version by its own data
// alone, and deleted it.
func TestDelete_AVersionOnALaterReleasesVersionIsRefusedWhateverTheFlags(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "r10laterchain"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r10 chain a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3166 r10 chain b\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, child := vs[0], vs[1]
	require.Equal(t, parent.UploadID, child.PreviousManifestID)
	e.putRawManifest(t, prefix, parent.UploadID, laterRaw3166(parent.UploadID))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child.UploadID
	before := e.keys(t, prefix)
	for _, flags := range deleteFlagCases {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, flags...)...)
			t.Log(out)
			msg := assertNoDeletionAdvice(t, out, err)
			assert.Contains(t, msg, "that chain can't be read")
			assert.NotContains(t, out, "judged by its own data alone")
			assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")
		})
	}
}

// TestDatasetDiff_ALaterReleasesVersionGetsNoAccessAdvice pins item 7 for
// dataset diff: a selector that names a version a later release wrote got
// "fix access and retry".
func TestDatasetDiff_ALaterReleasesVersionGetsNoAccessAdvice(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "r10diff"
	ds, _, v2 := e.twoVersionsNewestUnreadable(t, prefix)
	e.putRawManifest(t, prefix, v2.UploadID, laterRaw3166(v2.UploadID))
	out, err := runOut(t, NewDatasetCmd(), "diff", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--from", "1",
		"--to", v2.UploadID, "--region", testRegion)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--to: upload "+v2.UploadID+"'s manifest could not be read: ")
	assert.NotContains(t, err.Error(), "fix access")
	floortest.AssertEachWayOnOnce(t, err.Error(), floor.NewerWayOn)
}

// TestUpload_IncrementalRefusesAManifestTheFloorRefuses pins `upload
// --incremental` over a destination that holds a manifest the floor
// refuses, which may be a version the upload follows as its newest: it
// warned, and stored the version, where sync is refused. It is refused,
// exit 1, before it stores anything.
func TestUpload_IncrementalRefusesAManifestTheFloorRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  func(id string) map[string]any
		way  string
	}{
		{"a release before v0.58.0's", belowRaw3166, floor.ManifestWayOn},
		{"a later release's", laterRaw3166, floor.NewerWayOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "r10incr" + strings.ReplaceAll(strings.ReplaceAll(tc.name, " ", ""), "'", "")
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r10 a\n"})
			v1 := e.uploadedIDWith(t, src, prefix)
			prev := e.prevManifestFile(t, prefix, v1)
			e.putRawManifest(t, prefix, "20261130-3166d00000000001", tc.raw("20261130-3166d00000000001"))
			touchFile(t, src, "a.txt", "cargoship-test 3166 r10 a, v2\n", time.Now().Add(time.Minute))
			before := e.keys(t, prefix)

			out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
			t.Log(out, err)
			require.Error(t, err, "an upload went on past a manifest the floor refuses")
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "upload refused: 1 manifest(s) under the destination can't be read")
			floortest.AssertEachWayOnOnce(t, err.Error(), tc.way)
			assert.NotContains(t, err.Error(), "readable and retry")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is stored")
		})
	}
}

// TestRunOneSync_TheCacheWayOnCompletesOnAPrefixWithOldUploads pins item
// 5: the way on from a manifest cache record a release before v0.58.0
// wrote was to move it aside, then run `cargoship sync --force`. On a fleet
// upgraded from v0.57.0 the writer's prefix still holds that release's
// uploads: the full version goes past them, but every cycle after it that
// lists the prefix is refused on them, so the step didn't complete. The way
// on names their removal with that release, and, taken in its order, it
// does.
func TestRunOneSync_TheCacheWayOnCompletesOnAPrefixWithOldUploads(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	entry := p.manifestCache.EntryPath(cacheKeyFor(p))
	asFloorFile(t, entry, "")
	const old = "20261130-3166e00000000001"
	putV057Manifest3166(t, e, p.prefix, old)
	touchFile(t, src, "f0.txt", "cargoship-test 3166 r10, changed\n", time.Now().Add(-time.Hour))

	_, err = runOneSync(ctx, p)
	require.Error(t, err)
	msg := err.Error()
	t.Log(msg)
	moveAt := strings.Index(msg, "move each file named here out of")
	oldAt := strings.Index(msg, "If s3://"+e.bucket+"/"+p.prefix+" still holds uploads a release before v0.58.0 "+
		"stored, remove each with that release's `cargoship delete` too")
	forceAt := strings.Index(msg, ". Then run `")
	require.True(t, moveAt >= 0 && oldAt > moveAt && forceAt > oldAt, "the move, the old uploads, then the --force: %s", msg)
	floortest.AssertEachWayOnOnce(t, msg, ". Then run `", "that release's `cargoship delete`")

	// The way on without the uploads' step: the move and the --force. Round
	// 11: the --force is refused on the old upload too, as the next cycle
	// was once it had gone past it, and stores nothing.
	require.NoError(t, os.Rename(entry, filepath.Join(t.TempDir(), filepath.Base(entry))))
	force := func() (string, error) {
		forced := NewSyncCmd()
		var out bytes.Buffer
		forced.SetArgs([]string{src, "s3://" + e.bucket, "--writer-id", p.writerID, "--force", "--region", testRegion,
			"--quiet"})
		forced.SetOut(&out)
		forced.SetErr(&out)
		forced.SilenceUsage = true
		err := forced.Execute()
		return out.String(), err
	}
	before := e.keys(t, p.prefix)
	out, err := force()
	t.Log(out, err)
	require.Error(t, err, "the full version doesn't go past the old upload")
	require.ErrorIs(t, err, floor.ErrBelow)
	assert.Equal(t, ExitError, ExitCode(err))
	floortest.AssertEachWayOnOnce(t, err.Error(), floor.ManifestWayOn, "that release's `cargoship delete`")
	assert.Equal(t, before, e.keys(t, p.prefix), "nothing is stored")

	// Its step: the old upload removed, as its release's delete removes it;
	// then the --force, and the cycles after it, go on.
	e.deleteKeys(t, p.prefix+"/uploads/"+old+"/"+manifest.ManifestFileNameGZ)
	out, err = force()
	require.NoError(t, err, "with the old upload removed, the full version is stored: %s", out)
	touchFile(t, src, "f1.txt", "cargoship-test 3166 r10, changed again\n", time.Now().Add(-30*time.Minute))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err, "with each step taken, the cycles go on")
}
