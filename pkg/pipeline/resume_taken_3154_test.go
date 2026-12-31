package pipeline

import (
	"context"
	"errors"
	"fmt"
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
		"`cargoship resume u` records the upload as complete. If it reports chunks or files corrupted or missing, or " +
		"the manifest invalid, the files won't restore from this upload"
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
			}
		})
	}
}

// saveState3154 saves a local resume state of upload id, removed once t
// ends.
func saveState3154(t *testing.T, id string) {
	t.Helper()
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", SourceDir: "/src"}))
	t.Cleanup(func() { _ = resume.DeleteState(id) })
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
// names the resume that reads it, and the `resume clean` that removes it
// before a new upload.
func TestStoredWhileResuming(t *testing.T) {
	const verify = " Those the stored manifest doesn't name stay billed. Check it with `cargoship verify --deep " +
		"s3://b/p/uploads/u`. If that passes, the upload is complete as stored, and nothing more needs running. If it " +
		"reports chunks or files corrupted or missing, or the manifest invalid, the files won't restore from this " +
		"upload: store the source as a new upload with `cargoship upload /src s3://b/p`. If it fails any other way, "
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
			assert.False(t, e.Local, "the host has no state of the upload")
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing. This host has no local resume "+
				"state of the upload. "+tc.sent+verify)
			assert.NotContains(t, err.Error(), "plus")
			assert.NotContains(t, err.Error(), "cargoship resume", "no resume reads a state the host doesn't have")

			saveState3154(t, "u")
			p.config.TrustFlags = " --trust-plaintext-manifest --trust-manifest-key 'k 1'"
			err = p.storedWhileResuming("final manifest", manifest.ErrManifestExists)
			require.ErrorAs(t, err, &e)
			assert.True(t, e.Local, "the host has a state of the upload")
			assert.ErrorContains(t, err, "It is kept, and this run deletes nothing. "+tc.sent)
			assert.ErrorContains(t, err, "Check it with `cargoship verify --deep s3://b/p/uploads/u --trust-plaintext-"+
				"manifest --trust-manifest-key 'k 1'`. If that passes, `cargoship resume u --trust-plaintext-manifest "+
				"--trust-manifest-key 'k 1'` records the upload as complete. If it reports chunks or files corrupted or "+
				"missing, or the manifest invalid, the files won't restore from this upload: remove its local resume "+
				"state with `cargoship resume clean u`, and store the source as a new upload with `cargoship upload "+
				"/src s3://b/p`. If it fails any other way, ")
			assert.NotContains(t, err.Error(), "has no local resume state")
		})
	}
}

// TestStoredWhileResuming_AVerifyThatJudgesNoFile pins the #3154 review,
// round 5, 3. verify --deep fails, too, when S3 or KMS refuses a read, a
// request is throttled, or it needs a trust flag, and those judge no file.
// The error said that if it fails, the files won't restore, and named the
// clean and the new upload. Only a verify that reports chunks or files
// corrupted or missing, or the manifest invalid, is followed by them; any
// other failure is to fix and verify again.
func TestStoredWhileResuming_AVerifyThatJudgesNoFile(t *testing.T) {
	const otherwise = "If it fails any other way, as when S3 or KMS refuses a read, a request is throttled, or a " +
		"trust flag is missing, fix that and run the verify again: "
	for _, tc := range []struct {
		name  string
		cycle string
		local bool
	}{
		{"an upload's, on a host with its state", "", true},
		{"an upload's, on a host with none", "", false},
		{"a sync's", resume.CycleSync, true},
		{"a ghostship cycle's", resume.CycleGhostship, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.local {
				saveState3154(t, "u")
			}
			p := &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
				ResumeMode: true, SourcePath: "/src", SyncCycle: tc.cycle}}
			text := p.storedWhileResuming("final manifest", manifest.ErrManifestExists).Error()
			reports := strings.Index(text, "If it reports chunks or files corrupted or missing, or the manifest invalid, ")
			other := strings.Index(text, otherwise)
			require.Positive(t, reports, text)
			require.Greater(t, other, reports, "%s", text)
			assert.True(t, strings.HasSuffix(text, otherwise+manifest.ErrManifestExists.Error()), text)
			for _, remedy := range []string{"resume clean", "cargoship upload", "cargoship sync", "won't restore",
				"unrestorable"} {
				assert.NotContains(t, text[other:], remedy, "a verify that judges no file is followed by no remedy")
			}
		})
	}
}

// TestStoredWhileResuming_AStateItCantTellOfIsThere pins the #3154 review,
// round 5, 2(b): whether the host has a local state of the upload is
// asked as the error is built, and only a read that finds none says it has
// none. One that fails any other way, here on a state directory it may
// not read, can't tell, which is taken as one: the error names the resume
// that reads it, and the clean that removes it before a new upload.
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
	assert.Contains(t, e.Error(), "remove its local resume state with `cargoship resume clean u`, and store the "+
		"source as a new upload with `cargoship upload /src s3://b/p`.")
	assert.True(t, resume.StateExists("u"), "and it is kept")
}

// TestRemedy pins what the error of a final manifest stored while a resume
// ran says to do when verify --deep reports files that won't restore (the
// #3154 review, rounds 4 and 5): store the source anew, with the command
// and the flags that keep its encryption, by what the run is: an upload's
// new `cargoship upload`, or a sync's `cargoship sync --force`, with the
// trust flags its chain takes. A local state of the upload goes first, by
// `cargoship resume clean`: a run that found it would resume the upload,
// and say it already completed. Round 5, 4: a ghostship cycle's names no
// command, as its agent's next cycle builds on the version at the key.
func TestRemedy(t *testing.T) {
	const wont = "the files won't restore from this upload"
	const clean = wont + ": remove its local resume state with `cargoship resume clean u`, and "
	for _, tc := range []struct {
		name   string
		config PipelineConfig
		local  bool
		want   string
	}{
		{"an upload, on a host with no state", PipelineConfig{S3Prefix: "p"}, false,
			wont + ": store the source as a new upload with `cargoship upload '/s r c' s3://b/p`"},
		{"an upload's, with its state", PipelineConfig{S3Prefix: "p", TrustFlags: " --trust-plaintext-manifest"}, true,
			clean + "store the source as a new upload with `cargoship upload '/s r c' s3://b/p`"},
		{"an upload under a KMS key, with an encrypted manifest",
			PipelineConfig{S3Prefix: "p", KMSKeyID: "k 1", EncryptManifest: true}, false,
			wont + ": store the source as a new upload with `cargoship upload '/s r c' s3://b/p --kms-key-id 'k 1' " +
				"--encrypt-manifest`"},
		{"an upload under the deprecated key field", PipelineConfig{S3SSEKMSKeyId: "k2"}, false,
			wont + ": store the source as a new upload with `cargoship upload '/s r c' s3://b --kms-key-id k2`"},
		{"a sync's", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleSync, KMSKeyID: "k2", EncryptManifest: true,
			TrustFlags: " --trust-manifest-key k1"}, true,
			clean + "store the source as a full version with `cargoship sync '/s r c' s3://b/p --force " +
				"--kms-key-id k2 --encrypt-manifest --trust-manifest-key k1`"},
		{"a ghostship cycle's", PipelineConfig{S3Prefix: "p", SyncCycle: resume.CycleGhostship, KMSKeyID: "k2"}, true,
			wont + ", and the agent's later cycles may build on this version, so the files they leave unchanged " +
				"stay unrestorable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.local {
				saveState3154(t, "u")
			}
			c := tc.config
			c.S3Bucket, c.UploadID, c.ResumeUploadID, c.SourcePath = "b", "u", "u", "/s r c"
			p := &Pipeline{config: &c}
			assert.Equal(t, tc.want, p.remedy(tc.local))
			var e *ManifestStoredWhileResumingError
			require.ErrorAs(t, p.storedWhileResuming("final manifest", manifest.ErrManifestExists), &e)
			assert.Equal(t, tc.want, e.Remedy)
			assert.Equal(t, tc.local, e.Local)
			assert.Contains(t, e.Error(), "If it reports chunks or files corrupted or missing, or the manifest "+
				"invalid, "+tc.want+". If it fails any other way, ")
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
