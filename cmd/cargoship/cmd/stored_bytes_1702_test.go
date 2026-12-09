package cmd

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResumeRecordedStored pins #1702: a resume prices the upload it
// completed on what S3 stores of it, the chunks its final manifest names at
// their objects' sizes where those are known (manifest.UploadStoredBytes), with
// what it left out of the manifest and couldn't delete.
func TestResumeRecordedStored(t *testing.T) {
	m := &manifest.Manifest{
		Version: "2.1",
		Files: []manifest.FileEntry{
			{Path: "a", Size: 10, S3Key: "k1"},
			{Path: "b", Size: 20, S3Key: "k1"},
			{Path: "c", Size: 40, S3Key: "k2"},
		},
		Chunks: []manifest.ChunkEntry{
			{ID: 1, S3Key: "k1", CompressedSize: 12, Checksum: "sha256:00"}, // its object's size
			{ID: 2, S3Key: "k2", CompressedSize: 5},                         // not proven: its files' bytes
		},
	}
	tests := []struct {
		name   string
		m      *manifest.Manifest
		result *pipeline.Result
		want   int64
	}{
		{"nothing left", m, &pipeline.Result{}, 52},
		{"a chunk left", m, &pipeline.Result{Undeleted: pipeline.ClassTotal{Bytes: 7, Objects: 1}}, 59},
		{"no result", m, nil, 52},
		{"no manifest", nil, &pipeline.Result{Undeleted: pipeline.ClassTotal{Bytes: 7, Objects: 1}}, 100},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resumeRecordedStored(tc.m, tc.result, 100))
		})
	}
}

// TestUploadClassUsage_StoredBytes pins #1702: the ledger entry of each class
// an upload stored in carries what S3 stores there, and an upload in its one
// requested class carries stored.
func TestUploadClassUsage_StoredBytes(t *testing.T) {
	tests := []struct {
		name   string
		class  string
		result *pipeline.Result
		want   []cost.ClassUsage
	}{
		{"no classes counted", "", &pipeline.Result{TotalChunks: 2},
			[]cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 90, StoredBytes: 60, Objects: 2}}},
		{"all in the requested class", "GLACIER_IR", &pipeline.Result{TotalChunks: 1, StoredByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 80, Stored: 50, Objects: 1},
		}}, []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 90, StoredBytes: 60, Objects: 1}}},
		{"one class each", "STANDARD", &pipeline.Result{TotalChunks: 2, StoredByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandardIa: {Bytes: 30, Stored: 20, Objects: 1},
			types.StorageClassGlacierIr:  {Bytes: 60, Stored: 41, Objects: 1},
		}}, []cost.ClassUsage{
			{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 60, StoredBytes: 41, Objects: 1},
			{StorageClass: cargoconfig.StorageClassStandardIA, SizeBytes: 30, StoredBytes: 20, Objects: 1},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, uploadClassUsage(tc.class, tc.result, 90, 60))
		})
	}
}
