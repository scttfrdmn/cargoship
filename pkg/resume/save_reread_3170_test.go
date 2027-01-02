package resume

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
)

// millionFileState3170 is the state of an --auto-tier change set of
// 1,000,000 files, each in IncludeOnlyFiles and in AccessRecords, generated
// here rather than committed, for the #3170 review, round 3, item 5: how
// much SaveState's re-read of the state it writes over costs.
func millionFileState3170(id string) *UploadState {
	const n = 1_000_000
	files := make([]string, n)
	access := make(map[string]string, n)
	for i := range n {
		p := fmt.Sprintf("/data/project-%03d/run-%04d/sample-%06d.dat", i%1000, i%10000, i)
		files[i] = p
		access[p] = fmt.Sprintf("1767225600 1767225600123456789 %d 66306:%d", 4096+i, 1_000_000+i)
	}
	return &UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b", Prefix: "p",
		TotalFiles: n, TotalBytes: n * 4096,
		Settings: &UploadSettings{FileChecksums: true, IncludeOnlyFiles: files, SyncType: "incremental",
			PreviousUploadID: "20261231-parent", Cycle: CycleSync, TrackDeletes: new(false),
			Tier: &TierSettings{HotDays: 30, ColdDays: 90, ArchiveDays: 365, AccessRecords: access}}}
}

// BenchmarkSaveState_AMillionFiles times a save of millionFileState3170
// over the state it saved before, the periodic save every 30 s: the
// marshal, the re-read of the state it writes over (keep.Record.Replace),
// and the write.
func BenchmarkSaveState_AMillionFiles(b *testing.B) {
	id := fmt.Sprintf("bench-3170-%x", time.Now().UnixNano())
	state := millionFileState3170(id)
	if err := SaveState(state); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := SaveState(state); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkLoadState_AMillionFiles times the re-read alone: LoadState of
// millionFileState3170, as the save's keep.Record runs it.
func BenchmarkLoadState_AMillionFiles(b *testing.B) {
	id := fmt.Sprintf("bench-3170-%x", time.Now().UnixNano())
	if err := SaveState(millionFileState3170(id)); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := LoadState(id); err != nil {
			b.Fatal(err)
		}
	}
}

// TestSaveState_ReadsAnyFileButItsOwnLastWrite pins the #3170 review, round
// 3, item 5: a save over the bytes this process last saved of the state,
// unchanged, reads no state, and over anything else reads it as LoadState
// does, and keeps one the read refuses. The same state, saved again as the
// periodic save saves it, once another writer changed its file: to a later
// release's floor at the same size, so only the bytes tell, or to a state
// that lacks its settings.
func TestSaveState_ReadsAnyFileButItsOwnLastWrite(t *testing.T) {
	sameSize := func(t *testing.T, path string) {
		data, err := os.ReadFile(path) // #nosec G304 -- the test's own record
		require.NoError(t, err)
		other := bytes.Replace(data, []byte(`"format_floor":"`+floor.Mark+`"`), []byte(`"format_floor":"v0.99"`), 1)
		require.NotEqual(t, data, other)
		require.Len(t, other, len(data))
		require.NoError(t, os.WriteFile(path, other, 0o600))
	}
	incomplete := func(t *testing.T, path string) {
		rewriteJSON(t, path, func(m map[string]any) { delete(m, "settings") })
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, string) // nil: the file is the save's own
	}{
		{"its own last write", nil},
		{"another state of the same size", sameSize},
		{"another state that lacks its settings", incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("own-3170-%x", time.Now().UnixNano())
			state := &UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data", Bucket: "b", Prefix: "p",
				Settings: &UploadSettings{FileChecksums: true}}
			require.NoError(t, SaveState(state))
			t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
			dir, err := GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+StateFileExtension)
			if tc.change == nil {
				state.CompletedFiles = 7
				require.NoError(t, SaveState(state))
				got, err := LoadState(id)
				require.NoError(t, err)
				assert.EqualValues(t, 7, got.CompletedFiles, "the save wrote over its own last write")
				return
			}
			tc.change(t, path)
			before := snapshotOf(t, path)
			state.CompletedFiles = 7
			err = SaveState(state)
			require.ErrorIs(t, err, keep.ErrKept, "a file that isn't the save's own last write is read, and kept")
			unchanged(t, path, before, "the state")
		})
	}
}
