package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

const (
	mayLandID  = "20261231-3182"
	mayLandURL = "s3://b/p/uploads/" + mayLandID + "/manifest.json.gz"
)

// stoppedManifestWrite is a run's result whose final manifest write a signal
// stopped, with an attempt S3 didn't answer (#3160).
func stoppedManifestWrite() *pipeline.Result {
	stopped := &pipeline.ManifestWriteInterruptedError{Bucket: "b", Key: "p/uploads/" + mayLandID + "/manifest.json.gz",
		Err: context.Canceled, Sent: manifest.ObjectStamp{Key: "p/uploads/" + mayLandID + "/manifest.json.gz", Size: 42,
			ETag: `"e"`}}
	return &pipeline.Result{UploadID: mayLandID, Interrupted: true, Errors: []error{fmt.Errorf("run: %w", stopped)}}
}

// TestPendingManifest pins #3182's one rule: a final manifest write S3 may
// yet store is one whether it couldn't be confirmed or a signal stopped it,
// so every caller records and advises on both alike.
func TestPendingManifest(t *testing.T) {
	unconfirmed := &pipeline.ManifestUnconfirmedError{Bucket: "b", Key: "k", WriteErr: errors.New("lost")}
	for _, tc := range []struct {
		name    string
		result  *pipeline.Result
		wantKey string
		wantURL string
	}{
		{name: "no result"},
		{name: "another error", result: &pipeline.Result{Errors: []error{errors.New("cargoship-test failure")}}},
		{name: "unconfirmed", result: &pipeline.Result{Errors: []error{unconfirmed}}, wantKey: "k", wantURL: "s3://b/k"},
		{name: "stopped by a signal", result: stoppedManifestWrite(), wantKey: "p/uploads/" + mayLandID + "/manifest.json.gz",
			wantURL: mayLandURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := pendingManifest(tc.result)
			assert.Equal(t, tc.wantURL, manifestMayLandAt(tc.result))
			if tc.wantKey == "" {
				assert.Nil(t, u)
				return
			}
			require.NotNil(t, u)
			assert.Equal(t, tc.wantKey, u.Key)
			assert.Equal(t, "b", u.Bucket)
		})
	}
	// The stopped write's stamp is what a write-only writer's next cycle
	// lists for (recordPending), so it is carried.
	u := pendingManifest(stoppedManifestWrite())
	assert.Equal(t, manifest.ObjectStamp{Key: "p/uploads/" + mayLandID + "/manifest.json.gz", Size: 42, ETag: `"e"`}, u.Sent)
	// It is still an interruption, which exits 130 or 143.
	assert.True(t, interruptedRun(syscall.SIGTERM, stoppedManifestWrite(), nil))
	assert.Nil(t, unconfirmedManifest(stoppedManifestWrite()))
}

// assertNoDeleteBeforeTheWait checks that msg, the advice after a signal
// stopped a final manifest write that S3 may yet store, says so, and names a
// delete only once the write can't land and no manifest is found: not at all
// when a resume can continue the upload.
func assertNoDeleteBeforeTheWait(t *testing.T, msg string, resumable bool) {
	t.Helper()
	assert.Contains(t, msg, "which S3 may yet store at "+mayLandURL)
	assert.Contains(t, msg, "Nothing was deleted")
	if resumable {
		assert.NotContains(t, msg, "cargoship delete", "a delete removes what the manifest may yet name")
		assert.Contains(t, msg, "Don't delete the upload")
		return
	}
	wait := strings.Index(msg, "Wait 15 minutes, until no request of the run can still be stored, then run "+
		"`cargoship verify s3://b/p/uploads/"+mayLandID+"`")
	none := strings.Index(msg, "If it finds none")
	del := strings.Index(msg, "`cargoship delete`")
	require.GreaterOrEqual(t, wait, 0, msg)
	require.Greater(t, none, wait, msg)
	assert.Greater(t, del, none, "the delete is named only once the write can't land, and isn't stored: %s", msg)
}

// TestInterruptedErrors_ManifestMayLand pins #3182 for each command's
// interruption: the Unsaved cases, and sync's !saved case and its rerun,
// said to `cargoship delete` the upload, or that its objects stay until a
// delete removes them, after a signal stopped the final manifest's write,
// which S3 may yet store.
func TestInterruptedErrors_ManifestMayLand(t *testing.T) {
	stopped := func(unsaved, partial bool, dir string) *InterruptedError {
		return &InterruptedError{Signal: syscall.SIGINT, UploadID: mayLandID, Unsaved: unsaved, Started: true,
			Partial: partial, Dir: dir, Manifest: mayLandURL}
	}
	for _, tc := range []struct {
		name      string
		err       error
		resumable bool
		want      string
	}{
		{name: "upload, saved", err: stopped(false, true, ""), resumable: true,
			want: "run the same command with --resume: it writes the manifest if it isn't stored"},
		{name: "upload, unsaved, partial", err: stopped(true, true, ""), resumable: true,
			want: "`cargoship create upload --resume` of the same source and destination finishes it"},
		{name: "upload, unsaved", err: stopped(true, false, ""),
			want: "running the same command again uploads it as a new upload"},
		{name: "create upload, unsaved, partial", err: stopped(true, true, "src dir"), resumable: true,
			want: "run `cargoship create upload --resume 'src dir'` with the same --bucket and --prefix"},
		{name: "create upload, unsaved", err: stopped(true, false, "src"),
			want: "running the same command again uploads it as a new upload"},
		{name: "create upload of several, saved", err: interruptedDir(stopped(false, true, "b"), []string{"a", "b", "c"}, 1),
			resumable: true, want: "run the same command with --resume and b as its only SOURCE_DIR: it writes the manifest"},
		{name: "create upload of several, unsaved", err: interruptedDir(stopped(true, false, "b"), []string{"a", "b"}, 1),
			want: "uploading b again uploads it as a new upload"},
		{name: "sync, saved", err: &syncInterruptedError{InterruptedError: stopped(false, false, ""), saved: true,
			partial: true, started: true}, resumable: true,
			want: "run `cargoship resume " + mayLandID + "`: it writes the manifest if it isn't stored"},
		{name: "sync with --writer-id, saved", err: &syncInterruptedError{InterruptedError: stopped(false, false, ""),
			saved: true, started: true, trust: " --trust-plaintext-manifest"}, resumable: true,
			want: "run `cargoship resume " + mayLandID + " --trust-plaintext-manifest`"},
		{name: "sync, unsaved", err: &syncInterruptedError{InterruptedError: stopped(true, false, ""), partial: true,
			started: true}, want: "running the sync again uploads it as a new upload"},
		{name: "resume", err: &resumeInterruptedError{InterruptedError: stopped(false, false, ""), flags: " --force"},
			resumable: true, want: "run `cargoship resume " + mayLandID + " --force` again: it writes the manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.err.Error()
			t.Log(msg)
			assert.Contains(t, msg, tc.want)
			assertNoDeleteBeforeTheWait(t, msg, tc.resumable)
			assert.Equal(t, ExitInterrupted, ExitCode(tc.err))
		})
	}
	// A sync's rerun alternative no longer says the objects stay until a
	// delete removes them.
	msg := (&syncInterruptedError{InterruptedError: stopped(false, false, ""), saved: true, partial: true,
		started: true}).Error()
	assert.Contains(t, msg, "Running the sync again instead finds upload "+mayLandID+" as the newest version if its "+
		"manifest is stored")
}

// TestCycleFailure_ManifestMayLand pins #3182 for a ghostship cycle the
// agent's signal stopped as it wrote its final manifest: it is still an
// interruption, which a --once run exits 130 or 143 for, but it says the
// manifest may yet be stored, and names no delete.
func TestCycleFailure_ManifestMayLand(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&stopSignal{sig: syscall.SIGTERM})
	err := cycleFailure(ctx, syncRunParams{}, stoppedManifestWrite(), nil)
	require.Error(t, err)
	t.Log(err)
	var stopped *cycleInterruptedError
	require.True(t, errors.As(err, &stopped), "%v", err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "as it wrote its final manifest, which S3 may yet store at "+mayLandURL)
	assert.ErrorContains(t, err, "if S3 stores the manifest, the next cycle builds on that version")
	assert.NotContains(t, err.Error(), "cargoship delete")

	// One stopped elsewhere says what it did.
	err = cycleFailure(ctx, syncRunParams{}, &pipeline.Result{UploadID: mayLandID, Interrupted: true}, nil)
	assert.ErrorContains(t, err, "its next cycle backs up the changes again as a new upload")
}
