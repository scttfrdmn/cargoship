//go:build integration && unix

package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResume_ACycleOfACargoshipBeforeV052 pins #1848 item 1 end to end. An
// interrupted cycle of a cargoship before v0.52.0, with no deletions, records
// neither the cycle nor --allow-mixed-roots, as such a cycle's state and an
// `upload --incremental`'s were then. Before this fix, `cargoship resume`
// said the upload's resume state "records no snapshot … (a state saved
// before v0.52.0, or by an upload that couldn't list it)", and refused a
// deleted parent with only the upload's way on. It says now that a state of
// then records neither a snapshot nor which command started the upload, and
// its refusal names the way on for each command. A v0.52 upload's state is
// an upload's, as before. #1910 review round 2: each warning says what can
// have left the state without a snapshot, for the state it is.
func TestResume_ACycleOfACargoshipBeforeV052(t *testing.T) {
	no := false
	for i, k := range []struct {
		name          string
		set           func(*pipeline.PipelineConfig)
		started, why  string
		ways, notWays []string
	}{
		{"a cycle of a cargoship before v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = "", nil, nil
		}, "resume state, saved before v0.52.0, records no snapshot of the version it builds on",
			"saved none then, nor which of them started an upload",
			[]string{"run the same `cargoship sync` again", "let the `cargoship ghostship run` agent run its next cycle",
				"`cargoship upload --incremental` and the manifest of the dataset's current version as --prev-manifest"},
			nil},
		{"a cycle with deletions of a cargoship before v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.AllowMixedRoots = "", nil
		}, "started by `cargoship sync` or a `cargoship ghostship run` cycle, records no snapshot of the version it builds on",
			"as it was when the cycle started: its resume state was saved before v0.52.0, when a cycle saved none",
			[]string{"Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle"},
			[]string{"--prev-manifest"}},
		{"a cargoship sync of v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = newSyncPipelineConfig(syncPipelineParams{}).SyncCycle, nil, nil
		}, "started by `cargoship sync`, records no snapshot of the version it builds on",
			"as it was when the cycle started (the cycle couldn't list that version or save the snapshot)",
			[]string{"Run the same `cargoship sync` again"}, []string{"--prev-manifest", "ghostship", "before v0.52.0"}},
		{"an upload --incremental of v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = "", nil, &no
		}, "resume state records no snapshot of the version it builds on",
			"as it was when the upload started (the upload couldn't list that version or save the snapshot)",
			[]string{"Upload the source again with `cargoship upload --incremental`"},
			[]string{"cargoship sync", "ghostship"}},
	} {
		t.Run(k.name+"/a parent that is there", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1848-ok-%d", i))
			id := syncCycleState(t, e, v, k.set)
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, k.started)
			assert.Contains(t, out, k.why)
		})
		t.Run(k.name+"/the parent deleted before the resume", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1848-gone-%d", i))
			id := syncCycleState(t, e, v, k.set)
			e.deleteKeys(t, e.keys(t, v.prefix+"/uploads/"+v.parent)...)
			out, err := runResumeCmd(t, id)
			require.Error(t, err, out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			for _, way := range k.ways {
				assert.ErrorContains(t, err, way)
			}
			for _, way := range k.notWays {
				assert.NotContains(t, err.Error(), way)
			}
		})
	}
}

// TestResume_AFullVersionOfACargoshipBeforeV052 pins #1910's review round 2,
// the reviewer's probe. A full version of a dataset that a cargoship before
// v0.52.0 saved, by `sync --force` or a ghostship full re-upload after the
// manifest cache expired, builds on no version and records no cycle. It read
// as an upload's: with its number taken by another upload, `cargoship
// resume` named only `upload --incremental`, which brings back on restore
// the files the full version left out. No upload saves such a state, since
// an upload numbers a version only on a parent, so it is a cycle's.
func TestResume_AFullVersionOfACargoshipBeforeV052(t *testing.T) {
	e := newUploadEmulator(t)
	v := newTwoVersions(t, e, "resume-1910-full")
	id := syncCycleState(t, e, v, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID, cfg.IncludeOnlyFiles = manifest.SyncTypeFull, "", nil
		cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = "", nil, nil
	})
	_, err := e.upload(t, copySource(t, v.src), v.prefix, "--incremental",
		"--prev-manifest", e.prevManifestFile(t, v.prefix, v.parent), "--direct-upload=false", "--allow-mixed-roots")
	require.NoError(t, err, "another upload takes version 3")

	out, err := runResumeCmd(t, id)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	var taken *versionTakenError
	require.True(t, errors.As(err, &taken), "%v", err)
	assert.ErrorContains(t, err, "Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle")
	assert.NotContains(t, err.Error(), "--prev-manifest")
}
