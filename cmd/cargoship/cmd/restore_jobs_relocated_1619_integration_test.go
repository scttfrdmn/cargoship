//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// freeze rewrites each of keys in GLACIER, and returns a func that writes
// them back in STANDARD, as a completed retrieval makes them readable. The
// emulator doesn't model retrieval, and refuses a GET of a GLACIER object.
func (e *uploadEmulator) freeze(t *testing.T, keys ...string) (thaw func()) {
	t.Helper()
	ctx := context.Background()
	bodies := make(map[string][]byte, len(keys))
	put := func(k string, sc s3types.StorageClass) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(bodies[k]), StorageClass: sc})
		require.NoError(t, err)
	}
	for _, k := range keys {
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		bodies[k], err = io.ReadAll(out.Body)
		require.NoError(t, err)
		require.NoError(t, out.Body.Close())
		put(k, s3types.StorageClassGlacier)
	}
	return func() {
		for _, k := range keys {
			put(k, s3types.StorageClassStandard)
		}
	}
}

// onlyJob returns the one job in the test's job store.
func onlyJob(t *testing.T) (*restore.Store, *restore.Job) {
	t.Helper()
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	jobs, err := store.List()
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	return store, jobs[0]
}

// relocatedCopy uploads an archive under prefix and copies it to another
// upload ID, whose manifest still records the original's (#1426). It returns
// the copy's URL, its chunk keys and its files.
func (e *uploadEmulator) relocatedCopy(t *testing.T, prefix string) (url string, chunks, files []string) {
	t.Helper()
	m, _ := e.uploadChunked(t, prefix)
	url = e.copyUploadAs(t, prefix, m.UploadID, copiedUploadID)
	chunks = chunkKeysOf(e.keys(t, prefix+"/uploads/"+copiedUploadID))
	require.NotEmpty(t, chunks)
	return url, chunks, allFilePaths(m)
}

// TestRestoreJobsDownload_RelocatedCopy pins #1619: restore --allow-relocated
// of a copied upload in GLACIER saved its job without the flag, so `restore
// jobs download` refused the copy, with a hint to re-run with
// --allow-relocated, a flag it didn't have, and marked the job failed after
// the retrieval was paid for. The job keeps the flag now.
func TestRestoreJobsDownload_RelocatedCopy(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	url, chunks, _ := e.relocatedCopy(t, "relocated-job-1619")
	thaw := e.freeze(t, chunks...)
	proxy := newGlacierProxy(t) // answers RestoreObject, which the emulator doesn't model
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", "--allow-relocated")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	require.Positive(t, proxy.restores.Load(), "the retrieval is requested")

	// The retrieval completes.
	thaw()
	store, job := onlyJob(t)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.NoError(t, err, "the download must repeat the restore, --allow-relocated included:\n%s", out)
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusComplete, job.Status)
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.NotEmpty(t, entries, "files are restored")
}

// TestRestoreJobsDownload_AllowRelocatedFlag: a job saved before #1619
// doesn't record --allow-relocated. Its download is refused with a hint to
// use the flag, which `restore jobs download` now has, and stays ready for
// that run rather than being marked failed.
func TestRestoreJobsDownload_AllowRelocatedFlag(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const prefix = "relocated-old-job-1619"
	url, chunks, files := e.relocatedCopy(t, prefix)
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	dest := t.TempDir()
	job := &restore.Job{ID: "b4e3d2c1f0a9b8c7", Status: restore.JobStatusReady, S3URL: url, OutputDir: dest,
		Prefix: prefix, UploadID: copiedUploadID, Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
		ChunkKeys: chunks, Selection: restore.SelectionCriteria{FilePaths: files}, CreatedAt: time.Now()}
	require.NoError(t, store.Save(job))

	out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "--allow-relocated")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "a refused copy leaves the job ready for a run with the flag: %s", job.Error)

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--allow-relocated")
	require.NoError(t, err, out)
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusComplete, job.Status)
	assert.True(t, strings.Contains(out, "copied") || strings.Contains(out, "relocated") || strings.Contains(out, "records"), out)
	entries, err := os.ReadDir(filepath.Clean(dest))
	require.NoError(t, err)
	assert.NotEmpty(t, entries)
}
