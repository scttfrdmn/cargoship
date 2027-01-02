//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// recordedByClass returns project's budget ledger records by storage class,
// one record per class.
func recordedByClass(t *testing.T, project string) map[cargoconfig.StorageClass]cost.CostRecord {
	t.Helper()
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
	return got
}

// treeGB is the size the pre-write gate prices an upload of src at: its
// files' bytes, as `create upload` adds them up.
func treeGB(t *testing.T, src string) float64 {
	t.Helper()
	files, err := manifest.ScanLocalFiles(src)
	require.NoError(t, err)
	var n int64
	for _, f := range files {
		n += f.Size
	}
	return float64(n) / (1 << 30)
}

// treeMembers is the pipeline.ArchiveMembers the budget gate prices an
// upload of all of src with (#1970).
func treeMembers(t *testing.T, src string) pipeline.ArchiveMembers {
	t.Helper()
	files, err := manifest.ScanLocalFiles(src)
	require.NoError(t, err)
	m := pipeline.ArchiveMembersOf(src, files)
	m.FrameSize = pipeline.DefaultFrameSize // every command's frames but upload --frame-size's (#2097 review, L2)
	return m
}

// gateRefusal runs a `create upload --resume` of src under prefix in project,
// whose cost budget nothing fits, and returns the refusal.
func (e *uploadEmulator) gateRefusal(t *testing.T, src, prefix, project string) *cost.BudgetExceededError {
	t.Helper()
	runBudgetCmd(t, "set", project, "--cost", "0.000000001")
	before := e.keys(t, prefix)
	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--project", project)
	var over *cost.BudgetExceededError
	require.True(t, errors.As(err, &over), "the budget gate must refuse the resume, got %v\n%s", err, out)
	assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused resume stores nothing")
	return over
}

// TestCreateUploadResume_KeepsTheStorageClass pins #1887: `create upload
// --resume` took the storage class from --storage-class, or the config file,
// STANDARD by default, never from the upload's resume state. So the rest of an
// upload started in GLACIER was stored in STANDARD beside the chunks already
// stored, and the budget gate and the ledger priced it at STANDARD. It now
// keeps what `upload --resume` keeps (keptOnResume), and a --storage-class
// that names another class exits 2.
func TestCreateUploadResume_KeepsTheStorageClass(t *testing.T) {
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	glacier := func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER" }
	interrupted := func(t *testing.T, e *uploadEmulator, prefix string) (src, id string) {
		t.Helper()
		src = interruptedSource(t)
		id = fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, glacier)
		return src, id
	}

	t.Run("stored and recorded in the class it started with", func(t *testing.T) {
		e := newUploadEmulator(t)
		useBudgetStore(t)
		const prefix, project = "create-resume-class-1887", "create-resume-class-1887"
		src, id := interrupted(t, e, prefix)
		runBudgetCmd(t, "set", project, "--cost", "1000")

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--project", project)
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
		stored := e.storedByClass(t, prefix)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier}, keysOf(stored),
			"every object in the class the upload started with: %v", stored)
		recorded := recordedByClass(t, project)
		require.Len(t, recorded, 1, "%v", recorded)
		assert.Contains(t, recorded, cargoconfig.StorageClassGlacier, "the ledger records the upload in the class it is stored in")
	})

	// The partial manifest of an upload with a KMS key records the key, and
	// the resume checks the key against that record (#1624); the class is
	// still the local state's.
	t.Run("with a KMS key, stored in the class it started with", func(t *testing.T) {
		e := newUploadEmulator(t) // KMS: skips without the emulator
		key := e.newKey(t)
		const prefix = "create-resume-class-1887-kms"
		src := interruptedSource(t)
		id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
			cfg.S3StorageClass, cfg.KMSKeyID = "GLACIER", key
		})

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume")
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, interruptedFiles)
		require.NotNil(t, m.Encryption)
		assert.Equal(t, key, m.Encryption.DataKMSKeyID)
		stored := e.storedByClass(t, prefix)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier}, keysOf(stored),
			"every object in the class the upload started with: %v", stored)
	})

	t.Run("the gate prices the class it started with", func(t *testing.T) {
		e := newUploadEmulator(t)
		useBudgetStore(t)
		const prefix, project = "create-resume-class-1887-gate", "create-resume-class-1887-gate"
		src, id := interrupted(t, e, prefix)
		over := e.gateRefusal(t, src, prefix, project)
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		state, err := resume.LoadState(id)
		require.NoError(t, err)
		// #1970, and #2199: what the interrupted run stored from its start.
		load := resumedLoad(budgetLoad{sizeGB: treeGB(t, src), members: treeMembers(t, src)}, state)
		require.NotNil(t, load.stored)
		want := gatedCost(t, mgr, cargoconfig.StorageClassGlacier, *over.Projection, project, load)
		require.NotEqual(t, gatedCost(t, mgr, cargoconfig.StorageClassStandard, *over.Projection, project, load), want)
		assert.InDelta(t, want, over.AdditionalCost, 1e-12, "priced at GLACIER, not at --storage-class's STANDARD")
	})

	t.Run("another --storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-resume-class-1887-another"
		src, id := interrupted(t, e, prefix)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--storage-class", "STANDARD")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "was started with --storage-class GLACIER, and --storage-class is STANDARD")
		assert.ErrorContains(t, err, "or run it without --resume to start a new upload")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})
}

// TestCreateUploadResume_KeepsTheShardCount pins #1887's parity with `upload
// --resume` for the shard count (#1439): a --shards other than the one the
// upload started with exits 2, as --shard-count does there. The pipeline kept
// the partial manifest's count and said so, so the flag was taken and ignored.
// The upload's own --shards, or none, resumes it over its own count.
func TestCreateUploadResume_KeepsTheShardCount(t *testing.T) {
	// interruptedUploadWith starts it over 2 shards; --shards defaults to 8.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no --shards", nil},
		{"its own --shards", []string{"--shards", "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("create-resume-shards-1887-%d", len(tc.args))
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume"}, tc.args...)...)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			require.Len(t, m.Files, interruptedFiles)
			assert.Equal(t, 2, m.ShardCount)
		})
	}

	// #1895 review round 2, I-B: without the local state too. The partial
	// manifest records the count, which the pipeline keeps, so another
	// --shards was accepted, and ignored.
	for _, withState := range []bool{true, false} {
		name := "another --shards"
		if !withState {
			name += ", no local state"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("create-resume-shards-1887-another-%t", withState)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
			args := []string{src, "--prefix", prefix, "--resume", "--shards", "4"}
			if !withState {
				require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
				args = append(args, "--upload-id", id)
			}
			before := e.keys(t, prefix)
			out, err := e.createUpload(t, args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, id)
			assert.ErrorContains(t, err, "stores its chunks over 2 shards, and --shards 4 would resume it over 4")
			assert.ErrorContains(t, err, "resume it without --shards, or run it without --resume to start a new upload")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
		})
	}
}

// TestCreateUploadResume_AutoTierGatesAndRecordsEachClass pins #1887 for an
// interrupted `upload --auto-tier` that `create upload --resume` finishes.
// It resumed tiered, with the state's tier selector (#1740), but the gate
// priced it at --storage-class's one class and the ledger recorded the whole
// upload there, as `cargoship resume` did before #1607. The gate now prices
// the dearest class the selector reaches, and the ledger records each class
// the upload stored in. A --storage-class, which a tiered upload doesn't use,
// exits 2, as `upload --auto-tier --storage-class` does.
func TestCreateUploadResume_AutoTierGatesAndRecordsEachClass(t *testing.T) {
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	ctx := context.Background()
	selector := &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
		HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
	// interrupted is an --auto-tier upload under prefix, stopped after its
	// first chunk: tier-aware chunking makes a chunk per tier, so there are
	// more to go.
	interrupted := func(t *testing.T, e *uploadEmulator, prefix string) (src, id string) {
		t.Helper()
		src = tieredSourceTree(t)
		id = fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
			cfg.TierSelector = selector
			cfg.TierChunkingStrategy = "tier-aware"
		})
		return src, id
	}

	t.Run("the gate prices the dearest class", func(t *testing.T) {
		e := newUploadEmulator(t)
		useBudgetStore(t)
		const prefix, project = "create-resume-tiers-1887-gate", "create-resume-tiers-1887-gate"
		src, id := interrupted(t, e, prefix)
		over := e.gateRefusal(t, src, prefix, project)
		mgr, err := loadCostManager(ctx)
		require.NoError(t, err)
		state, err := resume.LoadState(id)
		require.NoError(t, err)
		// #1970, and #2199: what the interrupted run stored from its start.
		load := resumedLoad(budgetLoad{sizeGB: treeGB(t, src), members: treeMembers(t, src)}, state)
		require.NotNil(t, load.stored)
		worst := dearestGated(t, mgr, autoTierClasses(selector), *over.Projection, project, load)
		require.Less(t, gatedCost(t, mgr, cargoconfig.StorageClassStandard, *over.Projection, project, load), worst)
		assert.InDelta(t, worst, over.AdditionalCost, 1e-12, "priced at the dearest class --auto-tier reaches, in the window")
	})

	t.Run("the ledger records each class", func(t *testing.T) {
		e := newUploadEmulator(t)
		useBudgetStore(t)
		const prefix, project = "create-resume-tiers-1887-ledger", "create-resume-tiers-1887-ledger"
		src, _ := interrupted(t, e, prefix)
		runBudgetCmd(t, "set", project, "--cost", "1000")
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--project", project)
		require.NoError(t, err, out)

		// Against the classes S3 holds, not the files' ages: a read can
		// refresh a file's access time (see TestUpload_AutoTierRecordsEachClass).
		stored := e.storedByClass(t, prefix)
		require.Greater(t, len(stored), 1, "the resume must have stored the files in several classes: %v", stored)
		recorded := recordedByClass(t, project)
		var got []cargoconfig.StorageClass
		for c := range recorded {
			got = append(got, c)
		}
		assert.ElementsMatch(t, keysOf(stored), got, "the ledger must record each class the upload stored in")
	})

	t.Run("--storage-class", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "create-resume-tiers-1887-class"
		src, id := interrupted(t, e, prefix)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--storage-class", "GLACIER")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "was started with --auto-tier")
		assert.ErrorContains(t, err, "resume it without --storage-class, or run it without --resume to start a new upload")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})
}
