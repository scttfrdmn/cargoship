package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
		"run sent no PUT of a data object. Check it with `cargoship verify --deep s3://b/uploads/u`: if that passes, " +
		"`cargoship resume u` records the upload as complete; if it fails, the files it names won't restore from this " +
		"upload"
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
				ResumeMode: c.resumeMode, ResumeUploadID: c.resumeID}, stateBefore: true}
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
			}
		})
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
// the run trusted, which reads as the files not restoring. Round 4, 2: with
// no local state of the upload on the host before the run, it names no
// `cargoship resume`, which would find none, and with one, the resume that
// reads it. Either way, a verify that fails is followed by a new upload of
// the source (remedy).
func TestStoredWhileResuming(t *testing.T) {
	const verify = " Those the stored manifest doesn't name stay billed. Check it with `cargoship verify --deep " +
		"s3://b/p/uploads/u`: if that passes, the upload is complete as stored, and nothing more needs running; if it " +
		"fails, the files it names won't restore from this upload, so store the source as a new upload with " +
		"`cargoship upload /src s3://b/p`: "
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
					Files: []manifest.FileEntry{{Path: "x", S3Key: "p/uploads/u/files/x", Size: 5}}}}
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
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing in S3. This host had no local "+
				"resume state of the upload, and the run leaves none. "+tc.sent+verify)
			assert.NotContains(t, err.Error(), "plus")
			assert.NotContains(t, err.Error(), "cargoship resume", "no resume reads a state the host doesn't have")

			p.config.TrustFlags = " --trust-plaintext-manifest --trust-manifest-key 'k 1'"
			p.stateBefore = true
			err = p.storedWhileResuming("final manifest", manifest.ErrManifestExists)
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing. "+tc.sent)
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep s3://b/p/uploads/u --trust-plaintext-"+
				"manifest --trust-manifest-key 'k 1'`: if that passes, `cargoship resume u --trust-plaintext-manifest "+
				"--trust-manifest-key 'k 1'` records the upload as complete; if it fails, the files it names won't "+
				"restore from this upload, so remove its local resume state with `cargoship resume clean u`, and store "+
				"the source as a new upload with `cargoship upload /src s3://b/p`: ")
			assert.NotContains(t, err.Error(), "leaves none")
		})
	}
}

// TestRemedy pins what the error of a final manifest stored while a
// resume ran says to do when verify --deep fails (the #3154 review, round
// 4, 2): store the source anew, with the command and the flags that keep
// its encryption, by what the run is: an upload's new `cargoship upload`, a
// sync's `cargoship sync --force`, with the trust flags its chain takes, or
// a ghostship cycle's next. A local state of the upload the run kept goes
// first, by `cargoship resume clean`: a run that found it would resume the
// upload, and say it already completed.
func TestRemedy(t *testing.T) {
	const clean = "remove its local resume state with `cargoship resume clean u`, and "
	for _, tc := range []struct {
		name   string
		config PipelineConfig
		state  bool
		want   string
	}{
		{"an upload, on a host with no state", PipelineConfig{S3Prefix: "p"}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b/p`"},
		{"an upload's, kept", PipelineConfig{S3Prefix: "p", TrustFlags: " --trust-plaintext-manifest"}, true,
			clean + "store the source as a new upload with `cargoship upload '/s r c' s3://b/p`"},
		{"an upload under a KMS key, with an encrypted manifest",
			PipelineConfig{S3Prefix: "p", KMSKeyID: "k 1", EncryptManifest: true}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b/p --kms-key-id 'k 1' " +
				"--encrypt-manifest`"},
		{"an upload under the deprecated key field", PipelineConfig{S3SSEKMSKeyId: "k2"}, false,
			"store the source as a new upload with `cargoship upload '/s r c' s3://b --kms-key-id k2`"},
		{"a sync's", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleSync, KMSKeyID: "k2", EncryptManifest: true,
			TrustFlags: " --trust-manifest-key k1"}, true,
			clean + "store the source as a full version with `cargoship sync '/s r c' s3://b/p --force " +
				"--kms-key-id k2 --encrypt-manifest --trust-manifest-key k1`"},
		{"a ghostship cycle's", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleGhostship, KMSKeyID: "k2"}, true,
			clean + "the agent's next cycle starts afresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.config
			c.S3Bucket, c.UploadID, c.ResumeUploadID, c.SourcePath = "b", "u", "u", "/s r c"
			p := &Pipeline{config: &c, stateBefore: tc.state}
			assert.Equal(t, tc.want, p.remedy())
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, p.storedWhileResuming("final manifest", manifest.ErrManifestExists), &e)
			assert.Equal(t, tc.want, e.Remedy)
			assert.Equal(t, tc.state, e.Local)
			assert.Contains(t, e.Error(), "won't restore from this upload, so "+tc.want+": ")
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
	p := &Pipeline{config: &PipelineConfig{S3Client: &manifestGetter{}, S3Bucket: "b", UploadID: "u", Quiet: true,
		ResumeMode: true, ResumeUploadID: "u", TrustFlags: flags}, stateBefore: true}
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

// TestManifestWriteFailed_StoredWhileResumingLeavesTheStateAsFound pins the
// #3154 review, round 4, 2. Round 3 saved the local state of a resume whose
// final manifest's write found one stored at the upload's key, on a host
// that had none, for the `cargoship resume` its error named. An `upload
// --resume` that found that state said the upload "already completed", even
// once verify --deep failed. The run leaves the state as it found it: one
// that was here is kept, and on a host that had none, the one its savers
// saved is removed, as a fresh run's cleanup removes its own
// (Result.ResumeStateRemoved).
func TestManifestWriteFailed_StoredWhileResumingLeavesTheStateAsFound(t *testing.T) {
	exists := fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists,
		responseError(http.StatusPreconditionFailed, "PreconditionFailed"))
	for _, tc := range []struct {
		name   string
		before bool
		says   string
	}{
		{"a state was here", true, "if that passes, `cargoship resume "},
		{"none was here", false, "This host had no local resume state of the upload, and the run leaves none."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3154-%t", tc.before)
			st := &resume.UploadState{UploadID: id, Bucket: "b", SourceDir: "/src"}
			require.NoError(t, resume.SaveState(st), "the state the run's savers saved")
			t.Cleanup(func() { _ = resume.DeleteState(id) })
			p := &Pipeline{config: &PipelineConfig{S3Client: &manifestGetter{}, S3Bucket: "b", UploadID: id, Quiet: true,
				ResumeMode: true, ResumeUploadID: id, EnableLocalState: true, UseRealS3: true},
				uploadState: st, stateBefore: tc.before, progress: &ProgressTracker{}}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = true
			_ = captureStderr(t, func() { p.manifestWriteFailed(context.Background(), result, &sent, false, exists) })

			require.Len(t, result.Errors, 1)
			assert.ErrorContains(t, result.Errors[0], tc.says)
			assert.Equal(t, tc.before, resume.StateExists(id), "the state is as the run found it")
			assert.Equal(t, !tc.before, result.ResumeStateRemoved, "and a state the run removed is said so")
		})
	}
}
