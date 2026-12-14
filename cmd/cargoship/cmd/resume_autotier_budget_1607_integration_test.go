//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	// there are more to go.
	interrupted := func(t *testing.T, project, prefix string) string {
		t.Helper()
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, tieredSourceTree(t), prefix, id, func(cfg *pipeline.PipelineConfig) {
			cfg.ProjectID = project
			cfg.TierSelector = selector
			cfg.TierChunkingStrategy = "tier-aware"
		})
		return id
	}

	t.Run("the gate prices the dearest class", func(t *testing.T) {
		const project = "resume-autotier-1607-gate"
		id := interrupted(t, project, project)
		// What the gate prices: the rest of the upload, as STANDARD and at
		// the dearest class --auto-tier reaches.
		state, err := resume.LoadState(id)
		require.NoError(t, err)
		gb := float64(max(state.TotalBytes-state.CompletedBytes, 0)) / (1 << 30)
		mgr, err := loadCostManager(ctx)
		require.NoError(t, err)
		// A lifetime window (#1475): its projection a moment from now is the
		// gate's, within the small part a moment adds.
		now := cost.Projection{Window: cost.Window{Type: cost.WindowLifetime}, At: time.Now()}
		// #1970: with the archive's allowance for the files left.
		// #2199: and what the interrupted run stored, from its start.
		load := budgetLoad{sizeGB: gb, members: resumeGateMembers(t, state), stored: resumeGateStored(t, state)}
		standard := gatedCost(t, mgr, cargoconfig.StorageClassStandard, now, project, load)
		worst := dearestGated(t, mgr, autoTierClasses(selector), now, project, load)
		require.Less(t, standard, worst)

		runBudgetCmd(t, "set", project, "--period", "lifetime", "--cost", strconv.FormatFloat((standard+worst)/2, 'g', -1, 64))
		out, err := runResumeCmd(t, id)
		var over *cost.BudgetExceededError
		require.True(t, errors.As(err, &over), "the gate must price a resumed --auto-tier upload at its dearest class, got %v\n%s", err, out)
		assert.InDelta(t, dearestGated(t, mgr, autoTierClasses(selector), *over.Projection, project, load), over.AdditionalCost, 1e-12)
	})

	t.Run("the ledger records each class", func(t *testing.T) {
		const project = "resume-autotier-1607-ledger"
		id := interrupted(t, project, project)
		runBudgetCmd(t, "set", project, "--cost", "1000")
		out, err := runResumeCmd(t, id)
		require.NoError(t, err, out)

		// Against the classes S3 holds, not the files' ages: a read can
		// refresh a file's access time (see TestUpload_AutoTierRecordsEachClass).
		stored := e.storedByClass(t, project)
		require.Greater(t, len(stored), 1, "--auto-tier must have stored the files in several classes: %v", stored)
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
			// #1702: its storage priced on what S3 stores in it, the chunk the
			// interrupted run stored too.
			assert.Equal(t, stored[class].bytes, r.StoredBytes, "%s: what S3 stores in it", class)
			est, err := mgr.EstimateOperationCost(ctx, "upload", float64(stored[class].bytes)/(1<<30), stored[class].objects, class, testRegion)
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
