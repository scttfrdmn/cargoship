package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChooseTransferMode_CountsTheChangeSet pins #1628 item 6. An
// incremental run's transfer mode, its progress totals until the scan's, and
// the totals its resume state saves until then (#1438), were sized by the
// whole tree: chooseTransferMode walked it (EstimateWorkload) beside the scan,
// though the run stores only its change set (IncludeOnlyFiles). The workload
// is the change set's now: each named file once, a regular file only, one
// that is gone passed over. The plan made before the upload is the same
// choice, whatever the tree's counts a caller passes.
func TestChooseTransferMode_CountsTheChangeSet(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for i := range 30 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%02d.txt", i)),
			bytes.Repeat([]byte("c"), 100), 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o700))
	include := []string{"f00.txt", "f01.txt", "f01.txt", "gone.txt", "sub"}
	if err := os.Symlink("f02.txt", filepath.Join(root, "link")); err == nil {
		include = append(include, "link")
	}
	// The tree's 30 files are over the limit of 5, the change set's 2 under it.
	cfg := PipelineConfig{UseRealS3: true, DirectUploadMaxFiles: 5, IncludeOnlyFiles: include}

	p := &Pipeline{config: &cfg}
	applyDirectUploadDefaults(p.config)
	p.config.Quiet = true
	choice, err := p.chooseTransferMode(ctx, root)
	require.NoError(t, err)
	require.NoError(t, choice.walkErr)
	assert.Equal(t, int64(2), choice.fileCount, "the change set's regular files, each once")
	assert.Equal(t, int64(200), choice.totalSize)
	assert.True(t, choice.direct, "sized by the 2 files the run stores, not the tree's 30")

	direct, err := PlanDirectUpload(ctx, &cfg, root)
	require.NoError(t, err)
	assert.True(t, direct, "PlanDirectUpload is the pipeline's choice")
	n, size, err := EstimateWorkload(ctx, root)
	require.NoError(t, err)
	require.Equal(t, int64(30), n)
	direct, err = PlanDirectUploadFor(&cfg, root, n, size)
	require.NoError(t, err)
	assert.True(t, direct, "PlanDirectUploadFor counts the change set, not the tree's counts it was given")

	// With no change set, the whole tree, as before.
	cfg.IncludeOnlyFiles = nil
	choice, err = p.chooseTransferMode(ctx, root)
	require.NoError(t, err)
	assert.Equal(t, int64(30), choice.fileCount)
	assert.False(t, choice.direct)

	// A root that can't be read is the walk's failure: chunks, and no error.
	cfg.IncludeOnlyFiles = include
	choice, err = p.chooseTransferMode(ctx, filepath.Join(root, "missing"))
	require.NoError(t, err)
	assert.Error(t, choice.walkErr)
	assert.False(t, choice.direct)
}
