package cmd

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// namedHeld2806 is why reconcile holds an upload whose root under the
// prefix cleaned holds key, which its manifest doesn't record, in root, an
// upload root other than the upload's own that holds an object named like a
// manifest, with more such objects (#2806).
func namedHeld2806(key, root string, more int) string {
	s := `the upload's root under the prefix cleaned holds "s3://b/` + key + `", which the manifest doesn't record, in the ` +
		`upload root "s3://b/` + root + `", which holds an object named like a manifest, which may be another upload's, and no ` +
		`name tells whether the objects there are this upload's files or that upload's`
	if more > 0 {
		s += fmt.Sprintf(", and %d more %s in such roots", more, plural(more, "object", "objects"))
	}
	return s
}

// namedV is how reconcile warns of upload V, under x//y, held as
// namedHeld2806 says, and the remedy it gives.
func namedV(key, root string, more int) string {
	return "warning: " + namedHeld2806(key, root, more) + refusedV + `  Find out whose the objects in that root are before you ` +
		`remove anything there: while a genuine upload's are stored there, the entry stays as booked. If the object named ` +
		`like a manifest is no upload's, removing it lets the next run measure the upload.` + "\n"
}

// TestBudgetReconcile_HoldsAnUploadWhoseNestedCleanedRootHoldsAManifestNamedObject
// pins #2806. V's entry is recorded at s3://b/x//y, and its chunked
// manifest there records no file in its root under the prefix cleaned,
// x/y/uploads/V/. That root holds a file a direct upload of a release from
// v0.31.0 to v0.51.1 stored from a source directory named uploads/, B's,
// and beside it a planted "{}" named like a manifest, which makes B's root
// there another upload's by its name. Reconcile passed over each object in
// that nested root, by the name alone, in files/ (manifest.CleanedLeftoverOf
// finds it LeftoverHeld), at a key with an empty segment (the odd-key path),
// and beside files/ (besideFiles), counted V on its chunk alone, and --apply
// booked the file deleted while it stays billed, which errs low. As #2801
// holds V for such an object in its own root, it holds V for one in a nested
// root now, unmeasured: the entry stays as it is.
func TestBudgetReconcile_HoldsAnUploadWhoseNestedCleanedRootHoldsAManifestNamedObject(t *testing.T) {
	const chunk = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		root string // the nested root, under x/y/uploads/V/
	}{
		{name: "in files/", root: "x/y/uploads/V/files/d/uploads/B/"},
		{name: "at a key with an empty segment", root: "x/y/uploads/V/files/d//uploads/B/"},
		{name: "beside files/", root: "x/y/uploads/V/d/uploads/B/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", tc.root+"x.txt", 10, s3types.ObjectStorageClassStandard, at)
			storeBody2095(f, tc.root+manifest.ManifestFileNameGZ, []byte("{}"))
			storeManifest2095(t, f, ownV2136, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b",
				Prefix: "x//y", SourcePath: "/src",
				Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 40}}})
			f.put("b", chunk, 40, s3types.ObjectStorageClassStandard, at)
			recordV2136(t, "s3://b/x//y")
			before := entryV2136(t)

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			e := entryV2136(t)
			assert.Empty(t, e.Closes, "none of V's entry is closed: x.txt is stored")
			assert.Equal(t, before.StoredBytes, e.StoredBytes, "nor resized to the chunk alone")
			assert.Regexp(t, `manifest_only\s+"V"`, out, "V is held, unmeasured")
			assert.Contains(t, stderr.String(), "warning: "+namedHeld2806(tc.root+manifest.ManifestFileNameGZ, tc.root, 1),
				"the warning names the object and the root that hold V")
		})
	}
}

// TestSweptKept_WhyAndRemedyAgreeOnANamedObjectBesideFiles pins that the
// remedy reconcile gives follows the reason it gives (#2806). An object
// beside files/ in a root that holds an object named like a manifest is left
// to owed when the run lists the prefix cleaned too, so the reason it gives
// meanwhile is another's, a stray under files/ here, and so must the remedy
// be; owed's, with besideCounted unset, names the root.
func TestSweptKept_WhyAndRemedyAgreeOnANamedObjectBesideFiles(t *testing.T) {
	k := sweptKept{besideCounted: true, stray: "x/y/uploads/V/files/s.txt", strays: 1}
	k.addNamed("x/y/uploads/V/d/uploads/B/x.txt", "x/y/uploads/V/d/uploads/B/")
	why, err := k.why("b")
	require.NoError(t, err)
	assert.Contains(t, why, `holds "s3://b/x/y/uploads/V/files/s.txt", which is neither a file`, "the stray holds V")
	assert.NotContains(t, k.remedy(), "named like a manifest", "and the remedy is the stray's")

	k.besideCounted = false // as owed has it
	why, err = k.why("b")
	require.NoError(t, err)
	assert.Equal(t, namedHeld2806("x/y/uploads/V/d/uploads/B/x.txt", "x/y/uploads/V/d/uploads/B/", 0), why)
	assert.Contains(t, k.remedy(), "named like a manifest")
}
