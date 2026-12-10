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
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// files2163 is the source the #2163 pins resume.
var files2163 = map[string]string{"a.txt": "cargoship-test 2163 a\n", "b.txt": "cargoship-test 2163 b\n"}

// nestedBody2163 is what the stopped run left at wp/uploads/2024/old.jpg in
// the upload's files/ root under the prefix cleaned.
const nestedBody2163 = "cargoship-test 2163 nested\n"

// resumedKeeping2163 resumes, in e, a direct upload of src under parent//j,
// of project p, that a run before #2052 stopped before its first
// partial-manifest save, leaving wp/uploads/2024/old.jpg in its files/ root
// under the prefix cleaned, parent/j/uploads/<id>/files/. Its key holds an
// upload root below the upload's own (#2125 review B1′), so the resume's
// sweep keeps it (keptNested), and books it, unless that root holds a
// manifest (held), which makes it that upload's. Every listing is dated
// before the resume, as the sweep takes what a stopped run left. It returns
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
		e.putObject(t, parent+"/j/uploads/"+id+"/files/wp/uploads/2024/"+manifest.ManifestFileNameGZ, "cargoship-test 2163")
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
		booked = files
	}
	open := openEntriesOf(t, id)
	require.Len(t, open, 1)
	e2 := open[cargoconfig.StorageClassStandard]
	require.Equal(t, []int64{booked}, []int64{e2.PricedBytes()}, "the resume booked the files, and old.jpg unless its root holds a manifest")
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
			switch {
			case tc.denied:
				assert.Empty(t, entries[0].Closes, "whether old.jpg is the upload's can't be told: the entry is left as it is")
				assert.Contains(t, out, fmt.Sprintf("The budget store doesn't record this deletion of upload %q: S3 denied a "+
					"listing it needs to tell whether %q, which the deletion left in its root under the prefix cleaned, is "+
					"another upload's (list s3://%s/%s: ", id, "s3://"+e.bucket+"/"+nested, e.bucket, check),
					"and the record says so, naming the root")
				assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
			case tc.held:
				assert.True(t, e.stored2126(t, parent+"/j/uploads/"+id+"/files/wp/uploads/2024/"+manifest.ManifestFileNameGZ),
					"the manifest in old.jpg's root is left as it is")
				require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
				assert.True(t, entries[0].Closes[0].Whole, "old.jpg is that upload's, which the resume didn't book")
				assert.NotContains(t, out, "entry stays open on", "and is named as nothing of this upload's")
			default:
				require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
				c := entries[0].Closes[0]
				assert.False(t, c.Whole, "old.jpg is still stored")
				assert.Equal(t, []int64{int64(len(nestedBody2163)), 1}, []int64{c.RemainingBytes, c.RemainingObjects},
					"what is left is old.jpg")
				assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
				assert.Contains(t, out, fmt.Sprintf("Budget store: upload %q's entry stays open on 1 object", id),
					"the record says what it keeps the entry open on")
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+nested+"\n", "and names it")
			}
		})
	}
}

// TestPrune_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned is the
// delete pin's for dataset prune. v1 is the resumed upload, and v2 stores
// both files again, so pruning v1 deletes all its files. Its record found
// nothing of v1 left, and closed its entry whole, while old.jpg, which the
// resume kept and booked, stays billed. It keeps the entry open on old.jpg.
func TestPrune_KeepsTheEntryOpenOnWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	ctx := context.Background()
	parent := fmt.Sprintf("prune-kept-2163-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2163)
	v1, nested := e.resumedKeeping2163(t, src, parent, false)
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
	entries := accrualEntryOf(t, v1)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
	c := entries[0].Closes[0]
	assert.False(t, c.Whole, "old.jpg is still stored")
	assert.Equal(t, []int64{int64(len(nestedBody2163)), 1}, []int64{c.RemainingBytes, c.RemainingObjects}, "what is left is old.jpg")
	assert.Len(t, openEntriesOf(t, v1), 1, "and accrues")
	assert.Contains(t, out, fmt.Sprintf("Budget store: upload %q's entry stays open on 1 object", v1))
	assert.Contains(t, out, "     - s3://"+e.bucket+"/"+nested+"\n", "and names it")
}
