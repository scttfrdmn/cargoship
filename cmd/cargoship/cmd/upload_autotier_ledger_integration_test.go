//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// tieredSourceTree writes one file for each class --auto-tier's default
// thresholds reach (30, 90 and 180 days since access, DEEP_ARCHIVE down to
// STANDARD), each a different size, with its access time set.
func tieredSourceTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	files := []struct {
		name string
		age  time.Duration
	}{
		{"archive.dat", 400 * 24 * time.Hour},
		{"cold.dat", 120 * 24 * time.Hour},
		{"warm.dat", 45 * 24 * time.Hour},
		{"hot.dat", time.Hour},
	}
	for i, f := range files {
		body := fmt.Sprintf("cargoship-test auto-tier ledger %s %0*d\n", f.name, 100*(i+1), 0)
		p := filepath.Join(src, f.name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		at := time.Now().Add(-f.age)
		require.NoError(t, os.Chtimes(p, at, at))
	}
	return src
}

// storedClass is what one class holds under a prefix: objects and their bytes.
type storedClass struct{ objects, bytes int64 }

// storedByClass reads the class of every data object under prefix.
func (e *uploadEmulator) storedByClass(t *testing.T, prefix string) map[cargoconfig.StorageClass]storedClass {
	t.Helper()
	_, data := splitKeys(e.keys(t, prefix))
	out := map[cargoconfig.StorageClass]storedClass{}
	for _, k := range data {
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		class := cargoconfig.StorageClass(h.StorageClass)
		if class == "" {
			class = cargoconfig.StorageClassStandard // S3 omits the header for STANDARD
		}
		s := out[class]
		s.objects++
		s.bytes += aws.ToInt64(h.ContentLength)
		out[class] = s
	}
	return out
}

// TestUpload_AutoTierRecordsEachClass pins #1497: an --auto-tier upload was
// recorded in the budget ledger as one record priced at STANDARD, the
// --storage-class default, although its objects were stored in four classes.
// The gate already priced the dearest reachable class (#1443); the record
// afterwards didn't match what S3 bills. Each class the upload stored in is now
// its own record, priced at that class's rate for the objects stored in it,
// on the bytes S3 stores of them (#1702).
//
// The ledger is checked against the classes S3 holds, not the files' ages: a
// read before the scan can refresh a file's access time (Linux relatime), and
// then --auto-tier stores it warmer than its age says.
func TestUpload_AutoTierRecordsEachClass(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices

	for _, tc := range []struct {
		name string
		args []string
	}{
		// One object per file, each in its own file's class (#1014).
		{"direct", []string{"--force-direct-upload"}},
		// tier-aware groups the files by tier before chunking: a chunk each.
		{"chunked", []string{"--direct-upload=false", "--tier-strategy", "tier-aware"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A tree of its own: reading a file to upload it can update its
			// access time, and so the class --auto-tier picks for it.
			src := tieredSourceTree(t)
			project := "autotier-ledger-" + tc.name
			prefix := "autotier-ledger-" + tc.name
			runBudgetCmd(t, "set", project, "--cost", "1000")
			_, err := e.upload(t, src, prefix, append([]string{"--auto-tier", "--yes", "--project", project}, tc.args...)...)
			require.NoError(t, err)

			stored := e.storedByClass(t, prefix)
			require.Greater(t, len(stored), 1, "--auto-tier must have stored the files in several classes: %v", stored)

			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			got := map[cargoconfig.StorageClass]cost.CostRecord{}
			for _, r := range mgr.GetReporter().SnapshotRecords() {
				if r.ProjectID != project {
					continue
				}
				class := cargoconfig.StorageClass(r.StorageClass)
				require.NotContains(t, got, class, "one record per class")
				got[class] = r
			}
			var want, recorded []cargoconfig.StorageClass
			for c := range stored {
				want = append(want, c)
			}
			for c := range got {
				recorded = append(recorded, c)
			}
			require.ElementsMatch(t, want, recorded,
				"the ledger must record each class the upload stored in, not the whole upload as STANDARD")

			for class, r := range got {
				if tc.name == "direct" { // a direct object is the file, uncompressed
					assert.Equal(t, stored[class].bytes, r.SizeBytes, "%s: the bytes stored in it", class)
				}
				// #1702: its storage priced on what S3 stores in it, a chunk's
				// compressed archive, not its files' bytes.
				assert.Equal(t, stored[class].bytes, r.StoredBytes, "%s: what S3 stores in it", class)
				est, err := mgr.EstimateOperationCost(context.Background(), "upload", float64(stored[class].bytes)/(1<<30),
					stored[class].objects, class, testRegion)
				require.NoError(t, err)
				assert.InDelta(t, est.TotalCost, r.Cost, 1e-12, "%s: its objects at %s's rate", class, class)
			}
		})
	}
}
