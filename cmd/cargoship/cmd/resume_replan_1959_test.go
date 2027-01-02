package cmd

import (
	"context"
	"errors"
	"fmt"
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

// TestKeptPlanned pins the rule of #1959 review round 1 in keptPlanned
// itself: the files the interrupted run planned stay in the plan made again
// while they are regular files under the root, since that plan misses a
// change only `sync --checksum` found. A mutant that ignored them survived
// (review round 2).
func TestKeptPlanned(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.dat", "b.dat", "c.dat"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(root, "a.dat"), filepath.Join(root, "link.dat")))
	for _, tc := range []struct {
		name            string
		planned, before []string
		want            []string
	}{
		{"nothing planned", nil, nil, []string{}},
		{"the plan made now", []string{"c.dat", "a.dat"}, nil, []string{"a.dat", "c.dat"}},
		{"the interrupted plan's files still there", []string{"c.dat"}, []string{"b.dat", "a.dat"},
			[]string{"a.dat", "b.dat", "c.dat"}},
		{"in both, once", []string{"a.dat"}, []string{"a.dat"}, []string{"a.dat"}},
		{"one gone", nil, []string{"gone.dat", "b.dat"}, []string{"b.dat"}},
		{"not regular files", nil, []string{"dir", "link.dat"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, keptPlanned(tc.planned, tc.before, root))
		})
	}
}

// TestDeletedSince pins what a resume that tracks deletes records deleted
// (#1959 review round 1): the files of the version's merged chain the tree
// doesn't have, by their full paths, sorted. Round 2: the guard sync applies
// to them refuses deletions over its cap, and every file gone.
func TestDeletedSince(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	entry := func(name string) manifest.FileEntry {
		return manifest.FileEntry{Path: filepath.ToSlash(filepath.Join(root, name)), Size: 1, ModTime: time.Now()}
	}
	prev := &manifest.Manifest{UploadID: "20261207-prev", SourcePath: filepath.ToSlash(root),
		Files: []manifest.FileEntry{entry("c.dat"), entry("a.dat"), entry("b.dat"), entry("d.dat")}}
	for _, name := range []string{"a.dat", "new.dat"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600))
	}
	d, err := deletedSince(ctx, prev, nil, root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{entry("b.dat").Path, entry("c.dat").Path, entry("d.dat").Path}, d.list())
	assert.Equal(t, 2, d.scanned)

	var capped *manifest.DeletionCapError
	require.ErrorAs(t, d.check(manifest.DeletionGuard{}, root), &capped, "3 of 4 is over the default cap")
	assert.Equal(t, manifest.DefaultMaxDeletePercent, capped.MaxPercent)
	assert.NoError(t, d.check(manifest.DeletionGuard{MaxDeletePercent: 80}, root), "under a cap of 80%")

	empty := t.TempDir()
	e, err := deletedSince(ctx, &manifest.Manifest{UploadID: prev.UploadID, SourcePath: filepath.ToSlash(empty),
		Files: []manifest.FileEntry{{Path: filepath.ToSlash(filepath.Join(empty, "a.dat")), Size: 1}}}, nil, empty, nil)
	require.NoError(t, err)
	var none *manifest.EmptySourceError
	assert.ErrorAs(t, e.check(manifest.DeletionGuard{}, empty), &none)
	assert.NoError(t, e.check(manifest.DeletionGuard{AllowEmptySource: true, MaxDeletePercent: 100}, empty))

	var nothing *sinceDeletions
	assert.Nil(t, nothing.list(), "a resume that doesn't track deletes records none")

	_, err = deletedSince(ctx, &manifest.Manifest{UploadID: "20261207-next", PreviousManifestID: "20261207-gone",
		SyncType: manifest.SyncTypeIncremental}, func(context.Context, string) (*manifest.Manifest, error) {
		return nil, errors.New("refused")
	}, root, nil)
	assert.ErrorContains(t, err, "read the versions upload 20261207-next builds on")
}

// TestSortedCopy pins sortedCopy: sorted, a copy, and nil for none, so a
// plan with no deletions compares equal to a state that saved none.
func TestSortedCopy(t *testing.T) {
	assert.Nil(t, sortedCopy(nil))
	assert.Nil(t, sortedCopy([]string{}))
	in := []string{"b", "c", "a"}
	assert.Equal(t, []string{"a", "b", "c"}, sortedCopy(in))
	assert.Equal(t, []string{"b", "c", "a"}, in, "the input is left as it was")
}

// TestNothingLeftError pins the refusal's message (#1959 review rounds 1
// and 2): what the source lacks, the command to run again once the volume
// is mounted, that the state is kept, and the way on. A version that
// tracks deletes says how many files of the version before are gone, and to
// run the sync again, which records them deleted.
func TestNothingLeftError(t *testing.T) {
	base := nothingLeftError{uploadID: "20261207-id", prevUploadID: "20261207-prev", root: "/src",
		upload: "s3://b/p/uploads/20261207-id", planned: 1, again: "`cargoship resume 20261207-id`"}
	msg := base.Error()
	for _, want := range []string{
		"resume refused: none of the 1 file upload 20261207-id was storing is in /src now",
		"nothing else in it has changed since upload 20261207-prev",
		"Check that the volume is mounted and that /src is the directory the upload is of, then run " +
			"`cargoship resume 20261207-id` again; nothing was stored or deleted, and the resume state is kept",
		"`cargoship resume clean 20261207-id`", "`cargoship delete s3://b/p/uploads/20261207-id`",
	} {
		assert.Contains(t, msg, want)
	}
	gone := base
	gone.planned, gone.gone, gone.cycle = 2000, 1, resume.CycleSync
	msg = gone.Error()
	for _, want := range []string{
		"none of the 2000 files upload 20261207-id", "and 1 file of upload 20261207-prev, the version it builds on, is gone",
		"then run `cargoship resume 20261207-id` again; nothing was stored or deleted",
		"If those files really are gone", "`cargoship resume clean 20261207-id`",
		"`cargoship delete s3://b/p/uploads/20261207-id`", "run `cargoship sync` again, which records them deleted",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "nothing else in it has changed")
	gone.gone = 3
	assert.Contains(t, gone.Error(), "3 files of upload 20261207-prev, the version it builds on, are gone")
}

// TestDeletionsOverCapError pins the cap refusal's message (#1959 review
// round 3): the count over the cap the sync ran with, the command to run
// again once the source is right, that the state is kept, and, for
// deletions that are real, the upload cleared away, its objects with
// `cargoship delete` after its quiet period, and the sync run again with a
// higher cap. It unwraps to the guard's error.
func TestDeletionsOverCapError(t *testing.T) {
	over := &manifest.DeletionCapError{Root: "/src", Deleted: 1600, PreviousFiles: 3000, MaxPercent: 50}
	e := &deletionsOverCapError{err: over, uploadID: "20261207-id", prevUploadID: "20261207-prev",
		upload: "s3://b/p/uploads/20261207-id", again: "`cargoship resume 20261207-id`", cycle: resume.CycleSync}
	msg := e.Error()
	for _, want := range []string{
		"resume refused: upload 20261207-id would record 1600 of the 3000 files of upload 20261207-prev, the version " +
			"it builds on, deleted (54%, over the 50% cap the sync ran with)",
		"Check the source, then run `cargoship resume 20261207-id` again; nothing was stored or deleted, and the " +
			"resume state is kept",
		"remove the upload's resume state with `cargoship resume clean 20261207-id`, delete what it stored with " +
			"`cargoship delete s3://b/p/uploads/20261207-id` once nothing under it has been written for 15 minutes",
		"run `cargoship sync` again with a higher --max-delete-percent (100 turns the cap off), which records them deleted",
	} {
		assert.Contains(t, msg, want)
	}
	assert.NotContains(t, msg, "watch path's config")
	var got *manifest.DeletionCapError
	require.ErrorAs(t, e, &got)
	assert.Same(t, over, got)

	e.cycle = resume.CycleGhostship
	msg = e.Error()
	assert.Contains(t, msg, "run a `cargoship ghostship run` cycle again with a higher --max-delete-percent "+
		"(max_delete_percent in a watch path's config)")

	// A state saved before v0.52.0 records no cap: the default applies,
	// whatever cap the sync ran with (approval nit).
	e.cycle, e.unsaved = resume.CycleSync, true
	msg = e.Error()
	assert.Contains(t, msg, "deleted (54%, over the default 50% cap; a resume state saved before v0.52.0 doesn't "+
		"record the cap the sync ran with). A source")
	assert.NotContains(t, msg, "over the 50% cap the sync ran with")
}

// TestNothingToResume_SaysWhatTheSourceHas pins #1959 review round 3: an
// `upload --resume --incremental` whose files are as the version it builds
// on has them has nothing to upload, and says so truly when some of them are
// gone from the source too, which an incremental upload records no deletion
// of. Either way it names the interrupted upload for `cargoship delete`, and
// removes the state.
func TestNothingToResume_SaysWhatTheSourceHas(t *testing.T) {
	for _, tc := range []struct {
		gone      int
		want, not string
	}{
		{0, "so the files it was uploading are as they were. It isn't recorded as a version", "no deletion"},
		{1, "so the files it was uploading that the source still has are as they were, and an incremental upload " +
			"records no deletion of the 1 file the source no longer has. It isn't", ""},
		{3, "records no deletion of the 3 files the source no longer has", ""},
	} {
		id := fmt.Sprintf("20261207-gone%d", tc.gone)
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p",
			Settings: &resume.UploadSettings{}}))
		err := nothingToResume("b", "p", id, "20261207-prev", tc.gone)
		require.Error(t, err)
		assert.ErrorContains(t, err, "upload "+id+", the upload this run resumes, has nothing left to upload: nothing "+
			"has changed since upload 20261207-prev, the version it builds on")
		assert.ErrorContains(t, err, tc.want)
		if tc.not != "" {
			assert.NotContains(t, err.Error(), tc.not)
		}
		assert.ErrorContains(t, err, "`cargoship delete s3://b/p/uploads/"+id+"`")
		assert.ErrorContains(t, err, "its resume state was removed")
		_, serr := resume.LoadState(id)
		assert.Error(t, serr, "the state is removed")
	}
}

// TestIncrementalWay_Again pins the command each resume's refusal says to
// run again.
func TestIncrementalWay_Again(t *testing.T) {
	assert.Equal(t, "`cargoship resume X`", incrementalWay{by: resumeByCommand}.again("X"))
	assert.Equal(t, "the same `cargoship create upload --resume` command", incrementalWay{by: resumeByCreate}.again("X"))
	assert.Equal(t, "the same `cargoship upload --resume --incremental` command", incrementalWay{resumed: "X"}.again("X"))
}

// TestTracksDeletes pins which states a resume works deletions out again
// for (#1959 review round 2): a sync's with --track-deletes, and one saved
// before v0.52.0, which records no TrackDeletes, that records deletions.
func TestTracksDeletes(t *testing.T) {
	assert.True(t, tracksDeletes(&resume.UploadSettings{TrackDeletes: new(true)}))
	assert.False(t, tracksDeletes(&resume.UploadSettings{TrackDeletes: new(false), DeletedPaths: []string{"/a"}}))
	assert.True(t, tracksDeletes(&resume.UploadSettings{DeletedPaths: []string{"/a"}}), "saved before v0.52.0")
	assert.False(t, tracksDeletes(&resume.UploadSettings{}))
}

// TestResumeGuard pins the guard a resume holds the deletions it works out
// again to (#1959 review round 2): the one the sync's state saved, the
// default for a state that saved none, and opt-ins that say how to set it.
func TestResumeGuard(t *testing.T) {
	st := &resume.UploadState{UploadID: "20261207-id", Settings: &resume.UploadSettings{Cycle: resume.CycleSync,
		AllowEmptySource: true, MaxDeletePercent: 70}}
	g := resumeGuard(st)
	assert.True(t, g.AllowEmptySource)
	assert.Equal(t, 70, g.MaxDeletePercent)
	assert.Equal(t, "--max-delete-percent on a new run, once `cargoship resume clean 20261207-id` removes this "+
		"upload's resume state", g.MaxDeleteOptIn)
	assert.True(t, strings.HasPrefix(g.EmptySourceOptIn, "--allow-empty-source on a new run"))

	st.Settings = &resume.UploadSettings{Cycle: resume.CycleGhostship}
	g = resumeGuard(st)
	assert.False(t, g.AllowEmptySource)
	assert.Zero(t, g.MaxDeletePercent, "the default cap")
	assert.Contains(t, g.MaxDeleteOptIn, "max_delete_percent in a watch path's config")
	assert.Contains(t, g.EmptySourceOptIn, "allow_empty_source in a watch path's config")
}

// TestReplanResume_RefusedWhenTheParentCantBeRead pins replanResume's own
// refusal (#1959 review round 1), which resumeGuards makes unreachable from
// the commands: kept as defence in depth, it refuses and changes nothing.
func TestReplanResume_RefusedWhenTheParentCantBeRead(t *testing.T) {
	st := &resume.UploadState{UploadID: "20261207-id", Bucket: "b", Prefix: "p",
		Settings: &resume.UploadSettings{PreviousUploadID: "20261207-prev", IncludeOnlyFiles: []string{"a.dat"}}}
	cfg := &pipeline.PipelineConfig{IncludeOnlyFiles: []string{"a.dat"}}
	var warn strings.Builder
	err := replanResume(context.Background(), &warn, headClient(t, headStatus{}), nil, st, cfg, t.TempDir(),
		incrementalWay{resumed: st.UploadID, by: resumeByCommand}, judgedVersion{}, prevFile{})
	require.Error(t, err)
	assert.ErrorContains(t, err, "resume refused: upload 20261207-id is a version of upload 20261207-prev")
	assert.ErrorContains(t, err, "upload 20261207-prev's manifest can't be read")
	assert.ErrorContains(t, err, "Nothing was stored; fix that and run cargoship resume again")
	assert.Equal(t, []string{"a.dat"}, cfg.IncludeOnlyFiles, "the change set is left as it was")
	assert.False(t, cfg.ResumeReplanned)
}

// TestReplanResume_AFullVersionScansTheWholeTree pins replanResume's other
// branches: a state that saved no settings is left alone, and a full
// version's change set is cleared, so the scan takes the whole tree.
func TestReplanResume_AFullVersionScansTheWholeTree(t *testing.T) {
	cfg := &pipeline.PipelineConfig{IncludeOnlyFiles: []string{"a.dat"}}
	require.NoError(t, replanResume(context.Background(), nil, nil, nil, &resume.UploadState{}, cfg, "", incrementalWay{},
		judgedVersion{}, prevFile{}))
	assert.Equal(t, []string{"a.dat"}, cfg.IncludeOnlyFiles)
	require.NoError(t, replanResume(context.Background(), nil, nil, nil,
		&resume.UploadState{Settings: &resume.UploadSettings{IncludeOnlyFiles: []string{"a.dat"}}}, cfg, "", incrementalWay{},
		judgedVersion{}, prevFile{}))
	assert.Nil(t, cfg.IncludeOnlyFiles)
	assert.False(t, cfg.ResumeReplanned, "a full version records no deletions")
}

// TestNewSyncPipelineConfig_SavesTheDeletionGuard pins #1959 review round
// 2's plumbing: sync's and a ghostship cycle's deletion guard reach the
// pipeline config, which the resume state saves.
func TestNewSyncPipelineConfig_SavesTheDeletionGuard(t *testing.T) {
	cfg := newSyncPipelineConfig(syncPipelineParams{allowEmptySource: true, maxDeletePercent: 70})
	assert.True(t, cfg.AllowEmptySource)
	assert.Equal(t, 70, cfg.MaxDeletePercent)
	s := pipeline.UploadSettingsFromConfig(cfg)
	assert.True(t, s.AllowEmptySource)
	assert.Equal(t, 70, s.MaxDeletePercent)

	p := ghostshipPipelineParams(syncRunParams{allowEmptySource: true, maxDeletePercent: 30}, nil, "", "", nil, "", 0)
	assert.True(t, p.allowEmptySource)
	assert.Equal(t, 30, p.maxDeletePercent)
}
