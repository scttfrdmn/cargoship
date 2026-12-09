package cmd

import (
	"bytes"
	"context"
	"errors"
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
		{"a selection the manifest doesn't hold", func(j *restore.Job, _ *manifestLoader) {
			j.Selection = restore.SelectionCriteria{Hash: "h-x"}
		}, `no file with content hash "h-x" in manifest`},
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
