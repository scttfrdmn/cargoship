//go:build integration

package cmd

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// saveInterruptedState writes the local resume state an interrupted upload of
// src to prefix would have left, recording mode.
func (e *uploadEmulator) saveInterruptedState(t *testing.T, src, prefix, uploadID, mode string) {
	t.Helper()
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	st := &resume.UploadState{
		UploadID: uploadID, StartTime: time.Now(), LastSave: time.Now(),
		SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
		TotalFiles: 3, CompletedFiles: 1,
		Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: mode},
	}
	require.NoError(t, resume.SaveState(st))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
}

// TestUpload_ResumeKeepsTheTransferMode pins #1282 for `upload --resume`: the
// resumed run keeps the mode the upload started in, whatever automatic mode
// would choose for the tree, and a flag that asks for the other mode is a
// usage error.
func TestUpload_ResumeKeepsTheTransferMode(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct

	t.Run("chunked upload resumed chunked", func(t *testing.T) {
		e.saveInterruptedState(t, src, "resume-chunked", "20261201-resumec1", resume.TransferModeChunked)
		_, err := e.upload(t, src, "resume-chunked", "--resume")
		require.NoError(t, err)
		ms := e.manifestsUnder(t, "resume-chunked")
		require.Len(t, ms, 1)
		assert.Equal(t, "20261201-resumec1", ms[0].UploadID)
		assert.Positive(t, ms[0].TotalChunks, "a chunked upload must resume into chunks, not direct objects")
	})

	t.Run("direct flag on a chunked upload", func(t *testing.T) {
		e.saveInterruptedState(t, src, "resume-conflict-c", "20261201-resumec2", resume.TransferModeChunked)
		for _, flag := range []string{"--direct-upload", "--force-direct-upload"} {
			_, err := e.upload(t, src, "resume-conflict-c", "--resume", flag)
			require.Error(t, err, flag)
			assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", flag, err)
		}
		assert.Empty(t, e.keys(t, "resume-conflict-c"))
	})

	t.Run("--direct-upload=false on a direct upload", func(t *testing.T) {
		e.saveInterruptedState(t, src, "resume-conflict-d", "20261201-resumed2", resume.TransferModeDirect)
		_, err := e.upload(t, src, "resume-conflict-d", "--resume", "--direct-upload=false")
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Empty(t, e.keys(t, "resume-conflict-d"))
	})
}
