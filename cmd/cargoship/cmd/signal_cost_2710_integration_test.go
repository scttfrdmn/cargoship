//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// signalAfterRun swaps the commands' signal handler for one that receives
// sig just after the run's end looks for a signal: the first time its caught
// is called, once it has answered. killed reports whether sig landed with the
// handler released, where its default handling ends the process before
// anything after, the run's cost record among them (#2710). off puts the
// commands' own handler back, for a run after.
func signalAfterRun(t *testing.T, sig os.Signal) (killed func() bool, off func()) {
	t.Helper()
	prev := signalHandler
	off = func() { signalHandler = prev }
	t.Cleanup(off)
	var dead atomic.Bool
	signalHandler = func(parent context.Context) (context.Context, func() os.Signal, func()) {
		ch := make(chan os.Signal, 1)
		var released atomic.Bool
		ctx, caught, stop := cancelOnSignals(parent, ch, func() { released.Store(true) })
		var once sync.Once
		return ctx, func() os.Signal {
			got := caught()
			once.Do(func() {
				if released.Load() {
					dead.Store(true)
					return
				}
				ch <- sig
			})
			return got
		}, stop
	}
	return dead.Load, off
}

// requireLateSignalSaid checks that the run that sig reached after it
// completed upload id says so once, and stands: it exits 0.
func requireLateSignalSaid(t *testing.T, killed func() bool, err error, out, sig, id string) {
	t.Helper()
	require.False(t, killed(), "%s landed after the handler was released, which ends the process before the run's cost "+
		"is recorded: %s", sig, out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "⚠️  "+sig+" arrived after upload "+id+" completed; the upload is complete")
	assert.Equal(t, 1, strings.Count(out, " arrived "), "said once: %s", out)
}

// syncOut runs `cargoship sync SRC s3://bucket/prefix ARGS...` in-process, and
// returns what it wrote and its error.
func syncOut(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// TestUpload_ASignalAfterTheRunStillRecordsItsCost pins #2710 for upload.
// The run's signal handler was released as the run ended, so a SIGINT or
// SIGTERM after the final manifest was written, before the cost was
// recorded, ended the process, and the upload's cost was never recorded:
// the budget erred low until a `budget reconcile`. The handler is held
// through the record, so the cost is recorded, once and whole, and the
// signal is said to have come after the upload completed, which exits 0, as
// one that lands as the run ends does (#2038). A resume after books
// nothing more.
func TestUpload_ASignalAfterTheRunStillRecordsItsCost(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"direct", nil},
		{"chunked", []string{"--direct-upload=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			killed, off := signalAfterRun(t, syscall.SIGTERM)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("signal-cost-upload-2710-%d", time.Now().UnixNano())
			out, err := e.upload(t, src, prefix, append([]string{"--project", "p"}, tc.args...)...)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1, out)
			id := ms[0].UploadID
			requireLateSignalSaid(t, killed, err, out, "SIGTERM", id)
			e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))

			// A resume of the completed upload books it no more.
			off()
			out, err = e.upload(t, src, prefix, append([]string{"--project", "p", "--resume"}, tc.args...)...)
			t.Logf("upload --resume: %v\n%s", err, out)
			out, err = runResumeCmd(t, id)
			t.Logf("cargoship resume: %v\n%s", err, out)
			e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))
		})
	}
}

// TestSync_ASignalAfterTheRunStillRecordsItsCost pins #2710 for sync, as
// for upload: a signal after the version's manifest was written, before its
// cost was recorded, ended the process, and the version's cost went
// unrecorded. It is recorded, once and whole, and the next cycle books
// only its own.
func TestSync_ASignalAfterTheRunStillRecordsItsCost(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	killed, off := signalAfterRun(t, syscall.SIGINT)
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("signal-cost-sync-2710-%d", time.Now().UnixNano())
	out, err := syncOut(t, e, src, prefix, "--project", "p")
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1, out)
	v1 := ids[0]
	requireLateSignalSaid(t, killed, err, out, "SIGINT", v1)
	e.assertRecordedOnce(t, prefix, v1, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))

	off()
	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-time.Hour))
	out, err = syncOut(t, e, src, prefix, "--project", "p")
	require.NoError(t, err, out)
	ids = syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 2)
	e.assertRecordedOnce(t, prefix, v1, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))
	for _, id := range ids {
		if id != v1 {
			assert.Len(t, ledgerEntriesOf(t, id), 1, "the next cycle books its own version, once")
		}
	}
}

// TestSync_ASignalAfterARefusedVersionStillRecordsWhatItLeaves pins #2710
// for the record a refused version gives what it leaves (#2039): it is made
// after the run, as the delete of what the version stored is, and a signal
// there ended the process before either. The handler is held through it, so
// the delete runs, what it leaves is recorded, and the run's own failure is
// reported, with the signal said once, as one that lands as a run fails on
// its own is (#2038).
func TestSync_ASignalAfterARefusedVersionStillRecordsWhatItLeaves(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	prefix := fmt.Sprintf("signal-cost-refused-2710-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2710 a\n", "b.txt": "cargoship-test 2710 b\n"})
	v1, parent := twoVersionSync(t, e, src, prefix)

	// A dataset prune compacts the parent while the sync stores its chunks.
	race := newParentRace(t, e, firstDataWrite(prefix, v1, parent), parentChanges[2].act(t, e, prefix, parent))
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	touchFile(t, src, "b.txt", "cargoship-test 2710 b, version three\n", time.Now().Add(-30*time.Minute))
	killed, _ := signalAfterRun(t, syscall.SIGINT)
	out, err := syncOut(t, e, src, prefix, "--project", "p")
	require.True(t, race.fired, "the sync never stored a data object")
	require.NoError(t, race.actErr)
	require.False(t, killed(), "SIGINT landed after the handler was released, which ends the process before what the "+
		"refused version left is recorded: %s", out)
	require.Error(t, err, "the parent check refuses the version")
	assert.Equal(t, ExitError, ExitCode(err), "the run's own failure, not an interruption: %v", err)
	assert.False(t, errors.As(err, new(*InterruptedError)), "%v", err)
	require.Positive(t, denied.Load(), "the sync deletes what it stored")

	id, left := e.refusedCycleObjects(t, prefix, v1, parent)
	require.NotEmpty(t, left)
	assert.Contains(t, out, "⚠️  SIGINT arrived as upload "+id+" failed on its own; its error is reported, not an interruption")
	assert.Equal(t, 1, strings.Count(out, " arrived "), "said once: %s", out)
	var want, raw, objects int64
	for _, k := range left {
		head, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, herr)
		want += aws.ToInt64(head.ContentLength)
	}
	for _, en := range ledgerEntriesOf(t, id) {
		raw += en.RawBytes
		objects += en.Objects
		assert.Equal(t, "p", en.Project)
		assert.Equal(t, cost.UploadLocation(e.bucket, prefix), en.Location)
	}
	assert.Equal(t, want, raw, "the ledger counts the bytes left")
	assert.Equal(t, int64(len(left)), objects, "and the objects")
}

// TestResume_ASignalAfterTheRunStillRecordsTheWholeUpload pins #2710 for
// `cargoship resume`, which records the whole upload it completes (#1438)
// after its run, as upload does. A signal between them ended the process,
// and the upload's cost was never recorded. It is, whole, and a resume
// after books nothing more.
func TestResume_ASignalAfterTheRunStillRecordsTheWholeUpload(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("signal-cost-resume-2710-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261222-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "resproj")
	runBudgetCmd(t, "set", "resproj", "--volume", "1")

	killed, off := signalAfterRun(t, syscall.SIGTERM)
	out, err := runResumeCmd(t, id)
	requireLateSignalSaid(t, killed, err, out, "SIGTERM", id)
	e.assertRecordedWhole(t, prefix, id, "resproj")

	off()
	out, err = runResumeCmd(t, id)
	t.Logf("cargoship resume again: %v\n%s", err, out)
	e.assertRecordedWhole(t, prefix, id, "resproj")
	assert.Len(t, ledgerEntriesOf(t, id), 1, "the upload is booked once")
}

// TestMigrate_ASignalAfterTheRunStillRecordsItsCost pins #2710 for migrate,
// which records what it stored after its run, as upload does.
func TestMigrate_ASignalAfterTheRunStillRecordsItsCost(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "migproj", "--volume", "1")
	key := fmt.Sprintf("legacy/signal-cost-2710-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, key, migrateSource("proj"))
	prefix := fmt.Sprintf("signal-cost-migrate-2710-%d", time.Now().UnixNano())

	killed, _ := signalAfterRun(t, syscall.SIGINT)
	out, err := e.runMigrate(t, key, prefix, "--project", "migproj")
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1, out)
	requireLateSignalSaid(t, killed, err, out, "SIGINT", ms[0].UploadID)
	want := 2 * float64(len("cargoship-test proj ")+64<<10) / (1 << 30)
	assert.InDelta(t, want, recordedVolumeGB(t, "migproj"), 1e-9, "the migration is recorded, whole")
	assert.Len(t, ledgerEntriesOf(t, ms[0].UploadID), 1, "once")
}
