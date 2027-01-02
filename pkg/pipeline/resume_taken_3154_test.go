package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestManifestWriteFailed_TakenInAResume pins #3154 in unit: a final
// manifest's write that found another manifest at its key said "upload ID …
// was taken by another upload while this one ran", and on stderr that the
// uploaded chunks can't be restored. A resume's ID is its upload's own, so
// that is wrong of a resume. Review round 2: nor does a resume judge the
// manifest it found. It says one was stored at the upload's key, by
// whichever writer, that it is kept and this run deletes nothing, what the
// run sent, and verify --deep before a resume records the upload as
// complete. It reads nothing to say so. A fresh upload's is another
// upload's, as before (#1436). Either way the run failed and its objects
// are left in place.
func TestManifestWriteFailed_TakenInAResume(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	stored := "a final manifest was stored at upload u's key while this resume ran: an earlier run's write that S3 " +
		"stored late, another run of this upload, or another writer. It is kept, and this run deletes nothing. This " +
		"run sent no PUT of a data object. Check it with `cargoship verify --deep s3://b/uploads/u`. If that passes, " +
		"`cargoship resume u` records the upload as complete. If it fails, and names a read that was refused " +
		"(AccessDenied, a KMS denial, throttling) or a missing flag, fix that and run it again. If it still fails, or " +
		"fails any other way, the upload isn't proved: store the source as a new upload with `cargoship upload '' " +
		"s3://b --force-restart`. Once that upload verifies, `cargoship resume clean u` removes this one's local state: "
	saveState3154(t, "u")
	for _, c := range []struct {
		name         string
		resumeMode   bool
		resumeID     string
		want, stderr string
	}{
		{"a fresh upload", false, "", "upload ID u was taken by another upload while this one ran",
			"Error: the final manifest wasn't written, so the uploaded chunks can't be restored"},
		{"a resume", true, "u", stored, "Error: this resume's final manifest wasn't written, as a final manifest was " +
			"stored at the upload's key while it ran"},
		{"a resume that starts over under the upload's ID", false, "u", stored,
			"Error: this resume's final manifest wasn't written, as a final manifest was stored at the upload's key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			getter := &manifestGetter{err: errors.New("cargoship-test 3154: not read")}
			p := &Pipeline{config: &PipelineConfig{S3Client: getter, S3Bucket: "b", UploadID: "u", Quiet: true,
				ResumeMode: c.resumeMode, ResumeUploadID: c.resumeID}}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = true
			stderr := captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

			assert.Zero(t, getter.gets, "the write's own check settled it, and nothing stored is read")
			assert.False(t, result.Success)
			assert.False(t, result.Interrupted)
			assert.True(t, p.uploadIDTaken, "the run's objects are left in place")
			require.Len(t, result.Errors, 1)
			assert.ErrorIs(t, result.Errors[0], manifest.ErrManifestExists)
			assert.ErrorContains(t, result.Errors[0], c.want)
			assert.Contains(t, stderr, c.stderr)
			var typed *ManifestStoredWhileResumingError
			assert.Equal(t, c.resumeID != "", errors.As(result.Errors[0], &typed), "a resume's error has its type")
			if c.resumeID != "" {
				for _, judged := range []string{"the upload is complete", "Run the resume again", "another upload",
					"the upload's own"} {
					assert.NotContains(t, result.Errors[0].Error(), judged)
				}
				assertAdvice3154(t, result.Errors[0].Error(), "")
			}
		})
	}
}

// saveState3154 saves a local resume state of upload id, removed once t
// ends.
func saveState3154(t *testing.T, id string) {
	t.Helper()
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", SourceDir: "/src",
		Settings: &resume.UploadSettings{}}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
}

// assertAdvice3154 asserts the #3154 review, round 6, rules of the advice
// in text, the error of a final manifest stored while a resume of cycle
// ran. A local state's `cargoship resume clean` comes only after the
// command that stores the source anew, once that verifies: a failed verify
// doesn't prove the upload bad, and the state may be the only one of an
// upload that is complete. Round 7: a new `cargoship upload` beside it has
// --force-restart. A ghostship cycle's names no `cargoship
// resume`. And the advice isn't sorted by what a failed verify reports,
// which reports a refused read as a missing object.
func assertAdvice3154(t *testing.T, text, cycle string) {
	t.Helper()
	if cycle == resume.CycleGhostship {
		assert.NotContains(t, text, "cargoship resume", "a ghostship cycle's agent goes on by itself: %s", text)
	}
	if clean := strings.Index(text, "`cargoship resume clean "); clean >= 0 {
		store := max(strings.Index(text, "`cargoship upload "), strings.Index(text, "`cargoship sync "))
		require.Positive(t, store, "a state is removed only for a new upload: %s", text)
		if assert.Greater(t, clean, store, "and only after it: %s", text) {
			assert.Contains(t, text[store:clean], " verifies, ", "once that verifies: %s", text)
		}
		// Round 7, 1: a new upload beside the state doesn't look for it, which
		// in a terminal asks to resume this upload.
		if upload, ok := strings.CutPrefix(text[store:], "`cargoship upload "); ok {
			command, _, _ := strings.Cut(upload, "`")
			assert.True(t, strings.HasSuffix(command, " --force-restart"), "a new upload beside the state: %s", text)
		}
	}
	check := strings.Index(text, "Check it with `cargoship verify --deep ")
	require.Positive(t, check, text)
	require.Contains(t, text[check:], " If it fails", text)
	advice := strings.ReplaceAll(text[check:], "a missing flag", "")
	for _, keyed := range []string{"corrupt", "missing", "invalid", "reports"} {
		assert.NotContains(t, advice, keyed, "a failed verify isn't sorted by what it reports: %s", text)
	}
}

// TestStoredWhileResuming pins what the #3154 review, round 2, has the error
// say of what a resume sent: the count, the bytes its own records know, how
// many it doesn't know the size of, said as unknown, not as 0 bytes, and the
// root their keys are under.
//
// Round 3, 3: those of unknown size are among the count, so it says "K of
// them", not "plus K", which read as more. Round 4, 1: both commands it
// names repeat the trust flags the run was given, from the run's own config
// (PipelineConfig.TrustFlags): without them, verify --deep refuses a chain
// the run trusted, which reads as the files not restoring. Round 5, 2: what
// it names to run is by the local state the host has as it is built. With
// none, it names no `cargoship resume`, which would find none. With one, it
// names the resume that reads it, and round 6: the `resume clean` that
// removes it once a new upload verifies, never before.
func TestStoredWhileResuming(t *testing.T) {
	const refused = "If it fails, and names a read that was refused (AccessDenied, a KMS denial, throttling) or a " +
		"missing flag, fix that and run it again. If it still fails, or fails any other way, the upload isn't proved: "
	const verify = " Those the stored manifest doesn't name stay billed. Check it with `cargoship verify --deep " +
		"s3://b/p/uploads/u`. If that passes, the upload is complete as stored, and nothing more needs running. " +
		refused + "store the source as a new upload with `cargoship upload /src s3://b/p`: "
	for _, tc := range []struct {
		name     string
		uploaded []string
		sent     string
		unknown  int
		bytes    int64
	}{
		{name: "some of unknown size",
			uploaded: []string{"uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-1/chunk-1.tar.zst",
				"uploads/u/shard-1/chunk-2.tar.zst"}, // the last, the run sent and records nothing of
			sent: "This run sent PUTs for 3 data object(s) under s3://b/p/uploads/u/, 1 of them of unknown size, and " +
				"21 bytes for the rest.", unknown: 1, bytes: 21},
		{name: "none of unknown size",
			uploaded: []string{"uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-1/chunk-1.tar.zst"},
			sent:     "This run sent PUTs for 2 data object(s) under s3://b/p/uploads/u/, 21 bytes.", bytes: 21},
		{name: "each of unknown size",
			uploaded: []string{"uploads/u/shard-1/chunk-2.tar.zst"},
			sent:     "This run sent PUTs for 1 data object(s) under s3://b/p/uploads/u/, each of unknown size.", unknown: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeMode: true,
				SourcePath: "/src"},
				finalManifest: &manifest.Manifest{Prefix: "p", Chunks: []manifest.ChunkEntry{
					{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", CompressedSize: 10},
					{ID: 1, S3Key: "uploads/u/shard-1/chunk-1.tar.zst", CompressedSize: 11}},
					Files: []manifest.FileEntry{{Path: "x", S3Key: "p/uploads/u/files/x", Size: 5, ObjectETag: "e", Mode: new(uint32(0o644))}}}}
			p.uploadedKeys = tc.uploaded
			err := p.storedWhileResuming("final manifest", manifest.ErrManifestExists)
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, err, &e)
			assert.Equal(t, len(tc.uploaded), e.Sent)
			assert.Equal(t, tc.bytes, e.Bytes)
			assert.Equal(t, tc.unknown, e.Unknown)
			assert.Equal(t, []string{"s3://b/p/uploads/u/"}, e.Roots)
			assert.ErrorIs(t, err, manifest.ErrManifestExists)
			assert.ErrorContains(t, err, "final manifest: a final manifest was stored at upload u's key while this "+
				"resume ran")
			assert.False(t, e.Local, "the host has no state of the upload")
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing. This host has no local resume "+
				"state of the upload. "+tc.sent+verify)
			assert.NotContains(t, err.Error(), "plus")
			assert.NotContains(t, err.Error(), "cargoship resume", "no resume reads a state the host doesn't have")
			assertAdvice3154(t, err.Error(), "")

			saveState3154(t, "u")
			p.config.TrustFlags = " --trust-plaintext-manifest --trust-manifest-key 'k 1'"
			err = p.storedWhileResuming("final manifest", manifest.ErrManifestExists)
			require.ErrorAs(t, err, &e)
			assert.True(t, e.Local, "the host has a state of the upload")
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing. "+tc.sent)
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep s3://b/p/uploads/u --trust-plaintext-"+
				"manifest --trust-manifest-key 'k 1'`. If that passes, `cargoship resume u --trust-plaintext-manifest "+
				"--trust-manifest-key 'k 1'` records the upload as complete. "+refused+"store the source as a new "+
				"upload with `cargoship upload /src s3://b/p --force-restart`. Once that upload verifies, `cargoship resume clean u` "+
				"removes this one's local state: ")
			assert.NotContains(t, err.Error(), "has no local resume state")
			assertAdvice3154(t, err.Error(), "")
		})
	}
}

// TestStoredWhileResuming_AFailedVerifyHasOneWayOn pins the #3154 review,
// round 6. Round 5 sorted a failed verify --deep by what it reports: files
// corrupted or missing, or the manifest invalid, led to `resume clean` and
// a new upload, and any other failure to fixing it and verifying again. A
// deep verify reports a read S3 or KMS refused, or a dropped stream, as a
// missing object, so a refused read led to deleting the only state of an
// upload that may be complete. And a manifest it can't load, or chunks it
// can't verify or that are archived, report none of those, so the advice
// looped. A failure now has one way on, with an end: fix a refused read or
// a missing flag it names, and if it still fails, store the source anew,
// and remove the state only once that verifies. 3: a ghostship cycle's
// names no `cargoship resume`, as the agent goes on, and no command stores
// its dataset anew (#3198).
func TestStoredWhileResuming_AFailedVerifyHasOneWayOn(t *testing.T) {
	const refused = "If it fails, and names a read that was refused (AccessDenied, a KMS denial, throttling) or a " +
		"missing flag, fix that and run it again. If it still fails, or fails any other way, the upload isn't proved: "
	const ghost = "the agent's later cycles may build on this version, so the files they leave unchanged may not " +
		"restore either, and no command yet stores the dataset afresh in a way the agent follows (#3198)"
	for _, tc := range []struct {
		name          string
		cycle         string
		local         bool
		passes, fails string
	}{
		{"an upload's, on a host with its state", "", true, "`cargoship resume u` records the upload as complete",
			"store the source as a new upload with `cargoship upload /src s3://b/p --force-restart`. Once that upload " +
				"verifies, `cargoship resume clean u` removes this one's local state"},
		{"an upload's, on a host with none", "", false,
			"the upload is complete as stored, and nothing more needs running",
			"store the source as a new upload with `cargoship upload /src s3://b/p`"},
		{"a sync's", resume.CycleSync, true, "`cargoship resume u` records the upload as complete",
			"store the source as a full version with `cargoship sync /src s3://b/p --force`. Once that version " +
				"verifies, `cargoship resume clean u` removes this one's local state"},
		{"a ghostship cycle's, with its state", resume.CycleGhostship, true,
			"nothing more needs running, and the agent goes on", ghost},
		{"a ghostship cycle's, with none", resume.CycleGhostship, false,
			"nothing more needs running, and the agent goes on", ghost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.local {
				saveState3154(t, "u")
			}
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
				ResumeMode: true, SourcePath: "/src", SyncCycle: tc.cycle}}
			text := p.storedWhileResuming("final manifest", manifest.ErrManifestExists).Error()
			assert.Contains(t, text, "Check it with `cargoship verify --deep s3://b/p/uploads/u`. If that passes, "+
				tc.passes+". "+refused+tc.fails+": "+manifest.ErrManifestExists.Error())
			assert.True(t, strings.HasSuffix(text, tc.fails+": "+manifest.ErrManifestExists.Error()), text)
			assert.Equal(t, 1, strings.Count(text, "If it fails"), "one way on from a failed verify: %s", text)
			assertAdvice3154(t, text, tc.cycle)
		})
	}
}

// TestStoredWhileResuming_AStateItCantTellOfIsThere pins the #3154 review,
// round 5, 2(b): whether the host has a local state of the upload is
// asked as the error is built, and only a read that finds none says it has
// none. One that fails any other way, here on a state directory it may
// not read, can't tell, which is taken as one: the error names the resume
// that reads it, and the clean that removes it once a new upload verifies.
// resume.StateExists is false on any error of its stat.
func TestStoredWhileResuming_AStateItCantTellOfIsThere(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory its owner can't read: unix, not as root")
	}
	saveState3154(t, "u")
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	require.False(t, resume.StateExists("u"), "the stat fails")

	p := &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
		ResumeMode: true, SourcePath: "/src"}}
	var e *ManifestStoredWhileResumingError
	require.ErrorAs(t, p.storedWhileResuming("final manifest", manifest.ErrManifestExists), &e)
	require.NoError(t, os.Chmod(dir, 0o700))
	assert.True(t, e.Local, "a state it can't tell of is taken as there")
	assert.Contains(t, e.Error(), "If that passes, `cargoship resume u` records the upload as complete.")
	assert.Contains(t, e.Error(), "store the source as a new upload with `cargoship upload /src s3://b/p "+
		"--force-restart`. Once that upload verifies, `cargoship resume clean u` removes this one's local state: ")
	assertAdvice3154(t, e.Error(), "")
	assert.True(t, resume.StateExists("u"), "and it is kept")
}

// TestStoredWhileResuming_TheCycleIsTheOneTheRunStartedWith pins the #3154
// review, rounds 7 to 9: the cycle the advice keys on is the run's
// (SyncCycle), or, for a run with none, the one the local state of this
// upload, of this source and destination, recorded as the run started
// (localUploadState, Pipeline.resumedCycle).
//
// Round 7: `upload --resume` of a sync's or a ghostship cycle's state runs
// with no SyncCycle, so the advice was an upload's. Round 8, 1: round 7 read
// the cycle from the state there as the error is built, which may be the
// new one the run saved over it, recording the run's "": a start-over, as
// a resume with no saved progress in S3 is (#1439), saves one. Round 8, 2:
// and an upload's "" a state recorded beat a sync run's cycle. Round 9: and
// a state's beat the run's, as a ghostship cycle's did a sync run's, and
// one of another source and destination gave its cycle to a run of this
// one, which no agent of that cycle watches.
func TestStoredWhileResuming_TheCycleIsTheOneTheRunStartedWith(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    *resume.UploadSettings // what the state saved before the run records; nil: no settings
		absent   bool                   // no state before the run
		other    bool                   // the state is of another source and destination (/a to s3://b/p1)
		over     bool                   // the run starts over under the ID (ResumeMode cleared), saving a new state
		gone     bool                   // the state is gone as the error is built
		run      string                 // the run's SyncCycle
		want     string
		wantHere bool // a state is there as the error is built
	}{
		{name: "a ghostship cycle's state, which the run's start-over saves over",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, over: true, want: resume.CycleGhostship,
			wantHere: true},
		{name: "a ghostship cycle's state, resumed by a run with no cycle",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, want: resume.CycleGhostship, wantHere: true},
		{name: "a ghostship cycle's state, gone as the error is built",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, gone: true, want: resume.CycleGhostship},
		{name: "a sync run, resuming a state that records no cycle", state: &resume.UploadSettings{},
			run: resume.CycleSync, want: resume.CycleSync, wantHere: true},
		{name: "a sync's state, resumed by upload --resume", state: &resume.UploadSettings{Cycle: resume.CycleSync, TrackDeletes: true},
			want: resume.CycleSync, wantHere: true},
		{name: "a state that records no settings", run: resume.CycleGhostship, want: resume.CycleGhostship,
			wantHere: true},
		{name: "no state", absent: true, run: resume.CycleSync, want: resume.CycleSync},
		{name: "an upload's state", state: &resume.UploadSettings{}, wantHere: true},
		{name: "a ghostship cycle's state, resumed by a sync run",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, run: resume.CycleSync, want: resume.CycleSync,
			wantHere: true},
		{name: "a ghostship cycle's state of another source and destination, resumed by a run with no cycle",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, other: true, wantHere: true},
		{name: "a ghostship cycle's state of another source and destination, resumed by a sync run",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, other: true, run: resume.CycleSync,
			want: resume.CycleSync, wantHere: true},
		{name: "a ghostship cycle's state of another source and destination, which the run's start-over saves over",
			state: &resume.UploadSettings{Cycle: resume.CycleGhostship, TrackDeletes: true}, other: true, over: true, wantHere: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.absent {
				saved := &resume.UploadState{UploadID: "u", Bucket: "b", Prefix: "p", SourceDir: "/src", Settings: tc.state}
				if tc.other {
					saved.Prefix, saved.SourceDir = "p1", "/a"
				}
				require.NoError(t, resume.SaveState(saved))
			}
			// #3170 review, round 3: as asked, as one that records no
			// settings is kept by a removal of it.
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked("u", io.Discard) })
			cfg := &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
				ResumeMode: !tc.over, SourcePath: "/src", SyncCycle: tc.run}
			p := &Pipeline{config: cfg}
			var st *resume.UploadState
			st, p.resumedCycle = localUploadState(cfg) // as NewPipeline does, before any save
			p.uploadState = st
			if tc.over {
				require.NoError(t, resume.SaveState(st), "as the run's savers save it")
			}
			if tc.gone {
				require.NoError(t, resume.DeleteStateNoting("u", resume.NotesTo(io.Discard)))
			}
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, p.storedWhileResuming("final manifest", manifest.ErrManifestExists), &e)
			assert.Equal(t, tc.want, e.Cycle)
			assert.Equal(t, tc.wantHere, e.Local)
			assert.Equal(t, p.remedy(tc.wantHere, tc.want), e.Remedy)
			text := e.Error()
			switch tc.want {
			case resume.CycleGhostship:
				assert.Contains(t, text, "If that passes, nothing more needs running, and the agent goes on.")
				assert.Contains(t, text, "(#3198)")
			case resume.CycleSync:
				assert.Contains(t, text, "store the source as a full version with `cargoship sync /src s3://b/p --force`")
			default:
				assert.Contains(t, text, "store the source as a new upload with `cargoship upload /src s3://b/p")
			}
			assertAdvice3154(t, text, tc.want)
		})
	}
}

// TestRemedy pins what the error of a final manifest stored while a resume
// ran says to do when verify --deep still fails (the #3154 review, rounds
// 4 to 6): store the source anew, with the command and the flags that keep
// its encryption, by what the run is: an upload's new `cargoship upload`,
// or a sync's `cargoship sync --force`, with the trust flags its chain
// takes. Round 6: a local state of the upload is removed by `cargoship
// resume clean` only once that verifies, not first: a failed verify doesn't
// prove the upload bad. Round 7, 1: and the new upload beside it has
// --force-restart, or in a terminal it asks to resume this one, which says
// it already completed. One with no state there needs none. Round 5, 4: a ghostship cycle's names no command,
// as its agent's next cycle builds on the version at the key (#3198).
func TestRemedy(t *testing.T) {
	const clean = ". Once that upload verifies, `cargoship resume clean u` removes this one's local state"
	const ghost = "the agent's later cycles may build on this version, so the files they leave unchanged may not " +
		"restore either, and no command yet stores the dataset afresh in a way the agent follows (#3198)"
	for _, tc := range []struct {
		name   string
		config PipelineConfig
		local  bool
		want   string
	}{
		{"an upload, on a host with no state", PipelineConfig{S3Prefix: "p"}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b/p`"},
		{"an upload's, with its state", PipelineConfig{S3Prefix: "p", TrustFlags: " --trust-plaintext-manifest"}, true,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b/p --force-restart`" + clean},
		{"an upload's, under a KMS key, with its state", PipelineConfig{S3Prefix: "p", KMSKeyID: "k 1",
			EncryptManifest: true}, true, "store the source as a new upload with `cargoship upload '/s r c' s3://b/p " +
			"--kms-key-id 'k 1' --encrypt-manifest --force-restart`" + clean},
		{"an upload under a KMS key, with an encrypted manifest",
			PipelineConfig{S3Prefix: "p", KMSKeyID: "k 1", EncryptManifest: true}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b/p --kms-key-id 'k 1' " +
				"--encrypt-manifest`"},
		{"an upload under the deprecated key field", PipelineConfig{S3SSEKMSKeyId: "k2"}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b --kms-key-id k2`"},
		{"a sync's", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleSync, KMSKeyID: "k2", EncryptManifest: true,
			TrustFlags: " --trust-manifest-key k1"}, true,
			"store the source as a full version with `cargoship sync '/s r c' s3://b/p --force --kms-key-id k2 " +
				"--encrypt-manifest --trust-manifest-key k1`. Once that version verifies, `cargoship resume clean u` " +
				"removes this one's local state"},
		{"a ghostship cycle's, with its state", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleGhostship,
			KMSKeyID: "k2"}, true, ghost},
		{"a ghostship cycle's, with none", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleGhostship}, false,
			ghost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.local {
				saveState3154(t, "u")
			}
			c := tc.config
			c.S3Bucket, c.UploadID, c.ResumeUploadID, c.SourcePath = "b", "u", "u", "/s r c"
			p := &Pipeline{config: &c}
			assert.Equal(t, tc.want, p.remedy(tc.local, c.SyncCycle))
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, p.storedWhileResuming("final manifest", manifest.ErrManifestExists), &e)
			assert.Equal(t, tc.want, e.Remedy)
			assert.Equal(t, tc.local, e.Local)
			assert.Contains(t, e.Error(), "If it still fails, or fails any other way, the upload isn't proved: "+
				tc.want+": ")
			assertAdvice3154(t, e.Error(), c.SyncCycle)
		})
	}
}

// TestManifestWriteFailed_StoredWhileResumingSaysItOnce pins the #3154
// review, round 4, 1: the pipeline printed the error of a final manifest
// stored while a resume ran, and its result carried it, with no trust
// flags, which the command that resumed added to the one it returned alone.
// stderr named the commands bare first. The error is built complete, with
// the run's own (PipelineConfig.TrustFlags), so its print is the error.
func TestManifestWriteFailed_StoredWhileResumingSaysItOnce(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	const flags = " --trust-plaintext-manifest --trust-manifest-key 'k 1'"
	saveState3154(t, "u")
	p := &Pipeline{config: &PipelineConfig{S3Client: &manifestGetter{}, S3Bucket: "b", UploadID: "u", Quiet: true,
		ResumeMode: true, ResumeUploadID: "u", TrustFlags: flags}}
	result := &Result{Success: true}
	sent := sentManifest
	sent.Taken = true
	stderr := captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

	require.Len(t, result.Errors, 1)
	said := result.Errors[0].Error()
	assert.Contains(t, stderr, said, "the print is the error")
	for _, text := range []string{stderr, said} {
		for _, command := range []string{"cargoship verify --deep s3://b/uploads/u", "cargoship resume u"} {
			assert.Positive(t, strings.Count(text, command), command)
			assert.Equal(t, strings.Count(text, command), strings.Count(text, command+flags),
				"%s is named with the trust flags each time: %s", command, text)
		}
	}
}

// TestManifestWriteFailed_StoredWhileResumingDeletesNoState pins the #3154
// review, round 5, 1. Round 4 removed, by the upload's ID, the local state
// of a resume whose final manifest's write found one stored at the key, on
// a host it judged had none before the run: whatever state sat there, by
// a stat that is false on any error. The run deletes no local state: what
// its savers left stays, and what the error names to run is by that state.
func TestManifestWriteFailed_StoredWhileResumingDeletesNoState(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	for _, tc := range []struct {
		name  string
		saved bool
		says  string
	}{
		{"a state is there", true, "If that passes, `cargoship resume "},
		{"none is there", false, "This host has no local resume state of the upload."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3154-%t", tc.saved)
			st := &resume.UploadState{UploadID: id, Bucket: "b", SourceDir: "/src"}
			if tc.saved {
				saveState3154(t, id) // as the run's savers save it
			}
			p := &Pipeline{config: &PipelineConfig{S3Client: &manifestGetter{}, S3Bucket: "b", UploadID: id, Quiet: true,
				ResumeMode: true, ResumeUploadID: id, EnableLocalState: true, UseRealS3: true},
				uploadState: st, progress: &ProgressTracker{}}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = true
			_ = captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

			require.Len(t, result.Errors, 1)
			assert.ErrorContains(t, result.Errors[0], tc.says)
			assert.Equal(t, tc.saved, resume.StateExists(id), "the state is as the run's savers left it")
			assert.False(t, result.ResumeStateRemoved, "and no state is said to be removed")
		})
	}
}
