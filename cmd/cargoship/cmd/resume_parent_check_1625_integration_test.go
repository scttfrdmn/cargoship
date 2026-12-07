//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// interruptedIncremental is an interrupted `upload --incremental`: id builds
// on parent, version 2 of a dataset whose first version is root.
type interruptedIncremental struct {
	src, prefix, root, parent, id string
}

// twoVersions is a source stored under prefix as two versions of a dataset,
// root and its incremental parent.
type twoVersions struct {
	src, prefix, root, parent string
	datasetID                 string
}

// newTwoVersions stores a source under prefix, then changes two chunks'
// worth of its files and stores them as an incremental second version.
func newTwoVersions(t *testing.T, e *uploadEmulator, prefix string) twoVersions {
	t.Helper()
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	root := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, root)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, root), "--direct-upload=false")
	require.NoError(t, err)
	return twoVersions{src: src, prefix: prefix, root: root, parent: e.newUploadID(t, prefix, root), datasetID: first.DatasetID}
}

// rewriteVersion changes two chunks' worth of src's files, for version, and
// returns their names.
func rewriteVersion(t *testing.T, src, version string) []string {
	t.Helper()
	var changed []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		rel := fmt.Sprintf("f%04d.dat", i)
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test resume-1625 %04d %s\n", i, version))
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), buf, 0o600))
		changed = append(changed, rel)
	}
	return changed
}

// newInterruptedIncremental stores two versions of a source under prefix,
// then changes two chunks' worth of its files and interrupts an incremental
// upload of them on the second version once its first chunk is stored, with
// one to go. It runs the pipeline as `upload --incremental` does, so its state
// is one saved before #1625 recorded the snapshot of the version an upload
// builds on. It records --allow-mixed-roots, as `upload --incremental` does
// since v0.52.0, so it reads as an upload's (#1848 item 1).
func newInterruptedIncremental(t *testing.T, e *uploadEmulator, prefix string) interruptedIncremental {
	t.Helper()
	v := newTwoVersions(t, e, prefix)
	changed := rewriteVersion(t, v.src, "v3")
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, v.src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		cfg.AllowMixedRoots = new(bool)
	})
	return interruptedIncremental{src: v.src, prefix: prefix, root: v.root, parent: v.parent, id: id}
}

// copySource copies src, a flat directory of files, to a new directory. An
// upload of the copy finds no resume state of src's. It is of another source
// root, so an `upload --incremental` of it on a version of src takes
// --allow-mixed-roots (#1713).
func copySource(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, ent := range entries {
		data, err := os.ReadFile(filepath.Join(src, ent.Name()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dst, ent.Name()), data, 0o600))
	}
	return dst
}

// assertResumeWording checks that err, a resume's refusal of upload id, is
// said of the resume (#1625): not as `upload --incremental` says it, with
// the --prev-manifest the resume wasn't given and the run it didn't make.
func assertResumeWording(t *testing.T, err error, id string) {
	t.Helper()
	assert.ErrorContains(t, err, "the version upload "+id+" builds on")
	assert.ErrorContains(t, err, "since upload "+id+" started")
	assert.ErrorContains(t, err, "cargoship upload --incremental")
	assert.NotContains(t, err.Error(), ", --prev-manifest)")
	assert.NotContains(t, err.Error(), "while the upload ran")
	assert.NotContains(t, err.Error(), "sync")
}

// TestResume_ChecksTheVersionAnIncrementalBuildsOn pins #1625, #1562 for
// `cargoship resume`: it finished an interrupted `upload --incremental`
// without the check of the version it builds on that upload makes. With that
// version deleted before the resume, or deleted or rewritten while it ran,
// the resume recorded a version chained to a manifest that is gone, and
// exited 0. The parent is now checked before the resume uploads anything,
// and again just before its manifest is written.
func TestResume_ChecksTheVersionAnIncrementalBuildsOn(t *testing.T) {
	ctx := context.Background()

	t.Run("a parent that is there", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "resume-parent-1625-ok")
		out, err := runResumeCmd(t, u.id)
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.id)
		require.NoError(t, err)
		assert.Equal(t, u.parent, m.PreviousManifestID)
		// #1625: a state saved before the snapshot was has none to compare.
		assert.Contains(t, out, "records no snapshot of the version it builds on", "a change before the resume isn't seen, and it says so")
	})

	t.Run("the parent deleted before the resume", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "resume-parent-1625-gone")
		e.deleteKeys(t, e.keys(t, u.prefix+"/uploads/"+u.parent)...)
		before := e.keys(t, u.prefix+"/uploads/"+u.id)

		out, err := runResumeCmd(t, u.id)
		require.Error(t, err, "a resume must not record a version on a deleted parent: %s", out)
		var changed *parentChangedError
		assert.True(t, errors.As(err, &changed), "%v", err)
		assert.ErrorContains(t, err, u.parent)
		assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id)
		assertResumeWording(t, err, u.id)
		assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
		// #1625: the upload can't be resumed, and the refusal says how to
		// delete what it stored and its local state, which it keeps.
		_, serr := resume.LoadState(u.id)
		assert.NoError(t, serr, "#1795 review round 2: a refusal before anything is written keeps the local state")
		assert.ErrorContains(t, err, "its local resume state is kept")
		assert.ErrorContains(t, err, "cargoship resume clean "+u.id)
	})

	t.Run("another upload took the version's number", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "resume-parent-1625-taken")
		// Another upload of the source builds on the same version, and is
		// version 3, the number the interrupted one has.
		_, err := e.upload(t, copySource(t, u.src), u.prefix, "--incremental",
			"--prev-manifest", e.prevManifestFile(t, u.prefix, u.parent), "--direct-upload=false", "--allow-mixed-roots")
		require.NoError(t, err)
		taken := e.newUploadID(t, u.prefix, u.root, u.parent, u.id)
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, taken)
		require.NoError(t, err)
		require.Equal(t, 3, m.VersionOrdinal)
		before := e.keys(t, u.prefix+"/uploads/"+u.id)

		out, err := runResumeCmd(t, u.id)
		require.Error(t, err, "a resume must not record a second version 3, a fork: %s", out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, taken)
		assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id)
		assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
		_, serr := resume.LoadState(u.id)
		assert.NoError(t, serr, "#1795 review round 2: a refusal before anything is written keeps the local state")
	})

	for i, c := range parentChanges {
		t.Run(c.name+" while the resume runs", func(t *testing.T) {
			e := newUploadEmulator(t)
			u := newInterruptedIncremental(t, e, fmt.Sprintf("resume-parent-1625-race-%d", i))
			race := newParentRace(t, e, firstDataWrite(u.prefix, u.root, u.parent), c.act(t, e, u.prefix, u.parent))
			t.Setenv("AWS_ENDPOINT_URL", race.url)
			// resume caches its S3 client per bucket; the cached one skips the proxy.
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)

			out, err := runResumeCmd(t, u.id)
			require.True(t, race.fired, "the resume never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.actErr)
			require.Error(t, err, "a resume whose parent changed while it ran must not record a version on it: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, u.parent)
			assertResumeWording(t, err, u.id)
			assertNoNewVersion(t, e, u.prefix, u.root, u.parent)
			_, serr := resume.LoadState(u.id)
			assert.Error(t, serr, "nothing is left to resume, so the local state is removed")
		})
	}
}
