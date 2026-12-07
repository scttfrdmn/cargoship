//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// resumePath is one of the three ways to resume an interrupted upload u.
type resumePath struct {
	name   string
	resume func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error)
}

// resumePaths are `upload --resume`, `cargoship resume` and `create upload
// --resume`, each resuming u as the version it was started as.
var resumePaths = []resumePath{
	{"upload --resume", func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error) {
		return e.upload(t, u.src, u.prefix, "--resume", "--incremental",
			"--prev-manifest", e.prevManifestFile(t, u.prefix, u.parent))
	}},
	{"cargoship resume", func(t *testing.T, _ *uploadEmulator, u interruptedIncremental) (string, error) {
		return runResumeCmd(t, u.id)
	}},
	{"create upload --resume", func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error) {
		return e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id)
	}},
}

// newInterruptedBelowEncryptedHead stores a plaintext version 1 of a source
// under prefix, then version 2 on it under a KMS key, the dataset's HEAD, and
// interrupts a plaintext `upload --incremental` on version 1 numbered 3, as
// v0.51.1 started one: it numbered the version after HEAD but held its
// encryption only to version 1's. u.parent is version 1, and u.root version 2.
// Version 2's upload takes flags as well.
func newInterruptedBelowEncryptedHead(t *testing.T, e *uploadEmulator, prefix string, flags ...string) interruptedIncremental {
	t.Helper()
	ctx := context.Background()
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")
	_, err = e.upload(t, src, prefix, append([]string{"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--kms-key-id", e.newKey(t), "--direct-upload=false"}, flags...)...)
	require.NoError(t, err)
	v2 := e.newUploadID(t, prefix, v1)
	changed := rewriteVersion(t, src, "v3")
	id := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
	})
	return interruptedIncremental{src: src, prefix: prefix, root: v2, parent: v1, id: id}
}

// TestResumes_HoldTheVersionToTheDatasetsNewerOnes pins #1795 review round 2,
// first finding: an interrupted plaintext `upload --incremental` on version 1,
// numbered 3 after an encrypted version 2, would become HEAD above version 2.
// `upload --resume` refused it, as `upload --incremental` refuses a version
// weaker than any it follows as HEAD (refuseHeadDowngrade, #1652 review), and
// `cargoship resume` and `create upload --resume` recorded it and exited 0:
// resumeGuards, which they ran, held the version only to version 1's
// encryption. All three now run one composition of the checks, so all three
// refuse it before they upload anything, and keep the local state.
func TestResumes_HoldTheVersionToTheDatasetsNewerOnes(t *testing.T) {
	for i, p := range resumePaths {
		t.Run(p.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedBelowEncryptedHead(t, e, fmt.Sprintf("resume-head-1795-%d", i))
			before := e.keys(t, u.prefix+"/uploads/"+u.id)

			out, err := p.resume(t, e, u)
			require.Error(t, err, "a plaintext version must not become HEAD above an encrypted one: %s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, u.root, "the refusal names the encrypted version")
			assert.ErrorContains(t, err, "KMS key")
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
			_, serr := resume.LoadState(u.id)
			assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
		})
	}
}

// TestResumes_HoldTheVersionToAnUnreadableHead pins #1795 review round 3,
// first nit: the dataset's newer version is an --encrypt-manifest one whose
// manifest can't be read, so it isn't among the versions read
// (refuseHeadDowngrade), but it may be the dataset's newest. Each resume
// holds the interrupted plaintext version to the encryption it is stored
// with, as `upload --incremental` does (refuseUnreadHeadDowngrade, #1652
// review), and refuses it before it uploads anything, keeping the local
// state. With that check gone from the resumes' composition, all three
// recorded the plaintext version as HEAD above it.
func TestResumes_HoldTheVersionToAnUnreadableHead(t *testing.T) {
	for i, p := range resumePaths {
		t.Run(p.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedBelowEncryptedHead(t, e, fmt.Sprintf("resume-unreadhead-1795-%d", i), "--encrypt-manifest")
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:  aws.String(manifest.UploadKey(u.prefix, u.root, manifest.EncryptedManifestFileNameGZ)),
				Body: strings.NewReader("cargoship-test 1795 not a manifest")})
			require.NoError(t, err)
			before := e.keys(t, u.prefix+"/uploads/"+u.id)

			out, err := p.resume(t, e, u)
			require.Error(t, err, "a plaintext version must not become HEAD above an unreadable encrypted one: %s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, u.root, "the refusal names the manifest that can't be read")
			assert.ErrorContains(t, err, "can't be read")
			assert.ErrorContains(t, err, "--encrypt-manifest")
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
			_, serr := resume.LoadState(u.id)
			assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
		})
	}
}

// TestResumes_AParentDeletedBeforeTheResumeKeepsTheState pins #1795 review
// round 2, second nit: with the version an interrupted upload builds on
// deleted before the resume, `upload --resume` exited 2 and kept the local
// state, and `cargoship resume` and `create upload --resume` exited 1,
// removed it, and said to delete what the upload stored. All three now exit
// 1 (a missing S3 object, docs/reference/exit-codes.md), keep the state, as
// any refusal before the resume writes anything does, and say the same: how
// to delete what it stored and its state.
func TestResumes_AParentDeletedBeforeTheResumeKeepsTheState(t *testing.T) {
	for i, p := range resumePaths {
		t.Run(p.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, fmt.Sprintf("resume-gone-1795-%d", i))
			// The file is read before the delete, as one saved earlier is.
			if p.name == "upload --resume" {
				prev := e.prevManifestFile(t, u.prefix, u.parent)
				p.resume = func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error) {
					return e.upload(t, u.src, u.prefix, "--resume", "--incremental", "--prev-manifest", prev)
				}
			}
			e.deleteKeys(t, e.keys(t, u.prefix+"/uploads/"+u.parent)...)
			before := e.keys(t, u.prefix+"/uploads/"+u.id)

			out, err := p.resume(t, e, u)
			require.Error(t, err, "a resume must not record a version on a deleted parent: %s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, u.parent)
			assert.ErrorContains(t, err, "its local resume state is kept")
			assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id)
			assert.ErrorContains(t, err, "cargoship resume clean "+u.id)
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
			_, serr := resume.LoadState(u.id)
			assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
		})
	}
}

// TestCreateUploadResume_RefusesAParentDeletedWhileItRuns pins #1795 review
// round 2, second finding: create upload's check of the version a resume
// builds on, just before the manifest is written, was unpinned. Without the
// guarded client (incrementalGuard), or without refusedRun, every test
// passed. Here the parent is deleted at the resume's first PUT: the guard
// refuses the version, and refusedRun deletes what the upload stored, which
// no manifest names, and its local state, since nothing is left to resume.
func TestCreateUploadResume_RefusesAParentDeletedWhileItRuns(t *testing.T) {
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "create-resume-race-1795")
	require.NotEmpty(t, e.keys(t, u.prefix+"/uploads/"+u.id), "the interrupted upload stored a chunk")
	race := newParentRace(t, e, firstDataWrite(u.prefix, u.root, u.parent), parentChanges[0].act(t, e, u.prefix, u.parent))
	t.Setenv("AWS_ENDPOINT_URL", race.url)
	// create upload caches its S3 client per bucket; the cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	out, err := e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id)
	require.True(t, race.fired, "the resume never stored an object: %v\n%s", err, out)
	require.NoError(t, race.actErr)
	require.Error(t, err, "a resume whose parent was deleted while it ran must not record a version on it: %s", out)
	var changed *parentChangedError
	assert.True(t, errors.As(err, &changed), "%v", err)
	assert.ErrorContains(t, err, u.parent)
	assert.ErrorContains(t, err, "The objects this upload stored were deleted")
	assert.Empty(t, e.keys(t, u.prefix+"/uploads/"+u.id), "what the upload stored, which no manifest names, is deleted")
	assertNoNewVersion(t, e, u.prefix, u.root, u.parent)
	_, serr := resume.LoadState(u.id)
	assert.ErrorIs(t, serr, resume.ErrStateNotFound, "nothing is left to resume, so the local state is removed")
}
