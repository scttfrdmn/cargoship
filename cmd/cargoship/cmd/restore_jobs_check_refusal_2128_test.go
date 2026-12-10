package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// jobRefusalCase is a job of one file, a.txt, with a.txt already at its
// destination.
func jobRefusalCase(t *testing.T) (*restore.Job, manifestLoader) {
	t.Helper()
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "a.txt"), []byte("there"), 0o600))
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}},
		Files:  []manifest.FileEntry{{Path: "/src/a.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"}}}
	job := &restore.Job{ID: "j1", S3URL: "s3://b/p/uploads/u1", Bucket: "b", OutputDir: dest,
		Selection: restore.SelectionCriteria{FilePaths: []string{"/src/a.txt"}}}
	load := func(_ context.Context, bucket, prefix, uploadID string, _ bool) (*manifest.Manifest, error) {
		if bucket != "b" || prefix != "p" || uploadID != "u1" {
			return nil, errors.New("not the job's upload")
		}
		return m, nil
	}
	return job, load
}

// TestJobRefusal pins how `restore jobs check` asks whether a job's
// download would be refused as a whole (#2128 review): with the job's
// settings, against its destination. A file there is refused by the
// default policy, and not under the restore's --overwrite or
// --skip-existing. When it can't ask, it says why, and refuses nothing.
func TestJobRefusal(t *testing.T) {
	t.Run("a file there, under the default policy", func(t *testing.T) {
		job, load := jobRefusalCase(t)
		refusal, unchecked := jobRefusal(t.Context(), job, load)
		require.NoError(t, unchecked)
		require.ErrorIs(t, refusal, manifest.ErrExistingFiles)
		entries, err := os.ReadDir(job.OutputDir)
		require.NoError(t, err)
		require.Len(t, entries, 1, "it writes nothing there")
		assert.Equal(t, "a.txt", entries[0].Name())
	})
	for _, set := range []func(*restore.Job){
		func(j *restore.Job) { j.Overwrite = true },
		func(j *restore.Job) { j.SkipExisting = true },
	} {
		job, load := jobRefusalCase(t)
		set(job)
		refusal, unchecked := jobRefusal(t.Context(), job, load)
		require.NoError(t, unchecked)
		assert.NoError(t, refusal, "the restore's policy, saved with the job")
	}

	for _, tc := range []struct {
		name string
		edit func(*restore.Job, *manifestLoader)
		want string
	}{
		{"a destination saved relative, before v0.43.0", func(j *restore.Job, _ *manifestLoader) { j.OutputDir = "out" },
			"was saved with the relative output directory"},
		{"a job file that records both policies", func(j *restore.Job, _ *manifestLoader) { j.Overwrite, j.SkipExisting = true, true },
			"records both --overwrite and --skip-existing"},
		{"an S3 URL that names no upload", func(j *restore.Job, _ *manifestLoader) { j.S3URL = "s3://b" },
			"names no upload"},
		{"a manifest it can't read", func(_ *restore.Job, l *manifestLoader) {
			*l = func(context.Context, string, string, string, bool) (*manifest.Manifest, error) {
				return nil, errors.New("access denied")
			}
		}, "load manifest: access denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, load := jobRefusalCase(t)
			tc.edit(job, &load)
			refusal, unchecked := jobRefusal(t.Context(), job, load)
			assert.NoError(t, refusal)
			require.Error(t, unchecked)
			assert.ErrorContains(t, unchecked, tc.want)
		})
	}

	// #2128 review: the download fails the same way whatever its flags, so
	// it is refused, not requested again.
	for _, sel := range []restore.SelectionCriteria{{Hash: "h-x"}, {DVCStage: "eval"}, {GitCommit: "beef"}, {}} {
		t.Run(fmt.Sprintf("a selection the manifest doesn't hold, %+v", sel), func(t *testing.T) {
			job, load := jobRefusalCase(t)
			job.Selection = sel
			refusal, unchecked := jobRefusal(t.Context(), job, load)
			assert.NoError(t, unchecked)
			require.Error(t, refusal, "refused")
			se := manifest.NewSelectiveExtractor(&manifest.Manifest{}, nil, 0)
			_, want := jobTargets(se, &manifest.Manifest{}, job)
			assert.EqualError(t, refusal, want.Error(), "the download's error")
		})
	}

	// #2128 review: two files at one path (#908), which no flag lifts.
	t.Run("two files that --flatten restores to one path", func(t *testing.T) {
		job, load := jobRefusalCase(t)
		m, err := load(t.Context(), "b", "p", "u1", false)
		require.NoError(t, err)
		m.Files = []manifest.FileEntry{{Path: "/src/x/config.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/y/config.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"}}
		job.Selection, job.Flatten = restore.SelectionCriteria{FilePaths: []string{"/src/x/config.txt", "/src/y/config.txt"}}, true
		refusal, unchecked := jobRefusal(t.Context(), job, load)
		require.NoError(t, unchecked)
		require.ErrorIs(t, refusal, manifest.ErrOutputCollision)
		assert.ErrorContains(t, refusal, "1 output path collision(s)")
		assert.False(t, flagLiftsRefusal(refusal))
	})

	t.Run("it reads the manifest as the job's --allow-relocated says", func(t *testing.T) {
		for _, allow := range []bool{false, true} {
			job, load := jobRefusalCase(t)
			job.AllowRelocated, job.Overwrite = allow, true
			var got *bool
			_, unchecked := jobRefusal(t.Context(), job, func(ctx context.Context, b, p, u string, a bool) (*manifest.Manifest, error) {
				got = &a
				return load(ctx, b, p, u, a)
			})
			require.NoError(t, unchecked)
			require.NotNil(t, got)
			assert.Equal(t, allow, *got)
		}
	})
}

// TestRequestAgain pins `restore jobs check`'s look at a job's chunks
// (#2128 review). A chunk archived again is requested again only when the
// job's download wouldn't be refused; when it would, nothing is requested.
// When it can't be asked, the check says so and requests again, as before.
// A job whose chunks aren't archived asks nothing.
func TestRequestAgain(t *testing.T) {
	refused := errors.New("refusing to restore: …")
	// #2128 review, Low 2: a refusal a flag lifts names the check's.
	for _, sentinel := range []error{manifest.ErrExistingFiles, manifest.ErrSupersededNames, manifest.ErrTwoCopies, manifest.ErrKeepCopy} {
		client := &retrievalsS3{}
		gr := s3pkg.NewGlacierRestorer(client, 1)
		job := &restore.Job{ID: "j1", Bucket: "b", ChunkKeys: []string{"c0.tar.zst"}}
		_, err := requestAgain(t.Context(), io.Discard, gr, job, s3pkg.RestoreTierStandard, func() (error, error) {
			return fmt.Errorf("%w: … re-run with --the-flag", sentinel), nil
		})
		require.ErrorIs(t, err, sentinel)
		assert.EqualError(t, err, "1 chunk(s) archived again, not requested again: its download would be refused "+
			"(no retrieval was requested): refusing to restore: … re-run with --the-flag; to lift it, pass the flag it names to "+
			"`cargoship restore jobs check j1`, which records it with the job, for its download too, and requests the retrieval again")
		assert.Empty(t, client.requested, "RestoreObject requests sent")
	}
	// #2128 review: one no flag lifts names none, beside a copies refusal too.
	collided := fmt.Errorf("%w: 1 output path collision(s), so a file would be silently lost", manifest.ErrOutputCollision)
	for _, refusal := range []error{collided, errors.Join(fmt.Errorf("%w: … re-run with --keep-copy", manifest.ErrTwoCopies), collided),
		&jobSelectionError{err: errors.New(`no file with content hash "h-x" in manifest`)}} {
		gr := s3pkg.NewGlacierRestorer(&retrievalsS3{}, 1)
		job := &restore.Job{ID: "j1", Bucket: "b", ChunkKeys: []string{"c0.tar.zst"}}
		_, err := requestAgain(t.Context(), io.Discard, gr, job, s3pkg.RestoreTierStandard, func() (error, error) {
			return refusal, nil
		})
		require.ErrorIs(t, err, refusal)
		assert.NotContains(t, err.Error(), "restore jobs check", "no flag of the check's lifts it")
	}
	for _, tc := range []struct {
		name       string
		accessible bool
		refusal    error
		unchecked  error
		asked      bool
		requested  bool
		said       string
	}{
		{name: "archived again, and the download would be refused", refusal: refused, asked: true},
		{name: "archived again, and the download wouldn't be refused", asked: true, requested: true},
		{name: "archived again, and it can't be asked", unchecked: errors.New("load manifest: access denied"), asked: true,
			requested: true, said: "couldn't check its download before requesting its retrieval again: load manifest: access denied"},
		{name: "readable", accessible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &retrievalsS3{accessible: tc.accessible}
			gr := s3pkg.NewGlacierRestorer(client, 1)
			job := &restore.Job{ID: "j1", Bucket: "b", ChunkKeys: []string{"c0.tar.zst", "c1.tar.zst"}}
			var asked bool
			var w bytes.Buffer
			report, err := requestAgain(t.Context(), &w, gr, job, s3pkg.RestoreTierStandard, func() (error, error) {
				asked = true
				return tc.refusal, tc.unchecked
			})
			assert.Equal(t, tc.asked, asked, "asked")
			if tc.refusal != nil {
				var de *downloadRefusedError
				require.ErrorAs(t, err, &de)
				assert.ErrorIs(t, err, refused)
				assert.EqualError(t, err, "2 chunk(s) archived again, not requested again: its download would be refused "+
					"(no retrieval was requested): refusing to restore: …")
				assert.Empty(t, client.requested, "RestoreObject requests sent")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, report)
			if tc.requested {
				assert.Len(t, client.requested, 2)
			} else {
				assert.Empty(t, client.requested)
			}
			if tc.said != "" {
				assert.Contains(t, w.String(), tc.said)
			} else {
				assert.Empty(t, w.String())
			}
		})
	}
}

// TestCheckFlags pins how `restore jobs check` records the flags it is given
// with a job (#2128 review, Low 2), as the restore records its own:
// --overwrite or --skip-existing replaces the job's policy,
// --newest-name-wins is added, and --keep-copy replaces the job's copies.
func TestCheckFlags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		job   restore.Job
		run   existingFileFlags
		given []string
		want  restore.Job
	}{
		{"none", restore.Job{SkipExisting: true, KeepCopies: []string{"c:/a"}}, existingFileFlags{}, nil,
			restore.Job{SkipExisting: true, KeepCopies: []string{"c:/a"}}},
		{"--overwrite replaces --skip-existing", restore.Job{SkipExisting: true}, existingFileFlags{overwrite: true},
			[]string{"--overwrite"}, restore.Job{Overwrite: true}},
		{"--skip-existing replaces --overwrite", restore.Job{Overwrite: true}, existingFileFlags{skip: true},
			[]string{"--skip-existing"}, restore.Job{SkipExisting: true}},
		{"--newest-name-wins and --keep-copy", restore.Job{Overwrite: true, KeepCopies: []string{"c:/a"}},
			existingFileFlags{newestNameWins: true, keepCopies: []string{"c:/b"}}, []string{"--newest-name-wins", "--keep-copy"},
			restore.Job{Overwrite: true, NewestNameWins: true, KeepCopies: []string{"c:/b"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.given, tc.run.given())
			job := tc.job
			tc.run.recordInto(&job)
			assert.Equal(t, tc.want, job)
		})
	}
}

// checkStore2128 is a job store of this test's alone, holding job.
func checkStore2128(t *testing.T, job *restore.Job) *restore.Store {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	require.NoError(t, store.Save(job))
	return store
}

// TestRestoreJobsCheck_FlagsNeedAPendingJob pins that the check's flags are
// recorded with one job, a pending one (#2128 review, Low 2): with no job
// ID, or a job that isn't pending, they are a usage error, before anything
// is recorded. Only a ready job's download takes them itself (#2128
// review, nit): the error says where they go for each status.
func TestRestoreJobsCheck_FlagsNeedAPendingJob(t *testing.T) {
	job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusReady, S3URL: "s3://b/p/uploads/u1", OutputDir: t.TempDir()}
	store := checkStore2128(t, job)
	jobs := []*restore.Job{job}
	for i, status := range []restore.JobStatus{restore.JobStatusComplete, restore.JobStatusFailed, restore.JobStatusDownloading} {
		other := *job
		other.ID, other.Status = fmt.Sprintf("0123456789abcde%d", i), status
		require.NoError(t, store.Save(&other))
		jobs = append(jobs, &other)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--overwrite"}, "--overwrite is recorded with one job: give its ID"},
		{[]string{"--newest-name-wins", "--keep-copy", "c:/a"}, "--newest-name-wins, --keep-copy is recorded with one job: give its ID"},
		{[]string{job.ID, "--skip-existing"}, "job 0123456789abcdef is ready, not pending: give --skip-existing to " +
			"'cargoship restore jobs download 0123456789abcdef'"},
		{[]string{"0123456789abcde0", "--overwrite"}, "job 0123456789abcde0 is complete, not pending: it is downloaded; " +
			"to restore its files again, run 'cargoship restore' with --overwrite"},
		{[]string{"0123456789abcde1", "--overwrite"}, "job 0123456789abcde1 failed, and isn't pending: a failed job isn't " +
			"downloaded again; run 'cargoship restore' again, with --overwrite, and 'cargoship restore jobs clean' removes this one"},
		{[]string{"0123456789abcde2", "--overwrite"}, "job 0123456789abcde2 is downloading, not pending: its download is " +
			"running, or was interrupted; if it was interrupted, run 'cargoship restore' again, with --overwrite"},
	} {
		c := newRestoreJobsCheckCmd()
		c.SetArgs(tc.args)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUsage)
		assert.Equal(t, ExitUsage, ExitCode(err))
		assert.EqualError(t, err, ErrUsage.Error()+": "+tc.want)
		for _, j := range jobs {
			got, err := store.Load(j.ID)
			require.NoError(t, err)
			assert.Equal(t, j, got, "nothing is recorded")
		}
	}
}

// TestRestoreJobsCheck_KeepCopyHelp pins the check's --keep-copy help
// (#2128 review, nit): the check records the flag as given, and a bad one
// is refused by the checks it makes before a retrieval and by the job's
// download, not by the check itself. The download's help is its own.
func TestRestoreJobsCheck_KeepCopyHelp(t *testing.T) {
	check := newRestoreJobsCheckCmd().Flags().Lookup("keep-copy").Usage
	assert.Contains(t, check, "Recorded with the job as given")
	assert.Contains(t, check, "the download refuses it as a usage error")
	assert.NotContains(t, check, "one that names no such copy is a usage error")
	download := newRestoreJobsDownloadCmd().Flags().Lookup("keep-copy").Usage
	assert.Contains(t, download, "one that names no such copy is a usage error")
}

// TestRecordCheckFlags pins that a pending job's check records its flags
// with the job, and says so (#2128 review, Low 2). A job saved with a
// relative output directory, before v0.43.0, can't be checked with them,
// and its download, which names a directory with --output, applies only
// its own --overwrite or --skip-existing there (#2128 review, nit).
func TestRecordCheckFlags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		run    existingFileFlags
		want   string
	}{
		{"its own directory", t.TempDir(), existingFileFlags{overwrite: true, keepCopies: []string{"c:/a"}},
			"Recorded --overwrite, --keep-copy with job 0123456789abcdef, for its check and its download.\n"},
		{"a relative directory", "out", existingFileFlags{overwrite: true, keepCopies: []string{"c:/a"}},
			"Recorded --overwrite, --keep-copy with job 0123456789abcdef. It was saved with the relative output directory " +
				"\"out\" (before v0.43.0), so its check can't make its download's checks, and its download must name a " +
				"directory with --output, where it applies only its own --overwrite or --skip-existing: give it --overwrite too.\n"},
		{"a relative directory, --skip-existing", "out", existingFileFlags{skip: true},
			"Recorded --skip-existing with job 0123456789abcdef. It was saved with the relative output directory " +
				"\"out\" (before v0.43.0), so its check can't make its download's checks, and its download must name a " +
				"directory with --output, where it applies only its own --overwrite or --skip-existing: give it --skip-existing too.\n"},
		{"a relative directory, --newest-name-wins", "out", existingFileFlags{newestNameWins: true},
			"Recorded --newest-name-wins with job 0123456789abcdef. It was saved with the relative output directory " +
				"\"out\" (before v0.43.0), so its check can't make its download's checks, and its download must name a " +
				"directory with --output.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusPendingGlacier, S3URL: "s3://b/p/uploads/u1",
				OutputDir: tc.output}
			store := checkStore2128(t, job)
			var w bytes.Buffer
			require.NoError(t, recordCheckFlags(&w, store, job, tc.run, tc.run.given()))
			assert.Equal(t, tc.want, w.String())
			got, err := store.Load(job.ID)
			require.NoError(t, err)
			want := restore.Job{}
			tc.run.recordInto(&want)
			assert.Equal(t, want.Overwrite, got.Overwrite)
			assert.Equal(t, want.SkipExisting, got.SkipExisting)
			assert.Equal(t, want.NewestNameWins, got.NewestNameWins)
			assert.Equal(t, want.KeepCopies, got.KeepCopies)
			assert.Equal(t, restore.JobStatusPendingGlacier, got.Status)
		})
	}
}

// TestFailUnliftable pins what a check does with a job whose download
// would be refused whatever its flags (#2128 review): one whose selection
// names no file of its manifest, or two of whose files restore to one path
// (#908), alone or beside a refusal a flag lifts. It marks the job failed,
// as its download would, so `restore jobs clean` removes it, and says so.
// Any other refusal, one a flag lifts, a context canceled or a destination
// it couldn't create, leaves the job pending, and adds nothing. So does two
// files at one path that rests on a probe of the destination that failed
// (manifest.ErrProbeFailed), and it says so (#2128 review).
func TestFailUnliftable(t *testing.T) {
	const failed = "; no flag lifts that, so the job is marked failed, as its download would be, and " +
		"'cargoship restore jobs clean' removes it"
	const unprobed = "; that rests on a probe of the destination that failed, so the job stays pending: check it " +
		"again once the destination can be written, or run the restore again to another destination"
	collided := fmt.Errorf("%w: 1 output path collision(s), so a file would be silently lost", manifest.ErrOutputCollision)
	twoCopies := fmt.Errorf("%w: … re-run with --keep-copy", manifest.ErrTwoCopies)
	assumed := fmt.Errorf("%w; %w, so the restore assumed it ignores case: case probe: %w", collided, manifest.ErrProbeFailed,
		os.ErrPermission)
	for _, tc := range []struct {
		name    string
		refusal error
		fails   bool
		said    string // for a job left pending
	}{
		{"a refusal a flag lifts", fmt.Errorf("%w: …", manifest.ErrExistingFiles), false, ""},
		{"a context canceled", context.Canceled, false, ""},
		{"a destination it couldn't create", fmt.Errorf("create destination directory: %w", os.ErrPermission), false, ""},
		{"a selection that names no file", &jobSelectionError{err: errors.New(`no file with content hash "h-x" in manifest`)}, true, ""},
		{"two files at one path", collided, true, ""},
		{"two files at one path, beside copies of one", errors.Join(twoCopies, collided), true, ""},
		{"two files at one path, on a probe that failed", assumed, false, unprobed},
		{"two files at one path, on a probe that failed, beside copies of one", errors.Join(twoCopies, assumed), false, unprobed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusPendingGlacier, S3URL: "s3://b/p/uploads/u1"}
			store := checkStore2128(t, job)
			refused := &downloadRefusedError{job: job.ID, frozen: 1, refusal: tc.refusal}
			said := failUnliftable(store, job, refused)
			got, err := store.Load(job.ID)
			require.NoError(t, err)
			if !tc.fails {
				assert.Equal(t, tc.said, said)
				assert.Equal(t, restore.JobStatusPendingGlacier, got.Status, "the job stays pending")
				assert.Empty(t, got.Error)
				return
			}
			assert.Equal(t, failed, said)
			assert.Equal(t, restore.JobStatusFailed, got.Status)
			assert.Equal(t, tc.refusal.Error(), got.Error, "the download's error")
			assert.NotContains(t, refused.Error(), "restore jobs check", "no flag of the check's lifts it")
		})
	}
}
