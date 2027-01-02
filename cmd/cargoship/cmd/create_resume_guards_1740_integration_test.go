//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// createResumeWays are the two ways `create upload --resume` names the
// upload it resumes: --upload-id, or the newest interrupted upload of the
// source (autoDetectResumeUploadID).
var createResumeWays = []struct {
	name string
	args func(u interruptedIncremental) []string
}{
	{"with --upload-id", func(u interruptedIncremental) []string {
		return []string{u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id}
	}},
	{"auto-detected", func(u interruptedIncremental) []string {
		return []string{u.src, "--prefix", u.prefix, "--resume"}
	}},
}

// TestCreateUploadResume_ChecksTheVersionAnIncrementalBuildsOn pins #1740:
// `create upload --resume` is a third resume path, and none of the resume
// guards covered it. With the version an interrupted `upload --incremental`
// builds on deleted, it recorded the version chained to it and exited 0, and
// it stored the whole tree, not the change set, since it set no
// IncludeOnlyFiles. It now runs the checks `cargoship resume` runs (#1625)
// and resumes the upload with the settings it started with, its change set
// among them.
func TestCreateUploadResume_ChecksTheVersionAnIncrementalBuildsOn(t *testing.T) {
	ctx := context.Background()
	for i, way := range createResumeWays {
		t.Run("a parent that is there, "+way.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, []string{"create-resume-1740-ok", "create-resume-1740-ok-auto"}[i])
			out, err := e.createUpload(t, way.args(u)...)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.id)
			require.NoError(t, err)
			assert.Equal(t, u.parent, m.PreviousManifestID)
			assert.Equal(t, 3, m.VersionOrdinal)
			assert.Equal(t, 2*interruptedFiles/3, len(m.Files), "the version records its change set, not the whole tree")
		})

		t.Run("the parent deleted before the resume, "+way.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, []string{"create-resume-1740-gone", "create-resume-1740-gone-auto"}[i])
			e.deleteKeys(t, e.keys(t, u.prefix+"/uploads/"+u.parent)...)
			before := e.keys(t, u.prefix+"/uploads/"+u.id)

			out, err := e.createUpload(t, way.args(u)...)
			require.Error(t, err, "a resume must not record a version on a deleted parent: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, u.parent)
			assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id)
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
			_, serr := resume.LoadState(u.id)
			assert.NoError(t, serr, "#1795 review round 2: a refusal before anything is written keeps the local state")
			assert.ErrorContains(t, err, "cargoship resume clean "+u.id)
		})
	}

	t.Run("another upload took the version's number", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "create-resume-1740-taken")
		_, err := e.upload(t, copySource(t, u.src), u.prefix, "--incremental",
			"--prev-manifest", e.prevManifestFile(t, u.prefix, u.parent), "--direct-upload=false", "--allow-mixed-roots")
		require.NoError(t, err)
		taken := e.newUploadID(t, u.prefix, u.root, u.parent, u.id)
		before := e.keys(t, u.prefix+"/uploads/"+u.id)

		out, err := e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id)
		require.Error(t, err, "a resume must not record a second version 3, a fork: %s", out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, taken)
		assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
		_, serr := resume.LoadState(u.id)
		assert.NoError(t, serr, "#1795 review round 2: a refusal before anything is written keeps the local state")
		assert.ErrorContains(t, err, "cargoship resume clean "+u.id)
	})

	// From another host only the partial manifest is there: it records the
	// version, but not the change set, nor what the version it builds on was.
	t.Run("a version with no local resume state", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "create-resume-1740-nostate")
		require.NoError(t, resume.DeleteStateNoting(u.id, resume.NotesTo(io.Discard)), "another host has no local state")
		before := e.keys(t, u.prefix+"/uploads/"+u.id)

		out, err := e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, u.parent)
		assert.ErrorContains(t, err, "cargoship resume "+u.id)
		assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "a refused resume stores nothing")
		assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id)
	})
}

// TestResumes_JudgeTheChainAnIncrementalBuildsOn pins #1740's second half:
// `upload --resume` judges the version chain the upload builds on as a read
// of the dataset judges it (judgeIncrementalParent, #1652), and `cargoship
// resume` and `create upload --resume` judged none. Here an ancestor's
// manifest was deleted by hand, so the chain doesn't resolve, and a version
// built on it might not restore the files it doesn't change. All three now
// refuse it before they upload anything, and keep the upload's resume state.
func TestResumes_JudgeTheChainAnIncrementalBuildsOn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error)
		way    string
	}{
		{"upload --resume", func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error) {
			return e.upload(t, u.src, u.prefix, "--resume", "--incremental",
				"--prev-manifest", e.prevManifestFile(t, u.prefix, u.parent))
		}, "--force-restart without --incremental"},
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, u interruptedIncremental) (string, error) {
			return runResumeCmd(t, u.id)
		}, "`cargoship upload --force-restart`"},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, u interruptedIncremental) (string, error) {
			return e.createUpload(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id)
		}, "without --resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, "resume-chain-1740")
			e.deleteKeys(t, manifest.UploadKey(u.prefix, u.root, manifest.ManifestFileNameGZ))
			before := e.keys(t, u.prefix+"/uploads/"+u.id)

			out, err := tc.resume(t, e, u)
			require.Error(t, err, "a resume must not record a version on a chain that doesn't resolve: %s", out)
			assert.ErrorContains(t, err, u.root)
			assert.ErrorContains(t, err, "upload refused")
			assert.ErrorContains(t, err, tc.way, "the way past is the command's")
			if tc.name != "upload --resume" {
				assert.NotContains(t, err.Error(), "(--prev-manifest)", "only upload takes a --prev-manifest")
			}
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
			_, serr := resume.LoadState(u.id)
			assert.NoError(t, serr, "a chain that can be fixed keeps the upload resumable")
		})
	}
}

// TestCreateUpload_ResumeChunkedWithChunkFlags pins #1844 item 3, beside
// TestCreateUpload_ResumeDirectWithChunkFlags: `create upload --resume` of an
// upload started in chunks takes --shards and --chunk-size-mb, as they shape
// the chunks it resumes into, says it packs every file into chunks, and
// completes the upload in chunks. Only a direct upload refuses them (#1798
// review round 2); a refusal of any mode the resume knows refused this with
// "stores each file as its own object", which isn't so.
func TestCreateUpload_ResumeChunkedWithChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	for i, args := range [][]string{{"--shards", "4"}, {"--chunk-size-mb", "5"}} {
		t.Run(args[0], func(t *testing.T) {
			prefix := "create-resume-chunked-chunkflag-" + string(rune('a'+i))
			id := "20261207-createck" + string(rune('a'+i))
			e.saveInterruptedState(t, src, prefix, id, resume.TransferModeChunked)
			if args[0] == "--chunk-size-mb" {
				// #1968: the upload's own size, since one that differs exits
				// 2, as for an upload started with adaptive sizes.
				st, err := resume.LoadState(id)
				require.NoError(t, err)
				st.ChunkSizeMB = 5
				require.NoError(t, resume.SaveState(st))
			}
			out, err := e.createUploadLoud(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, args...)...)
			require.NoError(t, err, out)
			assert.Contains(t, out, args[0]+" shapes "+chunkFlagNotice, "it says the flag packs into chunks")
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			assert.Equal(t, id, ms[0].UploadID)
			assert.Positive(t, ms[0].TotalChunks, "a chunked upload resumes into chunks")
		})
	}
}

// createUploadLoud is e.createUpload without --quiet, which keeps notices
// such as the chunk-flag one (chunkFlagsNotice) back.
func (e *uploadEmulator) createUploadLoud(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	c := NewCreatePipelineCmd()
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	c.SetArgs(append(args, "--bucket", e.bucket, "--region", testRegion, "--progress-format", "text", "--workers", "2"))
	err := c.Execute()
	return buf.String(), err
}

// TestCreateUploadResume_ARefusalPrintsNoChunkNotice pins #1795 review round
// 4, N2: create upload prints its chunk-flag notice only once the resume
// guards pass, so a resume they refuse doesn't say it packs every file into
// chunks first. Every refusal test ran with --quiet (e.createUpload), which
// keeps the notice back, so printing it before resumeGuards passed them all.
// Here a chunked upload's parent is deleted, and its resume, with --shards,
// is refused without --quiet. #1887: --shards is the upload's own count (2,
// interruptedUploadWith's), since another exits 2 before the guards run.
func TestCreateUploadResume_ARefusalPrintsNoChunkNotice(t *testing.T) {
	e := newUploadEmulator(t)
	u := newInterruptedIncremental(t, e, "create-resume-refused-notice-1795")
	e.deleteKeys(t, e.keys(t, u.prefix+"/uploads/"+u.parent)...)

	out, err := e.createUploadLoud(t, u.src, "--prefix", u.prefix, "--resume", "--upload-id", u.id, "--shards", "2")
	require.Error(t, err, "a resume must not record a version on a deleted parent: %s", out)
	assert.ErrorContains(t, err, u.parent)
	assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
}
