package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// refusedJob3170 saves job in a job store of the test's own, then rewrites
// its file without upload_id, which every job records, so that a read
// refuses it (#3170). It returns the store, the file and its bytes.
func refusedJob3170(t *testing.T, job *restore.Job) (*restore.Store, string, []byte) {
	t.Helper()
	store := checkStore2128(t, job)
	dir, err := restore.DefaultStoreDir()
	require.NoError(t, err)
	path := filepath.Join(dir, job.ID+".json")
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	delete(m, "upload_id")
	data, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err = store.Load(job.ID)
	require.ErrorContains(t, err, "records no upload_id", "a read refuses the job")
	return store, path, data
}

// TestDownloadFailed_SaysAJobItDidntSave pins #3170's review, round 3, item
// 3: a download that failed, or was refused, saved its job failed, or ready
// for a retry, and discarded the save's error. Save keeps a job file its
// read refuses as it is (#3170), so such a job was left as it was on disk,
// and nothing said so. The download's error says so now, after its own,
// with the kept file, its way on, and the status the job wasn't saved with.
func TestDownloadFailed_SaysAJobItDidntSave(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		want   error
		status restore.JobStatus
	}{
		{"a download that failed", errors.New("boom"), nil, restore.JobStatusFailed},
		{"a download a flag lifts", fmt.Errorf("%w: …", manifest.ErrExistingFiles), manifest.ErrExistingFiles,
			restore.JobStatusReady},
		{"a --keep-copy that names no copy", fmt.Errorf("%w: --keep-copy c:/a names no copy", manifest.ErrKeepCopy),
			ErrUsage, restore.JobStatusReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusDownloading,
				S3URL: "s3://b/p/uploads/u1", UploadID: "u1", Prefix: "p", OutputDir: t.TempDir()}
			store, path, before := refusedJob3170(t, job)
			checkUnsaved3170(t, downloadFailed(store, job, tc.err), tc.want, tc.status, path, before)
		})
	}
}

// TestManifestLoadFailed_SaysAJobItDidntSave is
// TestDownloadFailed_SaysAJobItDidntSave for a download whose manifest
// won't load: the job is saved failed, or ready for --allow-relocated.
func TestManifestLoadFailed_SaysAJobItDidntSave(t *testing.T) {
	relocated := &manifest.UploadIDMismatchError{Requested: "u1", Recorded: "u2", Location: "s3://b/p/manifest.json"}
	for _, tc := range []struct {
		name   string
		err    error
		status restore.JobStatus
	}{
		{"a manifest that won't load", errors.New("access denied"), restore.JobStatusFailed},
		{"a manifest of another upload", relocated, restore.JobStatusReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusDownloading,
				S3URL: "s3://b/p/uploads/u1", UploadID: "u1", Prefix: "p", OutputDir: t.TempDir()}
			store, path, before := refusedJob3170(t, job)
			err := manifestLoadFailed(store, job, tc.err)
			checkUnsaved3170(t, err, tc.err, tc.status, path, before)
			assert.Contains(t, err.Error(), "load manifest: "+tc.err.Error())
		})
		t.Run(tc.name+", saved", func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusDownloading,
				S3URL: "s3://b/p/uploads/u1", UploadID: "u1", Prefix: "p", OutputDir: t.TempDir()}
			store := checkStore2128(t, job)
			err := manifestLoadFailed(store, job, tc.err)
			assert.EqualError(t, err, "load manifest: "+tc.err.Error())
			got, lerr := store.Load(job.ID)
			require.NoError(t, lerr)
			assert.Equal(t, tc.status, got.Status)
		})
	}
}

// checkUnsaved3170 checks err, a download's, says the job wasn't saved as
// status, as its job file, path, which a read refuses, is kept with the
// bytes it held before: it is want's, when given, and the kept file's,
// with its path and its way on.
func checkUnsaved3170(t *testing.T, err, want error, status restore.JobStatus, path string, before []byte) {
	t.Helper()
	require.Error(t, err)
	if want != nil {
		assert.ErrorIs(t, err, want, "the download's own error")
	}
	require.ErrorIs(t, err, keep.ErrKept, "the save's error, not discarded")
	assert.ErrorIs(t, err, restore.ErrIncompleteJob)
	assert.Contains(t, err.Error(), "couldn't be saved as "+string(status))
	assert.Contains(t, err.Error(), path, "it names the file")
	way := floor.WayOn(err)
	require.NotEmpty(t, way, "it gives a way on")
	assert.Contains(t, err.Error(), way)
	after, rerr := os.ReadFile(path) // #nosec G304 -- the test's own job file
	require.NoError(t, rerr)
	assert.Equal(t, string(before), string(after), "the job file is kept as it was")
}
