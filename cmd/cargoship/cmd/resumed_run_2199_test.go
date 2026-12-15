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

// TestResumedRun_WhatTheInterruptedRunsStored pins what a resume's record
// gives each class's accrual entry of what the upload's interrupted runs
// stored, and since when (#2199): a chunked upload's chunks the resume found
// stored, at what S3 stores of them where the class is priced on that, and
// what it left, swept or replaced of them; a direct upload's files, as its
// state records them; and an upload a resume found completed, whole.
func TestResumedRun_WhatTheInterruptedRunsStored(t *testing.T) {
	started := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	state := &resume.UploadState{StartTime: started, CompletedBytes: 900, CompletedFiles: 9}
	std, ia := cargoconfig.StorageClassStandard, cargoconfig.StorageClassStandardIA
	chunked := &pipeline.Result{
		ResumedByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandard: {Bytes: 600, Stored: 400, Objects: 2},
		},
		Swept: pipeline.SweepTotal{ByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandardIa: {Bytes: 70, Stored: 70, Objects: 1},
		}},
		ReplacedDeleted: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandard: {Bytes: 30, Stored: 20, Objects: 1},
		},
	}
	direct := &pipeline.Result{DirectUpload: true,
		ResumedByClass: map[types.StorageClass]pipeline.ClassTotal{ // in CompletedBytes already
			types.StorageClassStandard: {Bytes: 5, Stored: 5, Objects: 1},
		},
		Swept: pipeline.SweepTotal{ByClass: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassStandard: {Bytes: 8, Stored: 8, Objects: 1},
		}},
	}
	// A create upload --resume with no local state: its partial manifest
	// names one 3 GiB file stored, and one not yet (#2307).
	noState := &createResumeFound{partial: &manifest.Manifest{CreatedAt: started, Files: []manifest.FileEntry{
		{Path: "/src/stored.bin", Size: 3 << 30, S3Key: "data/uploads/u/files/stored.bin"},
		{Path: "/src/pending.bin", Size: 1 << 30},
	}}}
	tests := []struct {
		name string
		run  *resumedRun
		u    cost.ClassUsage
		want *cost.ResumedUsage
	}{
		{"not a resume", nil, cost.ClassUsage{StorageClass: std, SizeBytes: 1000, Objects: 10}, nil},
		{"a state that says no start", resumedRunOf(&resume.UploadState{CompletedBytes: 900}, chunked),
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, Objects: 10}, nil},
		{"chunked, priced on what S3 stores", resumedRunOf(state, chunked),
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, StoredBytes: 800, Objects: 5},
			&cost.ResumedUsage{Since: started, Bytes: 420, Objects: 3}},
		{"chunked, priced on its raw bytes", resumedRunOf(state, chunked),
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, Objects: 5},
			&cost.ResumedUsage{Since: started, Bytes: 630, Objects: 3}},
		{"chunked, a class it swept", resumedRunOf(state, chunked),
			cost.ClassUsage{StorageClass: ia, SizeBytes: 70, StoredBytes: 70, Objects: 1},
			&cost.ResumedUsage{Since: started, Bytes: 70, Objects: 1}},
		{"chunked, a class only the resume stored in", resumedRunOf(state, chunked),
			cost.ClassUsage{StorageClass: cargoconfig.StorageClassGlacierIR, SizeBytes: 50, StoredBytes: 40, Objects: 1}, nil},
		{"direct: the state's files, and what it swept", resumedRunOf(state, direct),
			cost.ClassUsage{StorageClass: std, SizeBytes: 2000, StoredBytes: 2000, Objects: 20},
			&cost.ResumedUsage{Since: started, Bytes: 908, Objects: 10}},
		{"direct, under --auto-tier: each class is given them", resumedRunOf(state, direct),
			cost.ClassUsage{StorageClass: ia, SizeBytes: 300, StoredBytes: 300, Objects: 3},
			&cost.ResumedUsage{Since: started, Bytes: 900, Objects: 9}},
		{"no result: the state's", resumedRunOf(state, nil),
			cost.ClassUsage{StorageClass: std, SizeBytes: 2000, Objects: 20},
			&cost.ResumedUsage{Since: started, Bytes: 900, Objects: 9}},
		{"found completed: the whole upload", &resumedRun{since: started, state: state, whole: true},
			cost.ClassUsage{StorageClass: std, SizeBytes: 2000, StoredBytes: 1500, Objects: 20},
			&cost.ResumedUsage{Since: started, Bytes: 1500, Objects: 20}},
		{"no local state: since the partial manifest's start", (&createResumeFound{
			partial: &manifest.Manifest{CreatedAt: started}}).resumedRun(nil, chunked),
			cost.ClassUsage{StorageClass: std, SizeBytes: 1000, StoredBytes: 800, Objects: 5},
			&cost.ResumedUsage{Since: started, Bytes: 420, Objects: 3}},
		// #2307: a direct upload with no local state booked only what the
		// resume swept, not the files the partial manifest names stored,
		// which the gate prices from its start (gateState).
		{"direct, no local state: the files the partial manifest names stored", noState.resumedRun(nil, direct),
			cost.ClassUsage{StorageClass: std, SizeBytes: 4 << 30, StoredBytes: 4 << 30, Objects: 3},
			&cost.ResumedUsage{Since: started, Bytes: 3<<30 + 8, Objects: 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.run.of(tc.u))
			got := tc.run.usage([]cost.ClassUsage{tc.u})
			require.Len(t, got, 1)
			assert.Equal(t, tc.want, got[0].Resumed, "usage gives each class its own")
		})
	}

	set := &cost.ResumedUsage{Since: started.Add(time.Hour), Bytes: 1}
	got := resumedRunOf(state, chunked).usage([]cost.ClassUsage{{StorageClass: std, SizeBytes: 9, Resumed: set}})
	assert.Same(t, set, got[0].Resumed, "a class that says its own is kept")
	assert.Nil(t, (*createResumeFound)(nil).resumedRun(nil, chunked), "a run that resumes nothing")

	// #2307: with no local state, the ledger books what the gate prices.
	gated := noState.gateState(nil)
	require.NotNil(t, gated)
	assert.Equal(t, &cost.ResumedUsage{Since: gated.StartTime, Bytes: gated.CompletedBytes, Objects: gated.CompletedFiles},
		noState.resumedRun(nil, nil).of(cost.ClassUsage{StorageClass: std, SizeBytes: 4 << 30, Objects: 2}),
		"the files the partial manifest names stored, from its start, as gateState gives the gate them")
}

// TestResumedLoad_PricesTheStoredPartFromTheFirstRun pins #2199's gate for
// upload --resume and create upload --resume, which price the whole source:
// what the interrupted runs stored, the state's CompletedBytes, is priced
// from the first run's start, as the resume's record books it, and the rest
// from now. The volume quota still counts the whole.
func TestResumedLoad_PricesTheStoredPartFromTheFirstRun(t *testing.T) {
	started := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	gb := func(n int64) float64 { return float64(n) / (1 << 30) }
	classes := []cargoconfig.StorageClass{cargoconfig.StorageClassStandard, cargoconfig.StorageClassGlacierIR}
	state := &resume.UploadState{StartTime: started, CompletedBytes: 300, CompletedFiles: 3}

	direct := resumedLoad(budgetLoad{sizeGB: gb(1000), objects: 10, classes: classes}, state)
	require.NotNil(t, direct.stored)
	assert.InDelta(t, gb(700), direct.sizeGB, 1e-18)
	assert.Equal(t, int64(7), direct.objects)
	assert.Equal(t, budgetLoad{sizeGB: gb(300), objects: 3, classes: classes, since: started}, *direct.stored)

	members := pipeline.ArchiveMembers{Files: 10, LongestName: 40, Summed: true, Padding: 99, PAXRecords: 512, FrameSize: 1 << 20}
	chunked := resumedLoad(budgetLoad{sizeGB: gb(1000), members: members}, state)
	require.NotNil(t, chunked.stored)
	assert.Equal(t, pipeline.ArchiveMembers{Files: 7, LongestName: 40, FrameSize: 1 << 20}, chunked.members,
		"each part's files at the most, which errs high")
	assert.Equal(t, pipeline.ArchiveMembers{Files: 3, LongestName: 40, FrameSize: 1 << 20}, chunked.stored.members)
	assert.Zero(t, chunked.objects)

	more := resumedLoad(budgetLoad{sizeGB: gb(200), objects: 2}, state)
	assert.InDelta(t, 0, more.sizeGB, 1e-18, "no more stored than the whole")
	assert.InDelta(t, gb(200), more.stored.sizeGB, 1e-18)
	assert.Equal(t, int64(2), more.stored.objects)

	whole := budgetLoad{sizeGB: gb(1000), objects: 10}
	for name, st := range map[string]*resume.UploadState{
		"not a resume":    nil,
		"nothing stored":  {StartTime: started},
		"no start":        {CompletedBytes: 300, CompletedFiles: 3},
		"stored negative": {StartTime: started, CompletedBytes: -1},
	} {
		assert.Equal(t, whole, resumedLoad(whole, st), name)
	}
}
