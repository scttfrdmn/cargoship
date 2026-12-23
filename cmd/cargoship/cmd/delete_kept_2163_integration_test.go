//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDelete_ThenReconcileClosesTheEntryOnceTheRootIsEmpty pins the #2163
// review's probe end to end. A resume keeps and books old.jpg under the
// prefix cleaned, and a delete keeps it, so the record keeps the entry open
// on it, 27 B in 1 object. With no manifest left to name what is there,
// `budget reconcile --apply` holds the entry (manifest_only) while the
// upload's root there, x/j/uploads/<id>/, holds anything (holdCleanedRoots,
// #2136), and closes it as gone once nothing is left there, with no flapping
// between. N1: that root can hold what the record doesn't count, as an
// object beside files/, which keeps the entry held after old.jpg is removed.
// So the record says what a reconcile needs, an empty root, not that one
// closes the entry once old.jpg is gone, and names what else is there.
//
// #2782 review, round 3: the record counts that root whole, side.txt too,
// so the entry stays open on both, and delete names both as Not deleted,
// whose entry stays open until they are gone.
func TestDelete_ThenReconcileClosesTheEntryOnceTheRootIsEmpty(t *testing.T) {
	for i, tc := range []struct {
		name string
		side bool // the upload's root there holds side.txt, beside files/
	}{
		{name: "nothing else in the root"},
		{name: "an object beside files/", side: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			parent := fmt.Sprintf("delete-reconcile-2163-%d-%d", i, time.Now().UnixNano())
			src := writeSourceTree(t, files2163)
			id, nested := e.resumedKeeping2163(t, src, parent, false)
			root := parent + "/j/uploads/" + id + "/"
			side := root + "side.txt"
			if tc.side {
				e.putObject(t, side, "cargoship-test 2163 side\n")
			}

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+parent+"//j/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
			c := entries[0].Closes[0]
			require.False(t, c.Whole, "old.jpg is still stored")
			left := []string{nested}
			size := int64(len(nestedBody2163))
			if tc.side {
				left, size = append(left, side), size+int64(len("cargoship-test 2163 side\n"))
			}
			require.Equal(t, []int64{size, int64(len(left))}, []int64{c.RemainingBytes, c.RemainingObjects},
				"what is left is old.jpg, and side.txt")
			assert.Contains(t, out, fmt.Sprintf("   Not deleted:      %d object(s) under s3://%s/%s,", len(left), e.bucket, root),
				"delete says what holds the entry")
			assert.Contains(t, out, "this upload's budget entry stays open on them until they are gone")
			for _, k := range left {
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n", "naming it")
			}
			assert.NotContains(t, out, "That root also holds", "the record counts it")

			held := func(why string) {
				t.Helper()
				out, err := reconcileCLI(t, "p", "--apply")
				require.NoError(t, err, out)
				t.Log(out)
				assert.Contains(t, out, `manifest_only "`+id+`"`, why)
				assert.Len(t, openEntriesOf(t, id), 1, "the entry stays open: %s", why)
				assert.Len(t, accrualEntryOf(t, id)[0].Closes, 1, "as the delete left it: %s", why)
			}
			held("old.jpg is in the root")
			held("and a second run holds it the same")
			e.deleteKeys(t, nested)
			if tc.side {
				held("side.txt is in the root still (#2163 review, N1)")
				e.deleteKeys(t, side)
			}
			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, "gone", out)
			assert.Empty(t, openEntriesOf(t, id), "nothing is left in the root: the entry is closed")
			closes := accrualEntryOf(t, id)[0].Closes
			require.Len(t, closes, 2, "%+v", closes)
			assert.Equal(t, cost.CloseReconcile, closes[1].Reason, "by the reconcile")
			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			assert.Len(t, accrualEntryOf(t, id)[0].Closes, 2, "and a later run changes nothing")
		})
	}
}

// files2163 is the source the #2163 pins resume.
var files2163 = map[string]string{"a.txt": "cargoship-test 2163 a\n", "b.txt": "cargoship-test 2163 b\n"}

// nestedBody2163 is what the stopped run left at wp/uploads/2024/old.jpg in
// the upload's files/ root under the prefix cleaned.
const nestedBody2163 = "cargoship-test 2163 nested\n"

// heldBody2163 is the object named like a manifest that resumedKeeping2163
// stores in old.jpg's root when it is held.
const heldBody2163 = "cargoship-test 2163"

// resumedKeeping2163 resumes, in e, a direct upload of src under parent//j,
// of project p, that a run before #2052 stopped before its first
// partial-manifest save, leaving wp/uploads/2024/old.jpg in its files/ root
// under the prefix cleaned, parent/j/uploads/<id>/files/. Its key holds an
// upload root below the upload's own (#2125 review B1′), so the resume's
// sweep keeps it (keptNested), and books it. When that root holds a
// manifest (held), which may make it that upload's, the sweep keeps both and
// books both (keptHeld, #2821): no name tells whose they are. Every listing
// is dated before the resume, as the sweep takes what a stopped run left. It
// returns
// the upload's ID and old.jpg's key, with the commands pointed at the
// emulator again. The bucket is unversioned: no key is stored at two
// spellings (#2142).
func (e *uploadEmulator) resumedKeeping2163(t *testing.T, src, parent string, held bool) (id, nested string) {
	t.Helper()
	prefix := parent + "//j"
	id = fmt.Sprintf("20261210-%016x", time.Now().UnixNano())
	e.saveInterruptedState2160(t, src, prefix, id)
	nested = parent + "/j/uploads/" + id + "/files/wp/uploads/2024/old.jpg"
	e.putObject(t, nested, nestedBody2163)
	if held {
		e.putObject(t, parent+"/j/uploads/"+id+"/files/wp/uploads/2024/"+manifest.ManifestFileNameGZ, heldBody2163)
	}
	sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })
	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	t.Log(out)
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	require.True(t, e.stored2126(t, nested), "the resume keeps old.jpg")
	files := int64(len(files2163["a.txt"]) + len(files2163["b.txt"]))
	booked := files + int64(len(nestedBody2163))
	if held {
		booked += int64(len(heldBody2163)) // #2821
	}
	open := openEntriesOf(t, id)
	require.Len(t, open, 1)
	e2 := open[cargoconfig.StorageClassStandard]
	require.Equal(t, []int64{booked}, []int64{e2.PricedBytes()},
		"the resume booked the files, and old.jpg, and the manifest in its root if it holds one")
	return id, nested
}

// TestDelete_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned pins
// #2163 end to end for `cargoship delete`. A resume with #2052 of a direct
// upload before it under x//j keeps and books wp/uploads/2024/old.jpg, which
// a stopped run left in the upload's files/ root under the prefix cleaned, in
// an upload root below the upload's own that holds no manifest: it may be the
// file of an upload stored inside files/ whose manifest is under another
// spelling of its prefix. A delete keeps it, as it keeps a nested copy
// (#2125 review B1′). The budget store's record counted only the files the
// manifest records there and their copies, so it found nothing of the upload
// left, and closed its entry whole while old.jpg stays billed, which errs low.
// It counts old.jpg as left now, by the sweep's rule, keeps the entry open on
// it, and names it. When S3 denies the check of its root, the record leaves
// the upload out, naming the root, and the entry stays open as it is. A root
// that holds a manifest is another upload's: the delete leaves it as it is,
// and the record counts nothing of it.
//
// #2782 review, round 3: the record counts the upload's root there whole,
// whatever manifest it, or an upload root below it, holds. So a check S3
// denies leaves nothing out, and a root that holds a manifest counts on the
// entry too. delete names what it leaves there as Not deleted. #2821: the
// resume booked old.jpg and that manifest, so the entry measures them, and
// the close records the files' deletion, and the two left, not the entry
// closed whole while they stay billed.
func TestDelete_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	for i, tc := range []struct {
		name   string
		denied bool // S3 denies the delete the check of old.jpg's root
		held   bool // old.jpg's root holds a manifest
	}{
		{name: "an object in an upload root below the upload's own that holds no manifest"},
		{name: "a check of its root S3 denies", denied: true},
		{name: "a root that holds a manifest", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			parent := fmt.Sprintf("delete-kept-2163-%d-%d", i, time.Now().UnixNano())
			src := writeSourceTree(t, files2163)
			id, nested := e.resumedKeeping2163(t, src, parent, tc.held)
			check := parent + "/j/uploads/" + id + "/files/wp/uploads/2024/manifest."
			if tc.denied {
				listingProxy2126(t, check)
			}

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+parent+"//j/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			for rel := range files2163 {
				assert.False(t, e.stored2126(t, parent+"//j/uploads/"+id+"/files/"+rel), "%s is deleted", rel)
			}
			assert.True(t, e.stored2126(t, nested), "old.jpg is kept: it may be another upload's")
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			root := parent + "/j/uploads/" + id + "/"
			left := []string{nested}
			if tc.held {
				held := root + "files/wp/uploads/2024/" + manifest.ManifestFileNameGZ
				assert.True(t, e.stored2126(t, held), "the manifest in old.jpg's root is left as it is")
				left = append(left, held)
			}
			size := int64(len(nestedBody2163))
			if tc.held {
				size += int64(len(heldBody2163))
			}
			require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
			c := entries[0].Closes[0]
			assert.False(t, c.Whole, "old.jpg is still stored")
			assert.Equal(t, []int64{size, int64(len(left))}, []int64{c.RemainingBytes, c.RemainingObjects},
				"what is left is old.jpg, and the manifest in its root if it holds one")
			assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
			assert.NotContains(t, out, "The budget store doesn't record this deletion", "the record lists the root itself")
			assert.Contains(t, out, fmt.Sprintf("   Not deleted:      %d object(s) under s3://%s/%s,", len(left), e.bucket, root),
				"delete says what it keeps the entry open on")
			for _, k := range left {
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n", "and names it")
			}
		})
	}
}

// TestPrune_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned is the
// delete pin's for dataset prune. v1 is the resumed upload, and v2 stores
// both files again, so pruning v1 deletes all its files. Its record found
// nothing of v1 left, and closed its entry whole, while old.jpg, which the
// resume kept and booked, stays billed. It keeps the entry open on old.jpg.
// #2783: the record counts v1's root there whole, as delete's does (#2782),
// and prune names old.jpg as Not deleted, whose entry stays open until it is
// gone.
//
// #2821: where old.jpg's root holds an object named like a manifest, the
// resume books both, as no name tells whose they are. The record took both
// for that upload's, by the name, and closed the entry whole while they stay
// billed. It counts them as left now, by the sweep's rule, and keeps the
// entry open on them. #2783: by the whole binding, which counts both, and
// prune names both as Not deleted.
func TestPrune_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	for i, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "a root that holds no manifest", true: "a root that holds a manifest"}[held],
			func(t *testing.T) { prunedKeeping2163(t, i, held) })
	}
}

// prunedKeeping2163 is TestPrune_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned's
// case i, held whether old.jpg's root holds a manifest.
func prunedKeeping2163(t *testing.T, i int, held bool) {
	t.Helper()
	e := newUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	parent := fmt.Sprintf("prune-kept-2163-%d-%d", i, time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2163)
	v1, nested := e.resumedKeeping2163(t, src, parent, held)
	touchFile(t, src, "a.txt", "cargoship-test 2163 a, v2\n", time.Now().Add(time.Minute))
	touchFile(t, src, "b.txt", "cargoship-test 2163 b, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--project", "p", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
		"--region", testRegion, "--force")
	require.NoError(t, err, out)
	t.Log(out)
	for rel := range files2163 {
		assert.False(t, e.stored2126(t, prefix+"/uploads/"+v1+"/files/"+rel), "v1's %s is pruned", rel)
	}
	assert.True(t, e.stored2126(t, nested), "old.jpg is kept: it may be another upload's")
	left, size := []string{nested}, int64(len(nestedBody2163))
	if held {
		k := parent + "/j/uploads/" + v1 + "/files/wp/uploads/2024/" + manifest.ManifestFileNameGZ
		assert.True(t, e.stored2126(t, k), "the manifest in old.jpg's root is left as it is")
		left, size = append(left, k), size+int64(len(heldBody2163))
	}
	entries := accrualEntryOf(t, v1)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
	c := entries[0].Closes[0]
	assert.False(t, c.Whole, "old.jpg is still stored")
	assert.Equal(t, []int64{size, int64(len(left))}, []int64{c.RemainingBytes, c.RemainingObjects},
		"what is left is old.jpg, and the manifest in its root if it holds one")
	assert.Len(t, openEntriesOf(t, v1), 1, "and accrues")
	assert.Contains(t, out, fmt.Sprintf("   Not deleted:      %d object(s) under s3://%s/%s/j/uploads/%s/,", len(left), e.bucket,
		parent, v1), "prune says what holds the entry")
	assert.Contains(t, out, "this upload's budget entry stays open on them until they are gone")
	for _, k := range left {
		assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n", "and names it")
	}
}
