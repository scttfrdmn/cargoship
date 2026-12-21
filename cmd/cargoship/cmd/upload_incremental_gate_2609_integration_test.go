//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2609: `upload --incremental`'s budget gate sized the whole source
// (manifest.ScanLocalFiles), though the pipeline stores only the version's
// changed files (IncludeOnlyFiles), and the record books what it stored. So
// an incremental of a small change to a large source was refused by a cost
// budget, or a volume quota, that the change itself was well under. The gate
// now sizes what the pipeline stores (gateScan), as sync's gates its delta
// and a resume's its change set (#2097). So does `create upload --resume` of
// an interrupted incremental, which priced the whole tree the same way.

// bigSource2609 is a source of big.bin, 24 MiB, and small.txt: well over the
// caps below as a whole, and small.txt well under them.
func bigSource2609(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	big := bytes.Repeat([]byte("cargoship-test 2609 big "), (24<<20)/24)
	require.NoError(t, os.WriteFile(filepath.Join(src, "big.bin"), big, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "small.txt"), []byte("cargoship-test 2609 v1\n"), 0o600))
	return src
}

// TestUpload_IncrementalGatePricesTheChangedFiles is the issue's repro: v1
// of the source is stored in STANDARD_IA (in another project), small.txt is
// changed to 11 bytes, and the incremental of it is gated by a cost budget
// of $0.0001, or a volume quota of 0.01 GB, which the whole source breaks
// and the change doesn't. The budget's window is lifetime, which prices a
// month of the upload whatever the day of the month, so the whole source
// breaks it on any day. It was refused; it passes, and books the change.
// A budget the change itself breaks still refuses it. Chunked and direct,
// since the gate prices a direct upload's files one object each.
func TestUpload_IncrementalGatePricesTheChangedFiles(t *testing.T) {
	// The Pricing API endpoint refuses connections, so the gate and the
	// record price from the fallback table.
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	for _, mode := range []struct {
		name string
		args []string
	}{
		{"chunked", []string{"--direct-upload=false"}},
		{"direct", []string{"--force-direct-upload"}},
	} {
		for _, c := range []struct {
			name, project string
			cap           []string
		}{
			{"a cost budget", "inc-cost", []string{"--cost", "0.0001", "--period", "lifetime"}},
			{"a volume quota", "inc-volume", []string{"--volume", "0.01"}},
		} {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				useBudgetStore(t)
				src := bigSource2609(t)
				prefix := "incgate-2609-" + mode.name + "-" + c.project
				v1 := e.uploadedIDWith(t, src, prefix, append([]string{"--storage-class", "STANDARD_IA", "--project", "other"}, mode.args...)...)
				touchFile(t, src, "small.txt", "2609 v2 11\n", time.Now().Add(time.Minute))
				prev := e.prevManifestFile(t, prefix, v1)
				runBudgetCmd(t, append([]string{"set", c.project}, c.cap...)...)

				args := append([]string{"--project", c.project, "--incremental", "--prev-manifest", prev}, mode.args...)
				err := uploadWithBudget(t, e, src, prefix, args...)
				require.NoError(t, err, "the change is under the cap; only the whole source is over it")
				v2 := e.newUploadID(t, prefix, v1)
				m := e.manifestsUnder(t, prefix)
				require.Len(t, m, 2)
				for _, v := range m {
					if v.UploadID == v2 {
						assert.Len(t, v.Files, 1, "the version stores the changed file")
					}
				}
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				st, err := mgr.GetProjectBudgetStatus(c.project)
				require.NoError(t, err)
				assert.Less(t, st.CurrentVolumeGB, 1e-6, "the record books the change, 11 bytes")
				assert.Less(t, mgr.GetReporter().GetProjectCosts(c.project), 0.0001, "and its cost")
			})
		}
		t.Run(mode.name+"/a cost budget the change breaks", func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := bigSource2609(t)
			prefix := "incgate-2609-" + mode.name + "-over"
			v1 := e.uploadedIDWith(t, src, prefix, append([]string{"--storage-class", "STANDARD_IA", "--project", "other"}, mode.args...)...)
			touchFile(t, src, "small.txt", "2609 v2 11\n", time.Now().Add(time.Minute))
			runBudgetCmd(t, "set", "inc-over", "--cost", "0.0000001", "--period", "lifetime")
			args := append([]string{"--project", "inc-over", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1)}, mode.args...)
			err := uploadWithBudget(t, e, src, prefix, args...)
			var over *cost.BudgetExceededError
			require.True(t, errors.As(err, &over), "the gate still refuses a change over the budget, got %v", err)
			assert.Less(t, over.AdditionalCost, 0.0001, "priced as the change, not the whole source")
			assert.Len(t, e.manifestsUnder(t, prefix), 1, "nothing is recorded over the budget")
		})
	}
}

// TestCreateUploadResume_GatePricesTheChangeSet: `create upload --resume` of
// an interrupted `upload --incremental` stores its change set, 2,000 of the
// source's 3,000 files of 4 KiB, and its gate priced all 3,000: a volume
// quota of 0.01 GB, which the change set (7.8 MiB) is under and the source
// (11.7 MiB) over, refused it.
func TestCreateUploadResume_GatePricesTheChangeSet(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	u := newInterruptedIncremental(t, e, "create-resume-gate-2609")
	runBudgetCmd(t, "set", "inc-resume", "--volume", "0.01")
	out, err := e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id, "--project", "inc-resume")
	require.NoError(t, err, "the change set is under the quota: %s", out)
	assert.InDelta(t, float64(2*interruptedFiles/3*(4<<10))/(1<<30), recordedVolumeGB(t, "inc-resume"), 1e-4,
		"the change set is recorded")
}
