package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeGateLoad_CountsWhatTheInterruptedRunsStored pins #2199 at the
// gate: a resume records the whole upload, so the gate counts what the
// interrupted runs stored too, from when the first run started, as well as
// what is left. Gated on what is left alone, the part already stored was
// booked without ever being checked against the budget.
func TestResumeGateLoad_CountsWhatTheInterruptedRunsStored(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("data"), 0o600))
	}
	started := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	state := func(encrypt bool) *resume.UploadState {
		return &resume.UploadState{SourceDir: src, StartTime: started, TotalFiles: 3, CompletedFiles: 1, TotalBytes: 3 << 30,
			CompletedBytes: 1 << 30, EncryptManifest: encrypt}
	}
	ctx := context.Background()
	scanned, err := manifest.ScanLocalFiles(src)
	require.NoError(t, err)

	direct := resumeGateLoad(ctx, state(false))
	assert.InDelta(t, 2.0, direct.sizeGB, 1e-12, "what is left")
	require.NotNil(t, direct.stored, "and what the interrupted run stored")
	assert.InDelta(t, 1.0, direct.stored.sizeGB, 1e-12)
	assert.Equal(t, int64(1), direct.stored.objects, "a direct upload's file, one object")
	assert.Zero(t, direct.stored.members)
	assert.Equal(t, started, direct.stored.since, "stored from the first run's start")
	assert.Nil(t, direct.stored.stored)

	chunked := resumeGateLoad(ctx, state(true))
	require.NotNil(t, chunked.stored)
	assert.Zero(t, chunked.stored.objects, "chunks: the estimate's objects")
	want := resumeMembers(src, scanned, nil, 1)
	want.FrameSize = pipeline.DefaultFrameSize
	assert.Equal(t, want, chunked.stored.members, "the archive's allowance for the file stored")

	none := state(false)
	none.CompletedFiles, none.CompletedBytes = 0, 0
	assert.Nil(t, resumeGateLoad(ctx, none).stored, "nothing stored, nothing more to count")
}
