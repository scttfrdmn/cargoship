package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlanDirectUpload: the pre-upload plan is the choice the pipeline makes
// when it starts (#1294), so the budget gate counts the objects the upload
// stores. It applies NewPipeline's defaults to a copy and leaves cfg alone.
func TestPlanDirectUpload(t *testing.T) {
	root := t.TempDir()
	for i := range 3 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d.txt", i)), []byte("cargoship-test small file"), 0o600))
	}
	for _, tc := range []struct {
		name string
		cfg  func(*PipelineConfig)
		want bool
	}{
		{"automatic, a few small files", func(*PipelineConfig) {}, true},
		{"automatic, over the file limit", func(c *PipelineConfig) { c.DirectUploadMaxFiles = 2 }, false},
		{"automatic direct mode off", DisableAutoDirectUpload, false},
		{"chunks required", RequireChunkedUpload, false},
		{"--direct-upload", func(c *PipelineConfig) { DisableAutoDirectUpload(c); c.EnableDirectUpload = true }, true},
		{"simulation, not real S3", func(c *PipelineConfig) { c.UseRealS3 = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := PipelineConfig{UseRealS3: true}
			tc.cfg(&cfg)
			before := cfg
			got, err := PlanDirectUpload(context.Background(), &cfg, root)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, before, cfg, "the plan must not change the caller's config")

			// #1632: and the plan for the workload counted already.
			n, size, err := EstimateWorkload(context.Background(), root)
			require.NoError(t, err)
			got, err = PlanDirectUploadFor(&cfg, root, n, size)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "PlanDirectUploadFor")
			assert.Equal(t, before, cfg, "PlanDirectUploadFor must not change the caller's config")

			// The same choice a started pipeline makes.
			p := &Pipeline{config: &cfg}
			applyDirectUploadDefaults(p.config)
			p.config.Quiet = true
			choice, err := p.chooseTransferMode(context.Background(), root)
			require.NoError(t, err)
			assert.Equal(t, tc.want, choice.direct)
		})
	}

	_, err := PlanDirectUpload(context.Background(), &PipelineConfig{UseRealS3: true}, filepath.Join(root, "missing"))
	assert.NoError(t, err, "a walk that fails packs chunks, as the upload does; it is not an error")
}

// TestPlanDirectUpload_FileOverSinglePut: direct mode can't store a file over
// MaxSinglePutSize (#1047). An automatic choice falls back to chunks, and an
// explicit one is the error the upload fails with, as when it starts.
func TestPlanDirectUpload_FileOverSinglePut(t *testing.T) {
	root := t.TempDir()
	sparseFile(t, filepath.Join(root, "big.dat"), MaxSinglePutSize+1)
	ctx := context.Background()

	// Thresholds raised so the automatic choice would take direct mode.
	auto := &PipelineConfig{UseRealS3: true, DirectUploadThresholdMB: 1 << 20, DirectUploadAvgSizeMB: 1 << 20}
	direct, err := PlanDirectUpload(ctx, auto, root)
	require.NoError(t, err)
	assert.False(t, direct, "automatic direct mode falls back to chunks")

	_, err = PlanDirectUpload(ctx, &PipelineConfig{UseRealS3: true, EnableDirectUpload: true}, root)
	assert.ErrorContains(t, err, "5 GiB", "an explicit direct upload fails up front")

	// #1632: the plan for the workload counted already looks for the file too.
	n, size, err := EstimateWorkload(ctx, root)
	require.NoError(t, err)
	direct, err = PlanDirectUploadFor(auto, root, n, size)
	require.NoError(t, err)
	assert.False(t, direct, "PlanDirectUploadFor: automatic direct mode falls back to chunks")
	_, err = PlanDirectUploadFor(&PipelineConfig{UseRealS3: true, EnableDirectUpload: true}, root, n, size)
	assert.ErrorContains(t, err, "5 GiB", "PlanDirectUploadFor: an explicit direct upload fails up front")
}

// TestResult_StoredObjects: one object per file in direct mode, one per chunk
// otherwise, skipped chunks included (#1294).
func TestResult_StoredObjects(t *testing.T) {
	assert.EqualValues(t, 1000, (&Result{DirectUpload: true, TotalFiles: 1000, TotalChunks: 3}).StoredObjects())
	assert.EqualValues(t, 7, (&Result{TotalFiles: 1000, TotalChunks: 7, ChunksSkipped: 2}).StoredObjects())
	assert.EqualValues(t, 0, (&Result{}).StoredObjects())
}
