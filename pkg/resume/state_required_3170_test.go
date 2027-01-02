package resume

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// TestLoadState_RefusesAnIncompleteState pins #3170: a state that lacks a
// field every state this release saves records, or records one out of
// range, is refused by every read of it, with its file and the field named
// and the way on, `cargoship resume clean <id>`, stated once. Nothing is
// removed or written. A list of the states skips it, saying so once. A
// resume took each absence for what a release before v0.58.0 meant by it.
func TestLoadState_RefusesAnIncompleteState(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name     string
		settings *UploadSettings
		want     string
	}{
		{"no settings", nil, "records no settings"},
		{"deletions and no cycle", &UploadSettings{FileChecksums: true, DeletedPaths: []string{"gone.txt"},
			PreviousUploadID: "parent", AllowMixedRoots: &no}, "records settings.deleted_paths and no settings.cycle"},
		{"a parent and neither a cycle nor allow_mixed_roots", &UploadSettings{FileChecksums: true,
			PreviousUploadID: "parent"}, "records settings.previous_upload_id and neither settings.cycle nor " +
			"settings.allow_mixed_roots"},
		// #3170 review, finding 3: a resume of such a cycle took it for one
		// that tracks deletes when it recorded a deletion, and for one that
		// doesn't otherwise.
		{"a cycle and no track_deletes", &UploadSettings{PreviousUploadID: "parent", Cycle: CycleSync,
			DeletedPaths: []string{"gone.txt"}}, "records settings.cycle and no settings.track_deletes, which every " +
			"cycle records"},
		{"an unknown cycle", &UploadSettings{PreviousUploadID: "parent", Cycle: "unknown"},
			`records a settings.cycle of "unknown", which is neither "sync" nor "ghostship"`},
		{"a frame size below the minimum", &UploadSettings{FrameSize: 16},
			"records a settings.frame_size of 16 bytes, which is neither 0 nor at least 64 KiB"},
		{"a negative frame size", &UploadSettings{FrameSize: -1},
			"records a settings.frame_size of -1 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("required-3170-%x", time.Now().UnixNano())
			t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
			require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data",
				Bucket: "b", Prefix: "p", Settings: tc.settings}))
			dir, err := GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+StateFileExtension)
			before, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
			require.NoError(t, err)

			way := "`cargoship resume clean " + id + "` removes it"
			for name, read := range map[string]func() error{
				"LoadState":        func() error { _, err := LoadState(id); return err },
				"LoadStateSummary": func() error { _, err := LoadStateSummary(id); return err },
				"MarkCompleted":    func() error { return MarkCompleted(id) },
			} {
				err := read()
				require.ErrorIs(t, err, ErrIncomplete, name)
				assert.False(t, floor.Refused(err), "%s: a damaged state, not one the floor refuses", name)
				assert.Contains(t, err.Error(), "the resume state of upload "+id+" can't be used: its file, "+path+
					", "+tc.want, name)
				assert.Equal(t, way, floor.WayOn(err), name)
				floortest.AssertEachWayOnOnce(t, err.Error(), way)
			}

			states, skipped, err := ListStates()
			require.NoError(t, err)
			for _, s := range states {
				assert.NotEqual(t, id, s.UploadID, "ListStates lists none it can't use")
			}
			summaries, skippedSummaries, err := ListStateSummaries()
			require.NoError(t, err)
			for _, s := range summaries {
				assert.NotEqual(t, id, s.UploadID, "ListStateSummaries lists none it can't use")
			}
			for name, list := range map[string][]SkippedState{"ListStates": skipped,
				"ListStateSummaries": skippedSummaries} {
				var line string
				for _, s := range list {
					if s.UploadID == id {
						line = s.String()
					}
				}
				require.NotEmpty(t, line, "%s skips it", name)
				assert.Contains(t, line, tc.want, name)
				floortest.AssertEachWayOnOnce(t, line, way)
			}

			after, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
			require.NoError(t, err, "nothing removes it")
			assert.Equal(t, before, after, "nothing writes over it")
		})
	}
}

// TestLoadState_ReadsEachStateThisReleaseSaves is the other half of #3170's
// check: each kind of state pipeline.NewUploadState saves, a cycle's, an
// upload's that builds on a version, one with no frame index, and one that
// frames at the minimum, reads back.
func TestLoadState_ReadsEachStateThisReleaseSaves(t *testing.T) {
	yes := true
	for name, s := range map[string]*UploadSettings{
		"an upload's":                          {FileChecksums: true, FrameSize: 16 << 20},
		"an upload's that builds on a version": {PreviousUploadID: "parent", AllowMixedRoots: &yes},
		"a sync cycle's with deletions": {PreviousUploadID: "parent", DeletedPaths: []string{"gone.txt"},
			Cycle: CycleSync, TrackDeletes: &yes},
		"a ghostship cycle's":   {PreviousUploadID: "parent", Cycle: CycleGhostship, TrackDeletes: &yes},
		"no frame index":        {FrameSize: 0},
		"frames at the minimum": {FrameSize: MinFrameSize},
	} {
		t.Run(name, func(t *testing.T) {
			id := fmt.Sprintf("required-ok-3170-%x", time.Now().UnixNano())
			t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
			require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data",
				Bucket: "b", Prefix: "p", Settings: s}))
			st, err := LoadState(id)
			require.NoError(t, err)
			assert.Equal(t, s, st.Settings)
			sum, err := LoadStateSummary(id)
			require.NoError(t, err)
			assert.Equal(t, s.Cycle, sum.Cycle)
		})
	}
}
