package cmd

import (
	"bytes"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBudgetReconcile_HoldsAnUploadWhoseCleanedRootHoldsAManifestNamedObject
// pins #2801. V's entry is recorded at s3://b/x//y, 30 B, and V's files are
// in its root under the prefix cleaned, x/y/uploads/V/files/, where a direct
// upload of a release from v0.31.0 to v0.51.1 stored them. Beside them is a
// "{}" named like a manifest of the upload stored at x/y, which anyone who
// may PutObject under the prefix can store. With a chunked manifest of V's
// at x//y, which records no file there (#2656), reconcile took the files
// for that other upload's, by the name alone, counted V without them, and
// --apply booked them deleted while they stay billed, which errs low. V is
// held now, unmeasured, whatever its manifest records: the entry stays as it
// is.
//
// With no manifest of V at x//y, as after a delete that kept the entry open
// on the files (#2782), it is held as before when the run doesn't list
// x/y. When it does, the listing there finds V by the same object and keeps
// V's entry open as a replica, at its recorded rate: that errs no lower,
// and holding V there too would book a genuine copy or move of V to x/y
// twice with --adopt (#2153 review, M1), so it is left so.
func TestBudgetReconcile_HoldsAnUploadWhoseCleanedRootHoldsAManifestNamedObject(t *testing.T) {
	const (
		planted = "x/y/uploads/V/manifest.json.gz"
		chunk   = "x//y/uploads/V/shard-0/chunk-0.tar.zst"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name    string
		chunked bool     // V's chunked manifest, and its 40 B chunk, are at x//y
		gone    bool     // but the chunk isn't stored
		listed  []string // the locations the run lists besides the entries' own
		// want is what reconcile does with V's entry: "held", unmeasured,
		// or "replica", found at x/y.
		want string
	}{
		{name: "a chunked manifest of V's at x//y", chunked: true, want: "held"},
		{name: "a chunked manifest of V's at x//y, and a run that lists x/y", chunked: true, listed: []string{"s3://b/x/y"},
			want: "held"},
		{name: "a chunked manifest at x//y whose chunk isn't stored", chunked: true, gone: true, want: "held"},
		{name: "no manifest of V at x//y", want: "held"},
		{name: "no manifest of V at x//y, and a run that lists x/y", listed: []string{"s3://b/x/y"}, want: "replica"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, at)
			storeBody2095(f, planted, []byte("{}"))
			if tc.chunked {
				storeManifest2095(t, f, ownV2136, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b",
					Prefix: "x//y", SourcePath: "/src",
					Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 40}}})
				if !tc.gone {
					f.put("b", chunk, 40, s3types.ObjectStorageClassStandard, at)
				}
			}
			recordV2136(t, "s3://b/x//y")
			before := entryV2136(t)

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: tc.listed, stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			e := entryV2136(t)
			assert.Empty(t, e.Closes, "none of V's entry is closed: its files are stored")
			assert.Equal(t, before.StoredBytes, e.StoredBytes, "nor resized")
			assert.NotRegexp(t, `gone\s+"V"`, out)
			if tc.want == "replica" {
				assert.Regexp(t, `replica\s+"V"`, out, "the listing of x/y finds V there")
				return
			}
			assert.Regexp(t, `manifest_only\s+"V"`, out, "V is held, unmeasured")
			if tc.chunked && !tc.gone {
				assert.Contains(t, stderr.String(), `warning: the root "s3://b/x/y/uploads/V/" holds an object named like a `+
					`manifest, which may be `+
					`another upload's, and no name tells whether the objects there are this upload's files or that upload's`)
			}
		})
	}
}
