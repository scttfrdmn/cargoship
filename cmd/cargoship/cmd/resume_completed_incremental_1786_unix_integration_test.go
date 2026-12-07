//go:build integration && unix

package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_ACompletedIncrementalOfAnUnchangedSourceDoesNothing pins
// #1786 review round 3's comparison for an incremental upload: it records only
// the files that changed in it, so the source is compared with the files of
// its whole chain. Against its own files, every file unchanged since the
// version it builds on looked new, so a retry of the completed upload, with
// nothing changed, started a new upload.
func TestUploadResume_ACompletedIncrementalOfAnUnchangedSourceDoesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed-incremental-1786-r3"
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	root := e.newUploadID(t, prefix)
	rewriteVersion(t, src, "v2")
	prev := e.prevManifestFile(t, prefix, root)
	id := e.interruptedUploadCmd(t, src, prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	state, err := resume.LoadState(id)
	require.NoError(t, err)
	out, err := runResumeCmd(t, id)
	require.NoError(t, err, "the resume completes the upload: %s", out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Less(t, len(m.Files), interruptedFiles, "the version records only what changed in it")
	require.NoError(t, resume.SaveState(state), "as a run killed before it removed its state leaves it")
	before := e.keys(t, prefix)

	out, err = e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
	assert.Contains(t, out, "is unchanged since")
	assert.NotContains(t, out, "changed since (")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	kept, lerr := resume.LoadState(id)
	require.NoError(t, lerr)
	assert.True(t, kept.IsComplete())
}
