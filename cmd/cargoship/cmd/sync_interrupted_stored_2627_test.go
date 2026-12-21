package cmd

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestSyncInterrupted_SaysWhatS3Holds pins #2627: an interrupted sync's error
// says it kept stored objects only when its run stored any.
func TestSyncInterrupted_SaysWhatS3Holds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *pipeline.Result
		stored bool
	}{
		{"no run", nil, false},
		{"nothing stored", &pipeline.Result{Interrupted: true}, false},
		{"a chunk stored", &pipeline.Result{UploadedKeys: []string{"p/uploads/u/chunk-0.tar.zst"}}, true},
		{"a direct file stored", &pipeline.Result{StoredData: true, DirectUpload: true}, true},
		{"its partial manifest stored", &pipeline.Result{PartialManifestStored: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.stored, syncStored(tc.result))
		})
	}

	stop := &InterruptedError{Signal: syscall.SIGTERM, UploadID: "u1"}
	err := &syncInterruptedError{InterruptedError: stop, partial: true, saved: true, started: false}
	assert.Equal(t, ExitTerminated, ExitCode(err))
	assert.EqualError(t, err, "sync upload u1 interrupted by SIGTERM before it stored anything in S3: only its local "+
		"resume state is kept, so `cargoship resume u1` starts the upload over, as running the sync again does. "+
		"`cargoship resume clean u1` removes the state")

	// One that stored something says so, as before.
	err = &syncInterruptedError{InterruptedError: stop, partial: true, saved: true, started: true}
	assert.ErrorContains(t, err, "what it stored so far, its partial manifest and the resume state are kept")
}
