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

// TestPrune_RefusesToStrandAnInterruptedVersion pins #1714: `dataset prune`
// listed final manifests only, so an interrupted upload, which has a partial
// manifest only, was no dependent of the version it builds on. Prune removed
// that version, and resuming the interrupted upload then recorded a version
// whose parent was gone. Delete counts it since #1625; prune refuses now,
// naming the interrupted upload and how to resume or delete it, and the
// upload resumes whole.
func TestPrune_RefusesToStrandAnInterruptedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := interruptedSource(t)
	const prefix = "prune-interrupted-1714"

	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	prev1 := e.prevManifestFile(t, prefix, v1)

	var changed []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		rel := fmt.Sprintf("f%04d.dat", i)
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test prune-1714 %04d v2\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), buf, 0o600))
		changed = append(changed, rel)
	}
	// v2 builds on v1, and so does an upload interrupted after its first
	// chunk: keep-last 1 keeps v2 and prunes v1, which the interrupted one
	// builds on.
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err, out)
	const interrupted = "20261205-1714000000000001"
	e.interruptedUploadWith(t, src, prefix, interrupted, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
	})
	_, err = manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, interrupted)
	require.NoError(t, err, "the interrupted upload has a partial manifest")

	base := "s3://" + e.bucket + "/" + prefix
	before := e.keys(t, prefix)
	for _, mode := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", first.DatasetID,
			"--keep-last", "1", "--region", testRegion}, mode...)...)
		if assert.Error(t, err, "%v: prune went ahead past an interrupted upload that builds on v1:\n%s", mode, out) {
			t.Logf("%v: %v", mode, err)
			assert.ErrorContains(t, err, interrupted, "the refusal names the interrupted upload")
			assert.ErrorContains(t, err, v1, "and the version it builds on")
			assert.ErrorContains(t, err, "cargoship resume "+interrupted)
			assert.ErrorContains(t, err, "cargoship delete "+base+"/uploads/"+interrupted)
		}
		assert.ElementsMatch(t, before, e.keys(t, prefix), "%v: a refused prune changes nothing", mode)
	}

	// The interrupted upload resumes on v1, whole.
	out, err = e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err, out)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, interrupted)
	require.NoError(t, err)
	assert.Equal(t, v1, m.PreviousManifestID)
	out, err = runOut(t, NewVerifyCmd(), base+"/uploads/"+interrupted, "--region", testRegion, "--deep")
	require.NoError(t, err, "the resumed version reads through v1:\n%s", out)
}
