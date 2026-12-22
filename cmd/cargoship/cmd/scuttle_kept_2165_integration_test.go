//go:build integration

package cmd

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// resumedKeepingCopy2165 is resumedKeeping2163 with a copy: the stopped run
// left a.txt too in the upload's files/ root under the prefix cleaned,
// parent/j/uploads/<id>/files/, which the resume stores again under
// parent//j, so it keeps that copy, and books it (#2125, #2126), with
// wp/uploads/2024/old.jpg (keptNested). The bucket is versioned: the copy
// and the file are two spellings of one path, which the emulator before
// v0.136.0 kept apart only in a versioned bucket (#2142). It returns the
// upload's ID and the keys of the copy and of old.jpg.
func (e *uploadEmulator) resumedKeepingCopy2165(t *testing.T, src, parent string) (id, copied, nested string) {
	t.Helper()
	prefix := parent + "//j"
	id = fmt.Sprintf("20261211-%016x", time.Now().UnixNano())
	e.saveInterruptedState2160(t, src, prefix, id)
	root := parent + "/j/uploads/" + id + "/files/"
	copied, nested = root+"a.txt", root+"wp/uploads/2024/old.jpg"
	e.putObject(t, copied, files2163["a.txt"])
	e.putObject(t, nested, nestedBody2163)
	sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })
	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	t.Log(out)
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	require.True(t, e.stored2126(t, prefix+"/uploads/"+id+"/files/a.txt"), "the resume stores a.txt again, as typed")
	require.True(t, e.stored2126(t, copied), "and keeps the copy of it")
	require.True(t, e.stored2126(t, nested), "and old.jpg")
	open := openEntriesOf(t, id)
	require.Len(t, open, 1)
	files := len(files2163["a.txt"]) + len(files2163["b.txt"])
	booked := open[cargoconfig.StorageClassStandard]
	require.Equal(t, []int64{int64(files + len(files2163["a.txt"]) + len(nestedBody2163)), 4},
		[]int64{booked.PricedBytes(), booked.Objects}, "the resume booked the files, the copy and old.jpg")
	return id, copied, nested
}

// TestScuttle_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned pins
// #2165 end to end. A resume with #2052 of a direct upload before it under
// parent//j stores the files again there, and keeps and books the stopped
// run's copy of a.txt and wp/uploads/2024/old.jpg under the prefix cleaned,
// parent/j/uploads/<id>/files/. A scuttle of parent//j deletes everything
// under it, and nothing there. It named that root and what it holds, but its
// record bound none of the upload there: the manifest records no file
// there. So it closed the entry whole while the copy and old.jpg stay
// billed, which errs low. The entry stays open on both now, and the record
// names old.jpg, with what a reconcile needs to close the entry. A scuttle
// of that root, as scuttle advises, then a reconcile, closes it.
//
// When S3 denies the check of old.jpg's root for a manifest, whether it is
// the upload's can't be told: the record leaves the upload out, naming the
// root, and the entry stays open as it is.
func TestScuttle_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	for i, tc := range []struct {
		name   string
		denied bool // S3 denies the record the check of old.jpg's root
	}{
		{name: "a copy, and an object in an upload root below the upload's own that holds no manifest"},
		{name: "a check of its root S3 denies", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			e.versioned2126(t)
			deletionStore(t)
			parent := fmt.Sprintf("scuttle-kept-2165-%d-%d", i, time.Now().UnixNano())
			src := writeSourceTree(t, files2163)
			id, copied, nested := e.resumedKeepingCopy2165(t, src, parent)
			root := parent + "/j/uploads/" + id + "/"
			check := root + "files/wp/uploads/2024/manifest."
			if tc.denied {
				listingProxy2126(t, check)
			}

			out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", parent+"//j", "--force", "--region", testRegion)
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, "✅ Scuttle complete!")
			for rel := range files2163 {
				assert.False(t, e.stored2126(t, parent+"//j/uploads/"+id+"/files/"+rel), "%s is deleted", rel)
			}
			assert.True(t, e.stored2126(t, copied), "the copy is kept: it is outside the prefix")
			assert.True(t, e.stored2126(t, nested), "and old.jpg")
			left := int64(len(files2163["a.txt"]) + len(nestedBody2163))
			assert.Contains(t, out, fmt.Sprintf("2 objects (%d B) under s3://%s/%s", left, e.bucket, root), "scuttle names the root")
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			if tc.denied {
				assert.Empty(t, entries[0].Closes, "whether old.jpg is the upload's can't be told: the entry is left as it is")
				assert.Contains(t, out, fmt.Sprintf("The budget store doesn't record this deletion of upload %q: S3 denied a "+
					"listing it needs to tell whether %q, which the deletion left in its root under the prefix cleaned, is "+
					"another upload's (list s3://%s/%s: ", id, "s3://"+e.bucket+"/"+nested, e.bucket, check),
					"and the record says so, naming the root")
				assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
				return
			}
			require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
			c := entries[0].Closes[0]
			assert.False(t, c.Whole, "the copy and old.jpg are still stored")
			assert.Equal(t, []int64{left, 2}, []int64{c.RemainingBytes, c.RemainingObjects}, "what is left is the copy and old.jpg")
			assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
			assert.Contains(t, out, fmt.Sprintf("Budget store: upload %q's entry stays open on 1 object", id),
				"the record says what it keeps the entry open on, but the copy")
			assert.Contains(t, out, "     - s3://"+e.bucket+"/"+nested+"\n", "and names old.jpg")
			assert.Contains(t, out, "   `cargoship budget reconcile --apply` keeps the entry open while s3://"+e.bucket+"/"+root+
				" holds any object, and closes it once nothing is left there.\n", "and what a reconcile needs")

			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, `manifest_only "`+id+`"`, "a reconcile holds the entry while the root holds them")
			assert.Len(t, openEntriesOf(t, id), 1)

			out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", root, "--force", "--region", testRegion)
			require.NoError(t, err, out)
			t.Log(out)
			assert.False(t, e.stored2126(t, copied), "the scuttle of the root deletes the copy")
			assert.False(t, e.stored2126(t, nested), "and old.jpg")
			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, "gone", out)
			assert.Empty(t, openEntriesOf(t, id), "nothing is left in the root: the entry is closed")
			closes := accrualEntryOf(t, id)[0].Closes
			require.Len(t, closes, 2, "%+v", closes)
			assert.Equal(t, cost.CloseReconcile, closes[1].Reason, "by the reconcile")
		})
	}
}
