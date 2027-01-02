//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// interruptedTrackedSync is interruptedThirdVersion for a sync that records
// deletions: before it runs, gone is moved out of the source, and the run
// records it deleted. set changes the run's config further. It returns the
// source, the upload, and where gone was moved to ("" for none).
func interruptedTrackedSync(t *testing.T, e *uploadEmulator, prefix, gone string,
	set func(*pipeline.PipelineConfig)) (src, id, held string) {
	t.Helper()
	v := newTwoVersions(t, e, prefix)
	changed := rewriteVersion(t, v.src, "v3")
	var deleted []string
	if gone != "" {
		root, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v.root)
		require.NoError(t, err)
		for _, f := range root.Files {
			if filepath.Base(f.Path) == gone {
				deleted = append(deleted, f.Path)
			}
		}
		require.Len(t, deleted, 1, "the first version stores %s", gone)
		held = filepath.Join(t.TempDir(), gone)
		require.NoError(t, os.Rename(filepath.Join(v.src, gone), held))
	}
	id = fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, v.src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		cfg.TrackDeletes, cfg.SyncCycle = new(true), resume.CycleSync
		cfg.DeletedPaths = deleted
		if set != nil {
			set(cfg)
		}
	})
	partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err, "the resume must find the partial manifest, whose deletions it replaces")
	require.ElementsMatch(t, deleted, partial.DeletedPaths)
	return v.src, id, held
}

// TestResumes_TheDeletionsWorkedOutAgainAreRecorded pins #1959 review round
// 2 (High). A resume of a sync that records deletions works them out again
// against the source as it is now, but one that found its partial manifest
// kept the interrupted run's: the builder it continued from recorded them,
// and the new ones were set only on a builder made afresh. A deletion undone
// since was still recorded, so the file dropped out of the version though
// the source has it, and an unchanged file of the version before renamed
// since kept its old name. A restore is now the source as it is.
func TestResumes_TheDeletionsWorkedOutAgainAreRecorded(t *testing.T) {
	const name = "f2500.dat" // unchanged since the first version
	for _, rc := range replanResumes {
		t.Run(rc.name+", a deletion undone since", func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-undone-1959-%d", time.Now().UnixNano())
			src, id, held := interruptedTrackedSync(t, e, prefix, name, nil)
			require.NoError(t, os.Rename(held, filepath.Join(src, name)))

			out, err := rc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			assert.Empty(t, m.DeletedPaths, "the source has the file again")
			assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the file restores")
		})
		t.Run(rc.name+", a file of the version before renamed since", func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-renamed-1959-%d", time.Now().UnixNano())
			src, id, _ := interruptedTrackedSync(t, e, prefix, "", nil)
			require.NoError(t, os.Rename(filepath.Join(src, name), filepath.Join(src, "r-"+name)))

			out, err := rc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			got := restoredTree(t, e, prefix, id)
			_, has := got[name]
			assert.False(t, has, "the old name is recorded deleted")
			assert.Equal(t, snapshotTree(t, src), got, "a restore is the source as it is")
		})
	}
}

// TestResumes_AStateFromBeforeKeepsItsDeletions pins tracksDeletes' rule
// (#1959 review rounds 2 and 3). A state saved before v0.52.0 records no
// TrackDeletes. One that records deletions is a sync's that tracks them, and
// a resume works them out again as for one that says so. Taken as a sync's
// that doesn't, it worked out none, and since the deletions worked out again
// replace the partial manifest's, a restore brought the deleted file back.
// #3170: such a state recorded no cycle either, which resume.LoadState now
// refuses, so this one records its cycle and no TrackDeletes.
func TestResumes_AStateFromBeforeKeepsItsDeletions(t *testing.T) {
	const name = "f2500.dat" // unchanged since the first version
	for _, rc := range replanResumes {
		t.Run(rc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-legacy-1959-%d", time.Now().UnixNano())
			src, id, _ := interruptedTrackedSync(t, e, prefix, name, func(cfg *pipeline.PipelineConfig) {
				cfg.TrackDeletes = nil
			})
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Nil(t, st.Settings.TrackDeletes, "a state saved before v0.52.0")
			require.Len(t, st.Settings.DeletedPaths, 1)

			out, err := rc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			assert.Equal(t, st.Settings.DeletedPaths, m.DeletedPaths, "the deletion is kept")
			got := restoredTree(t, e, prefix, id)
			_, has := got[name]
			assert.False(t, has, "the deleted file doesn't restore")
			assert.Equal(t, snapshotTree(t, src), got, "a restore is the source as it is")
		})
	}
}

// TestUpload_ResumeWithNothingLeftSaysWhatTheSourceHas pins #1959 review
// round 3's condition on keeping nothingToResume: an `upload --resume
// --incremental` whose files are as the version it builds on has them has
// nothing to upload, and when some of them are gone from the source too,
// which an incremental upload records no deletion of, its message says so,
// rather than that the files are all as they were. It names the interrupted
// upload for `cargoship delete`, and removes the state.
func TestUpload_ResumeWithNothingLeftSaysWhatTheSourceHas(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("resume-none-left-1959-%d", time.Now().UnixNano())
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	base := e.newUploadID(t, prefix)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, base)
	require.NoError(t, err)
	var files []string
	for i := 0; i < 2*interruptedFiles/3; i++ {
		files = append(files, fmt.Sprintf("f%04d.dat", i))
	}
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, base
		cfg.IncludeOnlyFiles = files // as base has them
		cfg.DatasetID, cfg.VersionOrdinal = m.DatasetID, 2
		cfg.AllowMixedRoots = new(bool)
	})
	for _, f := range files[:3] {
		require.NoError(t, os.Remove(filepath.Join(src, f)))
	}

	out, err := e.upload(t, src, prefix, "--resume", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, base))
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "upload "+id+", the upload this run resumes, has nothing left to upload")
	assert.ErrorContains(t, err, "the files it was uploading that the source still has are as they were, and an "+
		"incremental upload records no deletion of the 3 files the source no longer has")
	assert.ErrorContains(t, err, "`cargoship delete s3://"+e.bucket+"/"+prefix+"/uploads/"+id+"`")
	_, serr := resume.LoadState(id)
	assert.Error(t, serr, "its state is removed")
}

// loseOverTheCap deletes 1,600 of the 3,000 files of the version an
// interruptedTrackedSync builds on, 53%: the 1,000 the interrupted run left
// as they were and 600 of the 2,000 it was storing. One already gone, such
// as the file the interrupted run recorded deleted, stays gone.
func loseOverTheCap(t *testing.T, src string) {
	t.Helper()
	for i := 600; i < interruptedFiles; i++ {
		if i >= 1200 && i < 2000 {
			continue
		}
		if err := os.Remove(filepath.Join(src, fmt.Sprintf("f%04d.dat", i))); !errors.Is(err, fs.ErrNotExist) {
			require.NoError(t, err)
		}
	}
}

// TestResumes_DeletionsOverTheCapAreRefused pins the guard of #1959 review
// round 2. The deletions a resume works out again are held to the guard the
// sync ran with (#1450), which its state saves: over the cap, the resume
// exits 1 before it stores or deletes anything, and keeps its state. It
// recorded them, which a later prune turns into deleted data.
//
// Round 3: the refusal says to run the resume again once the source is
// right, and, if the deletions are real, to clear the upload away, its
// stored objects with `cargoship delete` too, and run the sync again with a
// higher cap.
//
// Approval nit: a state saved before v0.52.0 records no cap, so the default
// applies, and the refusal says so: the sync may have run with another cap.
// #3170: such a state recorded no cycle either, which resume.LoadState now
// refuses, so this one records its cycle and no TrackDeletes.
func TestResumes_DeletionsOverTheCapAreRefused(t *testing.T) {
	againBy := map[string]func(id string) string{
		"cargoship resume":       func(id string) string { return "`cargoship resume " + id + "`" },
		"create upload --resume": func(string) string { return "the same `cargoship create upload --resume` command" },
	}
	for _, rc := range replanResumes {
		for _, sc := range []struct {
			name, gone string
			set        func(*pipeline.PipelineConfig)
			over, not  string // the cap the refusal names, and what it mustn't say
			rerun      string // the run it says to run again with a higher cap
		}{
			{"the default cap", "", nil, "(54%, over the 50% cap the sync ran with)", "over the default", "`cargoship sync`"},
			{"a state saved before v0.52.0", "f2500.dat", func(cfg *pipeline.PipelineConfig) {
				cfg.TrackDeletes = nil
			}, "(54%, over the default 50% cap; a resume state saved before v0.52.0 doesn't record the cap the sync " +
				"ran with)", "over the 50% cap the sync ran with", "`cargoship sync`"},
		} {
			t.Run(rc.name+", "+sc.name, func(t *testing.T) {
				require.Contains(t, againBy, rc.name)
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("resume-cap-1959-%d", time.Now().UnixNano())
				src, id, _ := interruptedTrackedSync(t, e, prefix, sc.gone, sc.set)
				st, err := resume.LoadState(id)
				require.NoError(t, err)
				if sc.set != nil {
					require.Nil(t, st.Settings.TrackDeletes, "a state saved before v0.52.0")
					require.Zero(t, st.Settings.MaxDeletePercent, "which records no cap")
				}
				before := e.keys(t, prefix+"/uploads/"+id)
				loseOverTheCap(t, src)

				out, err := rc.resume(t, e, src, prefix, id)
				require.Error(t, err, out)
				assert.NotEqual(t, ExitUsage, ExitCode(err), "%v", err)
				var over *manifest.DeletionCapError
				assert.ErrorAs(t, err, &over)
				assert.ErrorContains(t, err, "upload "+id+" would record 1600 of the 3000 files of upload "+
					st.Settings.PreviousUploadID+", the version it builds on, deleted "+sc.over)
				assert.NotContains(t, err.Error(), sc.not)
				assert.ErrorContains(t, err, "Check the source, then run "+againBy[rc.name](id)+" again; nothing was "+
					"stored or deleted, and the resume state is kept")
				assert.ErrorContains(t, err, "remove the upload's resume state with `cargoship resume clean "+id+"`, "+
					"delete what it stored with `cargoship delete s3://"+e.bucket+"/"+prefix+"/uploads/"+id+"` once "+
					"nothing under it has been written for 15 minutes")
				assert.ErrorContains(t, err, "run "+sc.rerun+" again with a higher --max-delete-percent")
				assert.ElementsMatch(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing is stored or deleted")
				_, serr := resume.LoadState(id)
				assert.NoError(t, serr, "the local resume state is kept")
			})
		}
	}
}

// interruptedOnUnhashed is interruptedThirdVersion on a second version
// uploaded with --no-file-checksums, which records no MD5 of its files, as
// one written before #987 doesn't. It returns the source, the upload, and
// the version it builds on.
func interruptedOnUnhashed(t *testing.T, e *uploadEmulator, prefix string) (src, id, parent string) {
	t.Helper()
	ctx := context.Background()
	src = interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	root := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, root)
	require.NoError(t, err)

	rewriteVersion(t, src, "v2")
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, root),
		"--direct-upload=false", "--no-file-checksums")
	require.NoError(t, err)
	parent = e.newUploadID(t, prefix, root)

	changed := rewriteVersion(t, src, "v3")
	id = fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
		cfg.AllowMixedRoots = new(bool)
	})
	return src, id, parent
}

// TestResumes_AChangeOnlyAChecksumFoundIsStored pins keptPlanned's rule
// (#1959 review round 1): a file the interrupted run planned that the source
// still has stays in the plan made again. Against a version that records no
// MD5 of it, that plan compares by size and modification time, so it misses
// a change only `sync --checksum` found; left out, the version would keep
// the copy of the version before. A mutant that ignored the interrupted
// plan's files survived every pin (review round 2).
func TestResumes_AChangeOnlyAChecksumFoundIsStored(t *testing.T) {
	for _, rc := range replanResumes {
		t.Run(rc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-checksum-1959-%d", time.Now().UnixNano())
			src, id, parent := interruptedOnUnhashed(t, e, prefix)
			ctx := context.Background()
			partial, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			stored := map[string]bool{}
			for _, fe := range partial.Files {
				if fe.S3Key != "" {
					stored[filepath.Base(fe.Path)] = true
				}
			}
			prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, parent)
			require.NoError(t, err)
			// The dataset as of the version it builds on, which the plan made
			// again compares with.
			merged, err := manifest.ResolveEffective(ctx, prev, func(fctx context.Context, uid string) (*manifest.Manifest, error) {
				return manifest.DownloadFromS3(fctx, e.s3, e.bucket, prefix, uid)
			})
			require.NoError(t, err)
			var name string
			var entry manifest.FileEntry
			for _, fe := range merged.Files {
				if base := filepath.Base(fe.Path); !stored[base] && strings.Contains(fe.S3Key, "/"+parent+"/") {
					name, entry = base, fe
					break
				}
			}
			require.NotEmpty(t, name, "a file the interrupted run planned and didn't store, of the version before")
			require.Empty(t, entry.ContentHash, "the plan compares by size and modification time")
			fi, err := os.Stat(filepath.Join(src, name))
			require.NoError(t, err)
			require.Equal(t, entry.Size, fi.Size(), "its new content is the same size")
			// Its modification time as the version before records it: only
			// its content says it changed.
			require.NoError(t, os.Chtimes(filepath.Join(src, name), entry.ModTime, entry.ModTime))

			out, err := rc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			got := restoredTree(t, e, prefix, id)
			want, err := os.ReadFile(filepath.Join(src, name))
			require.NoError(t, err)
			assert.Equal(t, string(want), got[name], "the content the interrupted run planned to store")
		})
	}
}
