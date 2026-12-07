//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// autoTierDiagnosis says, for a failed check of an --auto-tier upload id of
// src under prefix (#1771): each data object's storage class, the files each
// of the manifest's chunks holds, and each source file's access and
// modification times with the class sel picks for them now.
func (e *uploadEmulator) autoTierDiagnosis(t *testing.T, prefix, id, src string, sel *pipeline.StorageTierSelector) string {
	t.Helper()
	ctx := context.Background()
	var b strings.Builder
	_, data := splitKeys(e.keys(t, prefix))
	sort.Strings(data)
	for _, k := range data {
		h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		if err != nil {
			_, _ = fmt.Fprintf(&b, "object %s: %v\n", k, err)
			continue
		}
		_, _ = fmt.Fprintf(&b, "object %s: class %q, %d bytes\n", k, h.StorageClass, aws.ToInt64(h.ContentLength))
	}
	if m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id); err != nil {
		_, _ = fmt.Fprintf(&b, "manifest: %v\n", err)
	} else {
		for _, c := range m.Chunks {
			_, _ = fmt.Fprintf(&b, "chunk %s: %d files\n", c.S3Key, c.FileCount)
		}
		for _, f := range m.Files {
			_, _ = fmt.Fprintf(&b, "file %s: in %s\n", filepath.Base(f.Path), f.S3Key)
		}
	}
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, de := range entries {
		info, err := os.Stat(filepath.Join(src, de.Name()))
		require.NoError(t, err)
		atime, mtime, _, err := pipeline.GetFileTimes(info)
		require.NoError(t, err)
		_, _ = fmt.Fprintf(&b, "source %s: atime %s ago, mtime %s ago, tiers now as %s\n", de.Name(),
			time.Since(atime).Round(time.Second), time.Since(mtime).Round(time.Second), sel.SelectTier(atime, mtime))
	}
	return b.String()
}

// TestResume_AutoTierGatesAndRecordsEachClass pins #1607, #1443 and #1497
// for `cargoship resume`: the saved state restores --auto-tier, so the
// resumed run tiers its chunks, but the budget gate priced what was left at
// the state's one class (STANDARD) and the ledger recorded the whole upload
// there. The gate now prices the dearest class the tier selector reaches,
// and the ledger records each class the upload stored in.
func TestResume_AutoTierGatesAndRecordsEachClass(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	ctx := context.Background()
	selector := &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
		HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
	// interrupted is an --auto-tier upload of project under prefix, stopped
	// after its first chunk: tier-aware chunking makes a chunk per tier, so
	// there are more to go. It returns the upload's ID and source.
	interrupted := func(t *testing.T, project, prefix string) (string, string) {
		t.Helper()
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		src := tieredSourceTree(t)
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
			cfg.ProjectID = project
			cfg.TierSelector = selector
			cfg.TierChunkingStrategy = "tier-aware"
		})
		return id, src
	}

	t.Run("the gate prices the dearest class", func(t *testing.T) {
		const project = "resume-autotier-1607-gate"
		id, _ := interrupted(t, project, project)
		// What the gate prices: the rest of the upload, as STANDARD and at
		// the dearest class --auto-tier reaches.
		state, err := resume.LoadState(id)
		require.NoError(t, err)
		gb := float64(max(state.TotalBytes-state.CompletedBytes, 0)) / (1 << 30)
		mgr, err := loadCostManager(ctx)
		require.NoError(t, err)
		standard, err := mgr.EstimateOperationCost(ctx, "upload", gb, 0, cargoconfig.StorageClassStandard, testRegion)
		require.NoError(t, err)
		var worst float64
		for _, class := range autoTierClasses(selector) {
			est, err := mgr.EstimateOperationCost(ctx, "upload", gb, 0, class, testRegion)
			require.NoError(t, err)
			worst = max(worst, est.TotalCost)
		}
		require.Less(t, standard.TotalCost, worst)

		runBudgetCmd(t, "set", project, "--cost", strconv.FormatFloat((standard.TotalCost+worst)/2, 'g', -1, 64))
		out, err := runResumeCmd(t, id)
		var over *cost.BudgetExceededError
		require.True(t, errors.As(err, &over), "the gate must price a resumed --auto-tier upload at its dearest class, got %v\n%s", err, out)
		assert.InDelta(t, worst, over.AdditionalCost, 1e-12)
	})

	t.Run("the ledger records each class", func(t *testing.T) {
		const project = "resume-autotier-1607-ledger"
		id, src := interrupted(t, project, project)
		runBudgetCmd(t, "set", project, "--cost", "1000")
		out, err := runResumeCmd(t, id)
		require.NoError(t, err, out)

		// Against the classes S3 holds, not the files' ages: a read can
		// refresh a file's access time (see TestUpload_AutoTierRecordsEachClass).
		stored := e.storedByClass(t, project)
		if len(stored) <= 1 {
			// #1771: this failed once and the output wasn't kept. Say what
			// was stored where, and how the files would tier now.
			require.Greater(t, len(stored), 1, "--auto-tier must have stored the files in several classes: %v\n%s\n%s",
				stored, e.autoTierDiagnosis(t, project, id, src, selector), out)
		}
		mgr, err := loadCostManager(ctx)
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
		assert.ElementsMatch(t, want, recorded, "the ledger must record each class the upload stored in, not the whole upload as STANDARD")
		for class, r := range got {
			est, err := mgr.EstimateOperationCost(ctx, "upload", r.SizeGB, stored[class].objects, class, testRegion)
			require.NoError(t, err)
			assert.InDelta(t, est.TotalCost, r.Cost, 1e-12, "%s: its objects at %s's rate", class, class)
		}

		// #1607 review: each class at the size of the files its chunks hold,
		// the chunk the interrupted run stored too, as the ledger records an
		// upload in one class (the manifest's TotalBytes), so the records add
		// up to the size the manifest gives.
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, project, id)
		require.NoError(t, err)
		files := map[cargoconfig.StorageClass]int64{}
		for _, c := range m.Chunks {
			h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(project + "/" + c.S3Key)})
			require.NoError(t, err, c.S3Key)
			class := cargoconfig.StorageClass(h.StorageClass)
			if class == "" {
				class = cargoconfig.StorageClassStandard
			}
			files[class] += c.UncompressedSize
		}
		var recordedGB float64
		for class, r := range got {
			recordedGB += r.SizeGB
			assert.InEpsilon(t, float64(files[class])/(1<<30), r.SizeGB, 1e-9, "%s: the size of the files its chunks hold", class)
		}
		assert.InEpsilon(t, float64(m.TotalBytes)/(1<<30), recordedGB, 1e-9, "the records must add up to the size the manifest gives")
	})
}
