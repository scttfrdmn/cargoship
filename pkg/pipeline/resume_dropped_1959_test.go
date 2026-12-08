package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReplacedDirectFiles pins #1959's choice of the direct objects a resume
// deletes: those of the entries it dropped, unless an entry it keeps names
// the object too. A chunked upload's dropped entries are in chunks, which
// WithoutUnboundChunks chooses.
func TestReplacedDirectFiles(t *testing.T) {
	kept := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "keep", S3Key: "p/uploads/u/files/keep"},
		{Path: "dup", S3Key: "p/uploads/u/files/orig", IsDuplicate: true, OriginalS3Key: "p/uploads/u/files/orig"},
	}}
	dropped := []manifest.FileEntry{
		{Path: "gone", S3Key: "p/uploads/u/files/gone"},
		{Path: "orig", S3Key: "p/uploads/u/files/orig"},
		{Path: "unstored"},
		{Path: "gone", S3Key: "p/uploads/u/files/gone"},
	}
	direct := &Pipeline{directUploader: &DirectUploaderStage{}}
	assert.Equal(t, []manifest.FileEntry{{Path: "gone", S3Key: "p/uploads/u/files/gone"}},
		direct.replacedDirectFiles(kept, dropped))
	assert.Nil(t, direct.replacedDirectFiles(kept, nil))
	assert.Nil(t, (&Pipeline{}).replacedDirectFiles(kept, dropped), "a chunked run deletes no file object")
}

// TestResult_CountsTheUndeleted pins #1959's count of what a resume left out
// of its manifest and couldn't delete: StoredObjects and StoredByClass include
// it, so the budget ledger records it.
func TestResult_CountsTheUndeleted(t *testing.T) {
	tests := []struct {
		name        string
		r           Result
		undeleted   map[types.StorageClass]ClassTotal
		wantObjects int64
		wantByClass map[types.StorageClass]ClassTotal
		wantLeft    ClassTotal
	}{
		{name: "none", r: Result{TotalChunks: 3, StoredByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
			wantObjects: 3, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
		{name: "a chunk", r: Result{TotalChunks: 3, StoredByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
			undeleted:   map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 7, Objects: 1}},
			wantObjects: 4, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 37, Objects: 4}},
			wantLeft: ClassTotal{Bytes: 7, Objects: 1}},
		{name: "direct files in two classes", r: Result{DirectUpload: true, TotalFiles: 5},
			undeleted:   map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 2, Objects: 1}, "GLACIER_IR": {Bytes: 3, Objects: 2}},
			wantObjects: 8, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 2, Objects: 1},
				"GLACIER_IR": {Bytes: 3, Objects: 2}},
			wantLeft: ClassTotal{Bytes: 5, Objects: 3}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{undeleted: tc.undeleted}
			r := tc.r
			p.addUndeleted(&r)
			assert.Equal(t, tc.wantLeft, r.Undeleted)
			assert.Equal(t, tc.wantObjects, r.StoredObjects())
			assert.Equal(t, tc.wantByClass, r.StoredByClass)
		})
	}
}
