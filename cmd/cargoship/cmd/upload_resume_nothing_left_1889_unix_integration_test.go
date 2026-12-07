//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestUpload_ANothingToResumeRunSaysWhatItScanned pins #1889 item 5: a resumed
// incremental upload with nothing left to upload (#1623 review) prints the
// "📊 Incremental Scan" counts and the notes of the entries it kept out for
// not being regular files before it fails, as a run that finds no changes
// does. It returned before both, so the run said nothing of what it scanned.
func TestUpload_ANothingToResumeRunSaysWhatItScanned(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "resume-none-1889"
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	base := e.newUploadID(t, prefix)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, base)
	require.NoError(t, err)
	// Two of the three chunks' worth of files, so the run is interrupted
	// with a chunk to go; none has changed since base.
	var files []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		files = append(files, fmt.Sprintf("f%04d.dat", i))
	}
	const id = "20261207-1889ffffffff0001"
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, base
		cfg.IncludeOnlyFiles = files
		cfg.DatasetID, cfg.VersionOrdinal = m.DatasetID, 2
	})
	outside := filepath.Join(t.TempDir(), "outside.dat")
	require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1889 link"), 0o600))
	link := filepath.Join(src, "link.dat")
	require.NoError(t, os.Symlink(outside, link))

	var stderr bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--ignore-budget", "--resume",
		"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, base)})
	c.SetOut(&stderr)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	stdout := captureStdout(t, func() { err = c.Execute() })
	require.Error(t, err, "%s\n%s", stdout, stderr.String())
	assert.ErrorContains(t, err, "upload "+id+", the upload this run resumes, has nothing left to upload")
	assert.Contains(t, stdout, "📊 Incremental Scan:")
	assert.Contains(t, stdout, "Not regular files: 1 (not stored)")
	assert.Contains(t, stderr.String(), "⚠️  Skipping "+strconv.Quote(link)+": symbolic link (not followed)")
}
