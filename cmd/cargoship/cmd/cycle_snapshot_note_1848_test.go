package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// breakStateDir1848 puts a file where the resume state directory goes as
// the run saves the snapshot of the version it builds on (saveSnapshot), so
// it can't save the snapshot, nor its state. #3155 review, round 8: the
// directory breaks there, once the run took its upload's lock, which it
// holds open wherever the directory goes; a run that can't take the lock
// is refused before it saves anything. The returned func puts the
// directory back, as it was, and the test's cleanup calls it too. It may
// run on another goroutine, so it reports with Errorf.
func breakStateDir1848(t *testing.T) (restore func()) {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	aside := dir + ".aside-1848"
	require.NoError(t, os.RemoveAll(aside))
	var mu sync.Mutex
	broken, moved, restored := false, false, false
	save := saveSnapshot
	saveSnapshot = func(id string, snap *resume.ParentSnapshot) (string, error) {
		mu.Lock()
		if !broken && !restored {
			moved = os.Rename(dir, aside) == nil
			if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
				t.Errorf("break the state directory: %v", err)
			}
			if err := os.WriteFile(dir, []byte("cargoship-test 1848: not a directory\n"), 0o600); err != nil {
				t.Errorf("break the state directory: %v", err)
			}
			broken = true
		}
		mu.Unlock()
		return save(id, snap)
	}
	t.Cleanup(func() { saveSnapshot = save })
	restore = func() {
		mu.Lock()
		defer mu.Unlock()
		if restored {
			return
		}
		restored = true
		if !broken {
			return
		}
		if err := os.Remove(dir); err != nil {
			t.Errorf("put the state directory back: %v", err)
			return
		}
		if moved {
			if err := os.Rename(aside, dir); err != nil {
				t.Errorf("put the state directory back: %v", err)
			}
		}
	}
	t.Cleanup(restore)
	return restore
}

// TestSaveParentSnapshot_NamesTheRunThatCantBeResumedAsWell pins the
// wording of a snapshot that couldn't be saved (#1848 item 2). It named
// every run's version "the version this upload builds on (upload P,
// --prev-manifest)", a flag no sync or ghostship cycle takes. A sync's and a
// cycle's now name their own, and a cycle's names its upload, which the
// heartbeat otherwise doesn't give with its last_error.
func TestSaveParentSnapshot_NamesTheRunThatCantBeResumedAsWell(t *testing.T) {
	breakStateDir1848(t)
	parent := &syncParent{uploadID: "20261201-parent"}
	const id = "20261207-0000000000001848"
	for _, tc := range []struct {
		cycle, version, resume string
	}{
		{"", "the version this upload builds on (upload 20261201-parent, --prev-manifest)", "this upload"},
		{resume.CycleSync, "the version this sync builds on (upload 20261201-parent)", "this sync"},
		{resume.CycleGhostship, "the version this cycle builds on (upload 20261201-parent)",
			"this cycle (upload " + id + ")"},
	} {
		var w bytes.Buffer
		drop := saveParentSnapshot(&w, id, parent, tc.cycle)
		drop()
		line := w.String()
		assert.True(t, strings.HasPrefix(line, "⚠️  the snapshot of "+tc.version+" couldn't be saved ("), "%q: %s",
			tc.cycle, line)
		assert.True(t, strings.HasSuffix(line, "), so a resume of "+tc.resume+" doesn't see a rewrite of it made "+
			"before the resume, by `dataset prune` or `balance --execute`\n"), "%q: %s", tc.cycle, line)
		assert.Equal(t, 1, strings.Count(line, "\n"), "nothing more from the drop: there's no snapshot to remove")
	}
}

// TestWithNote_KeepsTheError pins that a cycle's failure with a snapshot's
// note after it is still the failure it was (#1848): errors.Is and errors.As
// see it, and no note leaves it as it was.
func TestWithNote_KeepsTheError(t *testing.T) {
	err := fmt.Errorf("sync run: %w", context.Canceled)
	assert.Same(t, err, withNote(err, ""))
	noted := withNote(err, "the snapshot of … couldn't be saved")
	assert.True(t, errors.Is(noted, context.Canceled))
	assert.EqualError(t, noted, "sync run: context canceled; the snapshot of … couldn't be saved")
	assert.Equal(t, "the snapshot … couldn't be saved", noteText("⚠️  the snapshot … couldn't be saved\n"))
}

// TestOrphanSnapshotSweep_AtTheFirstCycleThenDaily pins when an agent
// removes the parent snapshots no resume state is left for (#1848 item 4):
// at its first cycle, then at the first cycle a day after the last sweep.
func TestOrphanSnapshotSweep_AtTheFirstCycleThenDaily(t *testing.T) {
	start := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	var s orphanSnapshotSweep
	assert.True(t, s.due(start), "at the first cycle")
	assert.False(t, s.due(start), "not again at once")
	assert.False(t, s.due(start.Add(orphanSnapshotSweepEvery-time.Second)), "not within the day")
	later := start.Add(orphanSnapshotSweepEvery + time.Hour)
	assert.True(t, s.due(later), "a day on")
	assert.False(t, s.due(later.Add(time.Hour)), "a day from that sweep, not from the first")
	assert.True(t, s.due(later.Add(orphanSnapshotSweepEvery)))
	assert.Equal(t, 24*time.Hour, orphanSnapshotSweepEvery)
	assert.Equal(t, 24*time.Hour, orphanSnapshotAge, "as resume clean removes them")
}
