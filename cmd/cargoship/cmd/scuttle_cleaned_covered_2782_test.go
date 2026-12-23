package cmd

import (
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttleRecord_ASweepOverTheCleanedRootClosesAsBefore pins the #2782
// review, round 5, 3. A delete's record counts what its listing before the
// deletion finds in the upload's root under the prefix cleaned as the
// upload's, with what its listing after finds there (wholeCleanedFiles). A
// scuttle's record counts what its listing after finds there alone, as
// before #2782: the listing before is the sweep's, and a root the sweep
// covers is swept with the rest, not bound. V, a direct upload to x//y
// before #2052, stored its manifest at x//y/uploads/V/ and its files at
// x/y/uploads/V/files/. A scuttle of x/, which covers both, closes V's
// entry whole, and one of x//y/, which leaves the files, keeps it open,
// as on main.
func TestScuttleRecord_ASweepOverTheCleanedRootClosesAsBefore(t *testing.T) {
	const (
		own = "x//y/uploads/V/manifest.json.gz"
		a   = "x/y/uploads/V/files/a.txt"
		b   = "x/y/uploads/V/files/b.txt"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		sweep string
		whole bool // V's entry is closed whole; otherwise it stays open, with no close
	}{
		{sweep: "x/", whole: true},
		{sweep: "x//y/"},
	} {
		t.Run(tc.sweep, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for k, n := range map[string]int64{a: 10, b: 20} {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + k[len(k)-5:], S3Key: k, Size: n})
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			storeManifest2095(t, f, own, m)
			record2135(t, "V", 30, 2)

			out, errOut := scuttle2135(t, f, tc.sweep)
			t.Log(out, errOut)
			assert.NotContains(t, errOut, "doesn't record")
			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			if !tc.whole {
				assert.Empty(t, vs[0].Closes, "V's files are stored still")
				return
			}
			require.Len(t, vs[0].Closes, 1)
			c := vs[0].Closes[0]
			assert.True(t, c.Whole, "%+v", c)
			assert.Equal(t, [4]int64{}, [4]int64{c.StoredBytes, c.Objects, c.RemainingBytes, c.RemainingObjects}, "%+v", c)
		})
	}
}
