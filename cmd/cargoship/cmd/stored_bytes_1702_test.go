package cmd

import (
	"context"
	"fmt"
	"strings"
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

// storedManifest1702 is a final manifest of 70 bytes of files in two chunks,
// of which S3 stores 52 bytes as far as it can tell: the first chunk's object
// at its proven size, 12 bytes, and the second, whose size isn't proven, at
// its files' 40.
func storedManifest1702() *manifest.Manifest {
	return &manifest.Manifest{
		Version:    "2.1",
		TotalBytes: 70,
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
}

// TestResumeRecordedStored pins #1702: a resume prices the upload it
// completed on what S3 stores of it, the chunks its final manifest names at
// their objects' sizes where those are known (manifest.UploadStoredBytes), with
// what it left out of the manifest and couldn't delete.
func TestResumeRecordedStored(t *testing.T) {
	m := storedManifest1702()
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

// TestRecordFoundCompleted_StoredBytes pins #1702 for an upload a run found
// stored, which nothing recorded (#1934): its record accrues on what S3
// stores of it as its final manifest names it, and counts its files' bytes
// raw.
func TestRecordFoundCompleted_StoredBytes(t *testing.T) {
	reconcileStore(t)
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "GLACIER_IR", TotalBytes: 70,
		Settings: &resume.UploadSettings{ProjectID: "p"}}))
	t.Cleanup(func() { _ = resume.DeleteState(id) })

	var warn strings.Builder
	recordFoundCompleted(context.Background(), &warn, nil, id, func() (*manifest.Manifest, error) { return storedManifest1702(), nil },
		completedCost{region: "us-east-1", location: "s3://b/p"})

	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1, warn.String())
	e := entries[0]
	assert.Equal(t, []int64{70, 52, 2}, []int64{e.RawBytes, e.StoredBytes, e.Objects}, "raw, what S3 stores, objects")
	assert.Equal(t, "p", e.Project)
}

// TestRecordResumeCost_StoredBytes pins #1702 for a resume whose record names
// no class of its own and whose sweep deleted an object in a class with a
// minimum duration (#2043 review M1): the entry accrues on what S3 stores,
// the sweep's object with it, and the deletion that closes that object leaves
// what S3 stores of the rest.
func TestRecordResumeCost_StoredBytes(t *testing.T) {
	reconcileStore(t)
	var warn strings.Builder
	recordResumeCost(context.Background(), &warn, nil, completedCost{projectID: "p", storageClass: "GLACIER_IR", region: "us-east-1",
		uploadID: "up-r", bytes: 300, stored: 200, objects: 2, location: "s3://b/p"},
		&pipeline.Result{Swept: pipeline.SweepTotal{ByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 40, Objects: 1}}}})

	entries := accrualEntryOf(t, "up-r")
	require.Len(t, entries, 1, warn.String())
	e := entries[0]
	assert.Equal(t, []int64{340, 240, 3}, []int64{e.RawBytes, e.StoredBytes, e.Objects},
		"the upload and the swept object: raw, what S3 stores, objects")
	require.Len(t, e.Closes, 1, "the sweep's deletion closes its object")
	assert.Equal(t, []int64{40, 200, 2}, []int64{e.Closes[0].StoredBytes, e.Closes[0].RemainingBytes, e.Closes[0].RemainingObjects},
		"what is left is what S3 stores of the rest")
}
