//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestUpload_ResumeAsTheVersionItStartedAs pins #1623: `upload --resume`
// compared only the encryption, transfer mode and shard count with the
// interrupted upload's, and the partial manifest it continues decides the
// version's parent. A full upload resumed with --incremental exited 0 with a
// version that had no parent and held only the files stored before the
// interrupt plus the change set, and an incremental one resumed on another
// --prev-manifest chained to the version it started on while the parent
// check watched the other. A resume whose --incremental or --prev-manifest
// disagrees with the upload's now exits 2 and stores nothing.
func TestUpload_ResumeAsTheVersionItStartedAs(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := interruptedSource(t)
	const prefix = "resume-incr-1623"

	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	prev1 := e.prevManifestFile(t, prefix, v1)

	// Two of the three chunks' worth of files change, so an incremental
	// upload on v1 is interrupted after its first chunk with one to go.
	var changed []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		rel := fmt.Sprintf("f%04d.dat", i)
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test resume-1623 %04d v2\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), buf, 0o600))
		changed = append(changed, rel)
	}
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err)
	v2 := e.newUploadID(t, prefix, v1)
	prev2 := e.prevManifestFile(t, prefix, v2)

	n := 0
	interrupted := func(t *testing.T, set func(*pipeline.PipelineConfig)) string {
		t.Helper()
		n++
		id := fmt.Sprintf("20261205-1623%012x", n)
		e.interruptedUploadWith(t, src, prefix, id, set)
		return id
	}
	full := func(cfg *pipeline.PipelineConfig) { cfg.SyncType = manifest.SyncTypeFull }
	onV1 := func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
	}
	refused := func(t *testing.T, id string, args ...string) {
		t.Helper()
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, append([]string{"--resume"}, args...)...)
		if err == nil {
			if m, merr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id); merr == nil {
				t.Logf("the resume recorded upload %s: previous_manifest_id %q, %d files", id, m.PreviousManifestID, len(m.Files))
			}
		}
		require.Error(t, err, "%v\n%s", args, out)
		t.Log(err)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, id)
		assert.ErrorContains(t, err, "--force-restart")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "%v: a refused resume stores nothing", args)
	}

	t.Run("a full upload resumed with --incremental", func(t *testing.T) {
		id := interrupted(t, full)
		refused(t, id, "--incremental", "--prev-manifest", prev1)
	})
	t.Run("an incremental upload resumed on another version", func(t *testing.T) {
		id := interrupted(t, onV1)
		refused(t, id, "--incremental", "--prev-manifest", prev2)
	})
	t.Run("an incremental upload resumed without --incremental", func(t *testing.T) {
		id := interrupted(t, onV1)
		refused(t, id)
	})
	t.Run("an incremental upload resumed on its own version", func(t *testing.T) {
		id := interrupted(t, onV1)
		out, err := e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest", prev1)
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		assert.Equal(t, v1, m.PreviousManifestID)
		assert.Len(t, m.Files, len(changed), "the change set on v1, the chunk stored before the interrupt included")
	})
}
