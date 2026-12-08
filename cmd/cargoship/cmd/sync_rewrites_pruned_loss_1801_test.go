package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestPrunedRewriteLostWarning_SaysWhyTheObjectIsLost (#1801): the warning of
// a version whose manifest a prune removed says why an object gone is lost,
// and names no delete to finish: a delete removes the manifest last.
func TestPrunedRewriteLostWarning_SaysWhyTheObjectIsLost(t *testing.T) {
	p := syncRunParams{bucket: "b", prefix: "p"}
	gone := []string{"p/uploads/v1/shard-1/chunk-rebalance-1.tar.zst"}
	for files, said := range map[int]string{1: "one of the 1 file the dataset read", 2: "one of the 2 files the dataset read"} {
		r := manifestcache.Rewrite{UploadID: "v1", At: time.Unix(0, 0), Objects: []string{gone[0], "x"}, Files: files}
		w := prunedRewriteLostWarning(p, r, gone)
		t.Log(w)
		assert.Contains(t, w, "is missing 1 of the 2 data objects it listed under its uploads/v1/ then ("+gone[0])
		assert.Contains(t, w, "and its manifest is gone")
		assert.Contains(t, w, said)
		assert.Contains(t, w, "s3://b/p still reads all of them")
		assert.Contains(t, w, "uploads every file again as a full version")
		assert.NotContains(t, w, "cargoship delete s3://")
		// #1901 item 2: and the cause that loses nothing, which the
		// troubleshooting row names.
		assert.Contains(t, w, "unless a `cargoship balance --execute` moved their files and this writer recorded "+
			"its new chunks before the objects were deleted")
		assert.Contains(t, w, "A cycle that ran while the balance was underway records them so")
		assert.Contains(t, w, "a vacated chunk the balance left in place was removed by hand")
	}
}

// TestReadFiles_CountsTheStoredFilesUnderEachRoot (#1801): each file is
// counted under the root of the upload whose object holds it, a chunk's files
// one by one, and a file never stored isn't counted.
func TestReadFiles_CountsTheStoredFilesUnderEachRoot(t *testing.T) {
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "a", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
		{Path: "b", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
		{Path: "c", S3Key: "uploads/v2/files/c"},
		{Path: "d"},
	}}
	assert.Equal(t, map[string]int{"v1": 2, "v2": 1}, readFiles(m, "p"))
}
