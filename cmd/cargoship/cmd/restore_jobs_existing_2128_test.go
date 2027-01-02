package cmd

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestJobExisting pins the existing-file policy a job's download applies
// (#2128): its own --overwrite or --skip-existing when it passes one, else
// the one saved with the job, else the default, which refuses. A job that
// records both, which only an edit of its file can, needs a flag of the
// download's own, and is a usage error without one. #2128 review, Low 1: the
// job's applies only to its own directory; a download with --output naming
// another applies only its own flags there.
func TestJobExisting(t *testing.T) {
	overwrite := &restore.Job{ID: "j1", Overwrite: true}
	skip := &restore.Job{ID: "j1", SkipExisting: true}
	both := &restore.Job{ID: "j1", Overwrite: true, SkipExisting: true}
	for _, tc := range []struct {
		name  string
		job   *restore.Job
		run   existingFileFlags
		own   bool // the download writes to the job's own directory
		want  manifest.ExistingFilePolicy
		saved bool
	}{
		{"a job saved before v0.52.0, or by a restore with neither", &restore.Job{ID: "j1"}, existingFileFlags{}, true, manifest.ExistingRefuse, false},
		{"the restore's --overwrite", overwrite, existingFileFlags{}, true, manifest.ExistingOverwrite, true},
		{"the restore's --skip-existing", skip, existingFileFlags{}, true, manifest.ExistingSkip, true},
		{"the download's --overwrite, for a job with neither", &restore.Job{ID: "j1"}, existingFileFlags{overwrite: true}, true, manifest.ExistingOverwrite, false},
		{"the download's --skip-existing, for a job with neither", &restore.Job{ID: "j1"}, existingFileFlags{skip: true}, true, manifest.ExistingSkip, false},
		{"the download's --skip-existing replaces the restore's --overwrite", overwrite, existingFileFlags{skip: true}, true, manifest.ExistingSkip, false},
		{"the download's --overwrite replaces the restore's --skip-existing", skip, existingFileFlags{overwrite: true}, true, manifest.ExistingOverwrite, false},
		{"the download's flag decides for a job that records both", both, existingFileFlags{skip: true}, true, manifest.ExistingSkip, false},
		{"the restore's --overwrite, in another directory", overwrite, existingFileFlags{}, false, manifest.ExistingRefuse, false},
		{"the restore's --skip-existing, in another directory", skip, existingFileFlags{}, false, manifest.ExistingRefuse, false},
		{"the download's --overwrite, in another directory", skip, existingFileFlags{overwrite: true}, false, manifest.ExistingOverwrite, false},
		{"a job that records both, in another directory", both, existingFileFlags{}, false, manifest.ExistingRefuse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, saved, err := jobExisting(tc.job, tc.run, tc.own)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.saved, saved, "saved")
		})
	}
	t.Run("a job that records both, with no flag", func(t *testing.T) {
		_, _, err := jobExisting(both, existingFileFlags{}, true)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUsage)
		assert.ErrorContains(t, err, "job j1 records both --overwrite and --skip-existing")
	})
}

// TestJobOwnOutput pins which directory is a job's own (#2128 review, Low
// 1): the one saved with it, however a path to it ends, and no other.
func TestJobOwnOutput(t *testing.T) {
	dir := t.TempDir()
	job := &restore.Job{OutputDir: dir}
	assert.True(t, jobOwnOutput(job, dir))
	assert.True(t, jobOwnOutput(job, dir+string(filepath.Separator)))
	assert.True(t, jobOwnOutput(job, filepath.Join(dir, "sub", "..")))
	assert.False(t, jobOwnOutput(job, filepath.Join(dir, "sub")))
	assert.False(t, jobOwnOutput(job, t.TempDir()))
	assert.False(t, jobOwnOutput(&restore.Job{OutputDir: "out"}, filepath.Join(dir, "out")),
		"a relative directory, saved before v0.43.0, is no directory's")
}

// TestSavedPolicyLine pins what a job's download says when it applies the
// policy saved with the job (#2128 review, Low 1).
func TestSavedPolicyLine(t *testing.T) {
	job := &restore.Job{ID: "j1"}
	assert.Equal(t, "⚠️  Files already in /out are replaced: job j1 was saved with --overwrite (pass --skip-existing to keep them).\n",
		savedPolicyLine(job, manifest.ExistingOverwrite, "/out"))
	assert.Equal(t, "Files already in /out are kept: job j1 was saved with --skip-existing (pass --overwrite to replace them).\n",
		savedPolicyLine(job, manifest.ExistingSkip, "/out"))
}

// TestRestoreJobsDownload_BothPoliciesRecorded pins that the download of a
// job whose file records both policies, with no flag of its own, is a usage
// error before the job is touched: it stays ready, and nothing is read.
func TestRestoreJobsDownload_BothPoliciesRecorded(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusReady, S3URL: "s3://b/p/uploads/u1",
		UploadID: "u1", Prefix: "p",
		OutputDir: t.TempDir(), Overwrite: true, SkipExisting: true}
	require.NoError(t, store.Save(job))

	c := newRestoreJobsDownloadCmd()
	c.SetArgs([]string{job.ID})
	c.SilenceUsage, c.SilenceErrors = true, true
	err = c.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
	assert.Equal(t, ExitUsage, ExitCode(err))
	got, err := store.Load(job.ID)
	require.NoError(t, err)
	assert.Equal(t, restore.JobStatusReady, got.Status, "the job isn't touched")
}

// TestJobTargets pins the files a job's download restores, which `restore
// jobs check` asks about before it requests a retrieval again (#2128
// review): those its restore selected, by hash, DVC stage, commit or path.
func TestJobTargets(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, SourcePath: "/src",
		GitMetadata: &manifest.GitMetadata{Commit: "c0ffee"},
		Files: []manifest.FileEntry{
			{Path: "/src/a.txt", ContentHash: "h-a", DVCMetadata: &manifest.DVCMetadata{Stage: "train"}},
			{Path: "/src/b.txt", ContentHash: "h-b"},
		}}
	for _, tc := range []struct {
		name string
		sel  restore.SelectionCriteria
		want []string
		err  string
	}{
		{"by hash", restore.SelectionCriteria{Hash: "h-b"}, []string{"/src/b.txt"}, ""},
		{"by DVC stage", restore.SelectionCriteria{DVCStage: "train"}, []string{"/src/a.txt"}, ""},
		{"by commit", restore.SelectionCriteria{GitCommit: "c0ffee"}, []string{"/src/a.txt", "/src/b.txt"}, ""},
		{"by path", restore.SelectionCriteria{FilePaths: []string{"/src/a.txt"}}, []string{"/src/a.txt"}, ""},
		{"a hash it doesn't hold", restore.SelectionCriteria{Hash: "h-x"}, nil, `no file with content hash "h-x" in manifest`},
		{"a stage it doesn't hold", restore.SelectionCriteria{DVCStage: "eval"}, nil, `no files found for DVC stage "eval"`},
		{"a commit it doesn't hold", restore.SelectionCriteria{GitCommit: "beef"}, nil, `no files found for git commit "beef"`},
		{"no selection", restore.SelectionCriteria{}, nil, "no selection criteria in job j1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := manifest.NewSelectiveExtractor(m, nil, 0)
			got, err := jobTargets(se, m, &restore.Job{ID: "j1", Selection: tc.sel})
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestJob_ExistingPolicyJSON pins how a job records the restore's policy
// (#2128): under its own keys, and only when it was given, so a job saved
// with neither reads as one saved before v0.52.0.
func TestJob_ExistingPolicyJSON(t *testing.T) {
	for _, tc := range []struct {
		job  restore.Job
		key  string
		none string
	}{
		{restore.Job{Overwrite: true}, `"overwrite":true`, `"skip_existing"`},
		{restore.Job{SkipExisting: true}, `"skip_existing":true`, `"overwrite"`},
	} {
		data, err := json.Marshal(tc.job)
		require.NoError(t, err)
		assert.Contains(t, string(data), tc.key)
		assert.NotContains(t, string(data), tc.none)
	}
	data, err := json.Marshal(restore.Job{})
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"overwrite"`)
	assert.NotContains(t, string(data), `"skip_existing"`)
}
