package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestChainDataLostError_NamesEachObjectAndFileOnce: a chunk holds many
// files, and a split file has an entry for each part, so the refusal counts
// objects and files apart, each once (#2196).
func TestChainDataLostError_NamesEachObjectAndFileOnce(t *testing.T) {
	chunk := "p/uploads/v1/shard-0/chunk-0.tar.zst"
	e := &chainDataLostError{uploadID: "v2",
		full: "run `cargoship sync --force` to upload every file as a full version of the dataset",
		missing: &chainObjectsMissingError{bucket: "b", keys: []string{chunk, chunk, chunk, "p/uploads/v0/files/d.txt"},
			files: []string{"big.bin", "big.bin", "c.txt", "d.txt"}}}
	msg := e.Error()
	assert.Contains(t, msg, "upload v2, the version this sync builds on,")
	assert.Contains(t, msg, "2 of those objects are missing (s3://b/"+chunk+" among them)")
	assert.Contains(t, msg, `3 file(s) of the dataset don't restore: "big.bin", "c.txt", "d.txt".`)
	assert.Contains(t, msg, "`cargoship delete --allow-dependents`")
	assert.Contains(t, msg, "so nothing was recorded. Run `cargoship sync --force` to upload every file")
}

// TestCheckChainData_ADatasetOfTheParentsOwnFilesListsNothing: the files
// the parent's own roots hold are checkData's, so a dataset of only those,
// as a chain of one version is, makes no request (#2196). A nil client
// would panic on one.
func TestCheckChainData_ADatasetOfTheParentsOwnFilesListsNothing(t *testing.T) {
	p := &syncParent{bucket: "b", prefix: "p", uploadID: "v1"}
	m := &manifest.Manifest{UploadID: "v1", Prefix: "p", Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: "uploads/v1/files/a.txt"},
		{Path: "never-stored.txt"}, // #902: a failed run's entry names no object
	}}
	require.NoError(t, p.checkChainData(context.Background(), m, "run `cargoship sync --force`"))
}
