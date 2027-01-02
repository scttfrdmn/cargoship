//go:build integration

package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// interruptedFleetCycle stores a source as two versions with a ghostship
// cycle that records in a budget store, and interrupts a third cycle once it
// stored a chunk and saved its resume state. It returns the cycle's params,
// the second version and the interrupted cycle's upload ID, whose state is
// what a cycle refused once it stored something leaves (#2055).
func interruptedFleetCycle(t *testing.T, e *uploadEmulator) (p syncRunParams, parent, id string) {
	t.Helper()
	ctx := context.Background()
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w1", "--volume", "1")
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	src := interruptedSource(t)
	p = fleetCycleParams(t, e, src, e.s3)
	p.projectID, p.costMgr = "w1", mgr
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent = res.Result.UploadID
	rewriteVersion(t, src, "v3")
	id = e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		_, err := runOneSync(ctx, held)
		return err
	})
	return p, parent, id
}

// compacted is the parent check's refusal of a cycle whose parent a dataset
// prune compacted (parentChanges[2], done here) while it ran.
func compacted(t *testing.T, e *uploadEmulator, prefix, parent string) *parentChangedError {
	t.Helper()
	require.NoError(t, parentChanges[2].act(t, e, prefix, parent)())
	return &parentChangedError{uploadID: parent, what: "was rewritten (as a dataset prune compacts a version)"}
}

// unchecked is the parent check's refusal of a cycle whose listing of the
// parent failed, as it does on a 503 SlowDown (syncParent.verify): the
// parent is unchanged. The error is S3's, from a listing a server answers
// with 503.
func unchecked(t *testing.T, parent string) *parentChangedError {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>SlowDown</Code><Message>cargoship-test 2060 slow down</Message></Error>`)
	}))
	t.Cleanup(srv.Close)
	c := s3.New(s3.Options{Region: testRegion, BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	_, err := c.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("b"),
		Prefix: aws.String("p/uploads/" + parent + "/")})
	require.Error(t, err)
	return &parentChangedError{uploadID: parent, what: "couldn't be checked", err: err}
}

// refuseCycle is the end of the cycle id when its check refuses the version
// with changed (cycleFailure).
func refuseCycle(t *testing.T, p syncRunParams, id string, changed *parentChangedError) error {
	t.Helper()
	err := refusedCycleVersion(context.Background(), p, id, time.Time{}, []error{changed})
	require.Error(t, err)
	t.Log(err)
	return err
}

// TestResume_ARefusedCyclesStateIsRefusedUpFront pins #2055. A cycle whose
// check refused its version records what it stored in the budget ledger
// (#2039) and keeps its resume state. A resume of a state with no snapshot of
// the version it builds on, as a cycle that couldn't save one leaves (#1848),
// couldn't see that version change: it completed the upload on it as it is
// now and recorded it whole, beside the leftovers' entry, which `budget
// reconcile` doesn't correct. The refusal marks the state now, and a resume
// refuses it before it writes anything, as it refuses one whose snapshot
// shows the change, saying why.
//
// #2060 review round 1 (Low 1): a cycle whose check couldn't run, as when
// the parent's listing fails with a 503, is marked too, since a resume of it
// would count what it stored twice as well, with a snapshot or without. Its
// resume was refused as if the version had changed. It is refused for what
// the check found now: the version couldn't be checked, nothing showed it
// changed.
func TestResume_ARefusedCyclesStateIsRefusedUpFront(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot bool
		checks   bool // the check ran, and found the parent compacted
		says     func(id, parent string) string
	}{
		{"without a snapshot of the version it builds on", false, true, changedSays},
		{"with a snapshot of the version it builds on", true, true, changedSays},
		{"its check couldn't run, without a snapshot", false, false, uncheckedSays},
		{"its check couldn't run, with a snapshot", true, false, uncheckedSays},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, parent, id := interruptedFleetCycle(t, e)
			changed := unchecked(t, parent)
			if tc.checks {
				changed = compacted(t, e, p.prefix, parent)
			}
			assert.NotContains(t, refuseCycle(t, p, id, changed).Error(), "couldn't be marked refused")
			if !tc.snapshot {
				require.NoError(t, resume.DeleteParentSnapshotNoting(id, io.Discard))
			}
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.Equal(t, tc.snapshot, snap != nil)
			left := ledgerEntriesOf(t, id)
			require.Len(t, left, 1, "the refusal records what the cycle stored")

			out, err := runResumeCmd(t, id)
			t.Log(out)
			require.Error(t, err, "a resume of a refused cycle's state must be refused")
			t.Log(err)
			assert.ErrorContains(t, err, tc.says(id, parent))
			assert.ErrorContains(t, err, ". Let the `cargoship ghostship run` agent run its next cycle: ")
			assert.ErrorContains(t, err, ". Upload "+id+" can't be resumed. Nothing was written, and its local resume "+
				"state is kept")
			assert.NotContains(t, versionsUnder(t, e, p.prefix), id, "no version is recorded")
			assert.True(t, resume.StateExists(id))
			assert.Equal(t, left, ledgerEntriesOf(t, id), "the ledger keeps the leftovers' one entry")
		})
	}
}

// changedSays is the refusal of a resume of upload id, whose run's check
// found parent compacted.
func changedSays(id, parent string) string {
	return "the version upload " + id + " builds on (upload " + parent + ") was rewritten (as a dataset prune compacts " +
		"a version) while a run of it stored its objects, so the check just before its manifest was written refused " +
		"the version, and it can't be recorded"
}

// uncheckedSays is the refusal of a resume of upload id, whose run's check
// of parent couldn't run (#2060 review round 1).
func uncheckedSays(id, parent string) string {
	return "the version upload " + id + " builds on (upload " + parent + ") couldn't be checked just before a run of " +
		"it would have written its manifest ("
}

// TestResume_ACheckThatCouldntRunSaysSo is the rest of #2060 review round 1
// (Low 1): the refusal names S3's error, and says nothing showed a change.
func TestResume_ACheckThatCouldntRunSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	p, parent, id := interruptedFleetCycle(t, e)
	_ = refuseCycle(t, p, id, unchecked(t, parent))
	_, err := runResumeCmd(t, id)
	require.Error(t, err)
	assert.ErrorContains(t, err, "StatusCode: 503")
	assert.ErrorContains(t, err, "cargoship-test 2060 slow down")
	assert.ErrorContains(t, err, "), so that run recorded no version, though nothing showed the version changed. What "+
		"the run stored is left, and counted when a budget records it, so completing the upload would count it a "+
		"second time, and it can't be recorded. ")
	assert.NotContains(t, err.Error(), "while a run of it stored its objects")
}

// TestResume_ARefusedSyncResumeWhoseDeleteFailedIsRefusedUpFront pins #2060
// review round 1 (Low 2). A resume of a `cargoship sync` whose version is
// refused, because its parent changed while it ran, deletes what the upload
// stored. When that delete failed, it kept the state, counted what it left
// (#2050 review round 2), and marked nothing: a later resume with no
// snapshot of the version it builds on completed the upload, and the
// budget counted what the first left twice. That state is marked now, and a
// later resume is refused up front, with the sync's way on.
func TestResume_ARefusedSyncResumeWhoseDeleteFailedIsRefusedUpFront(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", "1")
	prefix, parent, id := syncCycles1773[0].run(t, e, 0)
	var known []string
	for _, v := range deletionTestVersions(t, e, prefix) {
		known = append(known, v.UploadID)
	}
	require.Contains(t, known, parent)

	// A dataset prune compacts the parent while the resume stores its chunks,
	// and S3 refuses the deletes.
	race := newParentRace(t, e, firstDataWrite(prefix, known...), parentChanges[2].act(t, e, prefix, parent))
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	_, err := runResumeCmd(t, id)
	require.True(t, race.fired, "the resume never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the check refuses the version")
	t.Log(err)
	require.Positive(t, denied.Load(), "the resume deletes what the upload stored")
	assert.NotContains(t, err.Error(), "couldn't be marked refused")
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	assert.Equal(t, parent, st.RefusedParent, "the kept state is marked refused")
	left := ledgerEntriesOf(t, id)
	require.Len(t, left, 1, "the refusal records what the resume left")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache() // the first resume's client is cached, through the proxy
	require.NoError(t, resume.DeleteParentSnapshotNoting(id, io.Discard))
	out, err := runResumeCmd(t, id)
	t.Log(out)
	require.Error(t, err, "a resume of the refused state must be refused")
	t.Log(err)
	assert.ErrorContains(t, err, changedSays(id, parent)+". Run the same `cargoship sync` again: ")
	assert.NotContains(t, err.Error(), "ghostship")
	assert.ErrorContains(t, err, ". Upload "+id+" can't be resumed. Nothing was written, and its local resume "+
		"state is kept")
	assert.NotContains(t, versionsUnder(t, e, prefix), id, "no version is recorded")
	assert.True(t, resume.StateExists(id))
	assert.Equal(t, left, ledgerEntriesOf(t, id), "the ledger keeps the leftovers' one entry")
}

// TestUpload_ARefusedStateIsNotOfferedForResume pins #2060 review round 2.
// The way on a refused upload's state is `cargoship upload --incremental`
// again. That run found the marked state and offered it: in a terminal with
// "Resume this upload? [Y/n]", where Enter resumed it into the same refusal,
// and without one with a note to pass --resume, which is refused too. It
// isn't offered now. The run starts a new upload on the version it is given,
// and leaves the marked state, which `cargoship resume clean` removes.
func TestUpload_ARefusedStateIsNotOfferedForResume(t *testing.T) {
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "refused-prompt-2060")
	st, err := resume.LoadState(u.id)
	require.NoError(t, err)
	require.True(t, resume.ShouldPromptForResume(st), "the interrupted upload is offered before it is marked")
	require.NoError(t, resume.MarkRefused(u.id, u.parent, "was rewritten (as a dataset prune compacts a version)", ""))

	prev := e.prevManifestFile(t, u.prefix, u.parent)
	var out string
	stdout := captureStdout(t, func() {
		out, err = e.upload(t, u.src, u.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	})
	t.Log(out)
	t.Log(stdout)
	require.NoError(t, err)
	assert.NotContains(t, stdout, "Detected interrupted upload", "the marked state isn't offered")
	assert.NotContains(t, stdout, "Use --resume to continue the interrupted upload")
	assert.NotContains(t, stdout, "Resuming upload")
	id := e.newUploadID(t, u.prefix, u.root, u.parent, u.id)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, u.prefix, id)
	require.NoError(t, err, "a new upload, with its own ID, records the version")
	assert.Equal(t, u.parent, m.PreviousManifestID)
	kept, err := resume.LoadState(u.id)
	require.NoError(t, err, "the marked state is left")
	assert.Equal(t, u.parent, kept.RefusedParent)
}
