//go:build integration

package cmd

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_ResumeWithNothingToResumeSaysSo pins #1439: `upload --resume`
// with no interrupted upload of the source to the destination started a new
// upload without a word. It still starts one, since the docs make --resume safe
// in a retry loop (recovery.md, exit-codes.md), and now says so.
func TestUpload_ResumeWithNothingToResumeSaysSo(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)

	out, err := e.upload(t, src, "resume-nothing", "--resume")
	require.NoError(t, err)
	assert.Contains(t, out, "--resume: no interrupted upload of", "a --resume that resumes nothing must say so")
	assert.Contains(t, out, "starting a new upload")
	assert.Len(t, e.manifestsUnder(t, "resume-nothing"), 1)
}

// TestUpload_ResumeRefusesAnotherShardCount pins #1439: a resume keeps the
// shard count the upload started with, since its stored chunks and partial
// manifest are laid out for it; a --shard-count that disagrees is a usage error.
func TestUpload_ResumeRefusesAnotherShardCount(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	const id = "20261203-shardsc1"
	require.NoError(t, resume.SaveState(&resume.UploadState{
		UploadID: id, StartTime: time.Now(), LastSave: time.Now(),
		SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix("resume-shards"), Region: testRegion,
		ShardCount: 4, TotalFiles: 3, CompletedFiles: 1,
		Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeChunked},
	}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	_, err = e.upload(t, src, "resume-shards", "--resume", "--shard-count", "9")
	require.Error(t, err, "a --shard-count other than the upload's must be refused")
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--shard-count")
	assert.Empty(t, e.keys(t, "resume-shards"))

	// The same count, or none, resumes it with the upload's count.
	_, err = e.upload(t, src, "resume-shards", "--resume", "--shard-count", "4")
	require.NoError(t, err)
	ms := e.manifestsUnder(t, "resume-shards")
	require.Len(t, ms, 1)
	assert.Equal(t, id, ms[0].UploadID)
	assert.Equal(t, 4, ms[0].ShardCount)
}
