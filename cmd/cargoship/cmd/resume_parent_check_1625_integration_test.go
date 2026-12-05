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

// newInterruptedIncremental stores two versions of a source under prefix,
// then changes two chunks' worth of its files and interrupts an incremental
// upload of them on the second version once its first chunk is stored, with
// one to go.
func newInterruptedIncremental(t *testing.T, e *uploadEmulator, prefix string) interruptedIncremental {
	t.Helper()
	ctx := context.Background()
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	root := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, root)
	require.NoError(t, err)
	rewrite := func(version string) []string {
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
	rewrite("v2")
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, root), "--direct-upload=false")
	require.NoError(t, err)
	parent := e.newUploadID(t, prefix, root)

	changed := rewrite("v3")
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
	})
	return interruptedIncremental{src: src, prefix: prefix, root: root, parent: parent, id: id}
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
	})

	t.Run("the parent deleted before the resume", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "resume-parent-1625-gone")
		e.deleteKeys(t, e.keys(t, u.prefix+"/uploads/"+u.parent)...)
		before := e.keys(t, u.prefix+"/uploads/"+u.id)

		out, err := runResumeCmd(t, u.id)
		t.Log(err)
		require.Error(t, err, "a resume must not record a version on a deleted parent: %s", out)
		var changed *parentChangedError
		assert.True(t, errors.As(err, &changed), "%v", err)
		assert.ErrorContains(t, err, u.parent)
		assert.ErrorContains(t, err, "cargoship delete")
		assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
		assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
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
			t.Log(err)
			require.Error(t, err, "a resume whose parent changed while it ran must not record a version on it: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, u.parent)
			assertNoNewVersion(t, e, u.prefix, u.root, u.parent)
			_, serr := resume.LoadState(u.id)
			assert.Error(t, serr, "nothing is left to resume, so the local state is removed")
		})
	}
}
