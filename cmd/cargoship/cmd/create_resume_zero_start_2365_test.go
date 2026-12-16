package cmd

import (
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

// TestCreateResume_AStateWithNoStartBooksAsTheGatePrices pins #2365: a
// create upload --resume whose local state records no StartTime (one an
// older version saved, or a hand-edited one) priced and booked what the
// interrupted runs stored differently. The ledger's record (resumedRun) fell
// back to the partial manifest's CreatedAt, but with no state, so a direct
// upload booked none of the files the state records stored; the gate
// (resumedLoad of gateState) took the state as it was, and with no start
// priced none of them as stored at all, while a chunked upload's record
// booked the chunks the resume found stored from the partial manifest's
// start. Both take the partial manifest's start now, with the state's
// counts.
func TestCreateResume_AStateWithNoStartBooksAsTheGatePrices(t *testing.T) {
	started := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	gb := func(n int64) float64 { return float64(n) / (1 << 30) }
	std := cargoconfig.StorageClassStandard
	found := &createResumeFound{id: "u1", partial: &manifest.Manifest{CreatedAt: started, Files: []manifest.FileEntry{
		{Path: "/src/a.bin", Size: 100, S3Key: "data/uploads/u1/files/a.bin"},
	}}}
	noStart := &resume.UploadState{UploadID: "u1", CompletedBytes: 300, CompletedFiles: 3}

	for _, tc := range []struct {
		name   string
		result *pipeline.Result
		load   budgetLoad
		u      cost.ClassUsage
		want   *cost.ResumedUsage
	}{
		{"direct", &pipeline.Result{DirectUpload: true}, budgetLoad{sizeGB: gb(1000), objects: 10},
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, StoredBytes: 1000, Objects: 10},
			&cost.ResumedUsage{Since: started, Bytes: 300, Objects: 3}},
		{"chunked", &pipeline.Result{ResumedByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandard: {Bytes: 300, Stored: 300, Objects: 1},
		}}, budgetLoad{sizeGB: gb(1000), members: pipeline.ArchiveMembers{Files: 10}},
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, StoredBytes: 1000, Objects: 4},
			&cost.ResumedUsage{Since: started, Bytes: 300, Objects: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gated := resumedLoad(tc.load, found.gateState(noStart))
			if assert.NotNil(t, gated.stored, "the gate prices what the state records stored") {
				assert.Equal(t, started, gated.stored.since, "from the partial manifest's start")
				assert.InDelta(t, gb(300), gated.stored.sizeGB, 1e-18, "the state's CompletedBytes")
			}

			run := found.resumedRun(noStart, tc.result)
			require.NotNil(t, run)
			assert.Equal(t, started, run.since)
			assert.Equal(t, tc.want, run.of(tc.u), "the ledger books what the gate priced, from when")
		})
	}
	assert.True(t, noStart.StartTime.IsZero(), "the state itself is left as it was")
}
