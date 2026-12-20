package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestBudgetGate_PricesTheFilesThePipelineStores pins #2609 without the
// emulator: an upload's gate scans what the pipeline stores (gateScan), the
// change set of an incremental or of a sync (IncludeOnlyFiles), not the
// whole source. The direct-or-chunked choice it prices by (gateObjects) is
// the pipeline's for those files too: 1,001 files are packed into chunks,
// over direct mode's 1,000, and one of them is stored directly.
func TestBudgetGate_PricesTheFilesThePipelineStores(t *testing.T) {
	ctx := context.Background()
	const n = 1001
	root := t.TempDir()
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%04d.txt", i)), []byte("cargoship-test 2609\n"), 0o600))
	}
	whole := pipeline.DefaultUploadConfig()
	files, err := gateScan(root, whole)
	require.NoError(t, err)
	require.Len(t, files, n, "without a change set, every file")
	assert.Zero(t, gateObjects(ctx, whole, root, len(files)), "1,001 files are packed into chunks")

	changed := pipeline.DefaultUploadConfig()
	changed.IncludeOnlyFiles = []string{"f0007.txt", "f1000.txt", "gone.txt"}
	files, err = gateScan(root, changed)
	require.NoError(t, err)
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	assert.ElementsMatch(t, []string{"f0007.txt", "f1000.txt"}, names, "the change set's files, as the source holds them")
	assert.EqualValues(t, 2, gateObjects(ctx, changed, root, len(files)), "which the pipeline stores directly, one object each")
}
