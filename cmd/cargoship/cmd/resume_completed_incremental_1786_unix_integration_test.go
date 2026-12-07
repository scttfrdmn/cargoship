//go:build integration && unix

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// nothing changed, started a new upload. #1786 review round 6: a file gone
// since doesn't count either, since `upload --incremental` records no file
// gone, so a new upload would store nothing for it.
func TestUploadResume_ACompletedIncrementalOfAnUnchangedSourceDoesNothing(t *testing.T) {
	for i, c := range []struct {
		name   string
		change func(t *testing.T, src string) // what changes in the source after the upload completed
	}{
		{"nothing changed", func(*testing.T, string) {}},
		{"a file gone", func(t *testing.T, src string) {
			require.NoError(t, os.Remove(filepath.Join(src, fmt.Sprintf("f%04d.dat", interruptedFiles-1))))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-incremental-1786-r3-%d", i)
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
			c.change(t, src)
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
		})
	}
}

// TestCreateUploadResume_AChangedCompletedIncrementalIsANewUpload pins #1786
// review round 4, I2. Since #1795, resumeGuards finds the upload completed
// before the pipeline does, and `create upload --resume` settles the run
// there. Once the source has changed since, the run is a new upload, as with
// no state: none of the superseded state's settings, nor its checks. Run as
// that state's resume, it recorded the completed version's change set again,
// as a second version on the same parent (a fork), stored nothing new, and
// said the state was superseded twice.
func TestCreateUploadResume_AChangedCompletedIncrementalIsANewUpload(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "completed-incremental-create-1786-r4"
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
	require.NoError(t, resume.SaveState(state), "as a run killed before it removed its state leaves it")
	newTonight(t, src)

	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.NoError(t, err, out)
	assert.Equal(t, 1, strings.Count(out, "upload "+id+" already completed, and "), "the supersede warning, once:\n%s", out)
	assert.False(t, resume.StateExists(id), "the new upload supersedes the completed one's state")

	var onRoot, added []string
	for _, m := range e.manifestsUnder(t, prefix) {
		if m.PreviousManifestID == root {
			onRoot = append(onRoot, m.UploadID)
		}
		if m.UploadID != root && m.UploadID != id &&
			slices.ContainsFunc(m.Files, func(f manifest.FileEntry) bool { return filepath.Base(f.Path) == "new-tonight.dat" }) {
			added = append(added, m.UploadID)
		}
	}
	assert.Equal(t, []string{id}, onRoot, "one version on the root: the completed one, and no fork beside it")
	assert.Len(t, added, 1, "a new upload stores new-tonight.dat")
	assert.Len(t, versionsUnder(t, e, prefix), 3, "the root, the completed version and the new upload")
}
