//go:build unix

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockStateDir makes the local resume state directory's entries
// unremovable until the test ends.
func lockStateDir(t *testing.T) {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o500))       //nolint:gosec // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // as the state directory is made
}

// TestResumeClean_ClearsTheMarkOfAStateItCouldntRemove is the review's
// first: the mark is made before the state is removed, and a removal that
// failed left it, so the reservation said no resume could finish the
// upload, and to delete its data and release it, though its state was
// there to resume it. The mark of each state still there is cleared.
func TestResumeClean_ClearsTheMarkOfAStateItCouldntRemove(t *testing.T) {
	for _, form := range []string{"resume clean ID", "resume clean"} {
		t.Run(form, func(t *testing.T) {
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			leftRun(t, store, id, "")
			lockStateDir(t)

			var err error
			if form == "resume clean ID" {
				err = cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, cleanLock, id, false)
			} else {
				_, _, err = cleanOld(os.Hostname, 24*time.Hour)
			}
			require.Error(t, err, "it couldn't remove the state")
			assert.True(t, resume.StateExists(id))
			assert.False(t, markedOf(t, store, id), "its state is there, so a resume can finish it")
		})
	}
}

// TestResumeClean_KeepsTheMarkOfAStateItCantSeeOnlyOnceRemoved is the
// review's round 4, 1: whether a state was removed was asked of the state
// directory, and a stat that failed, as one of a directory with no search
// permission fails, said it was gone. A removal that failed in such a
// directory left the mark on a state still there, and said its state was
// removed. A state is gone once its removal returned.
func TestResumeClean_KeepsTheMarkOfAStateItCantSeeOnlyOnceRemoved(t *testing.T) {
	store := cleanStore(t)
	id := cleanID()
	savedState(t, id, "", time.Now().Add(-48*time.Hour))
	leftRun(t, store, id, "")
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o600))       //nolint:gosec // no search: its entries can't be had
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // as the state directory is made

	var warn bytes.Buffer
	err = cleanUploadState(context.Background(), io.Discard, &warn, os.Hostname, cleanLock, id, false)
	require.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // as the state directory is made
	require.Error(t, err, "it couldn't remove the state")
	assert.True(t, resume.StateExists(id))
	assert.False(t, markedOf(t, store, id), "its state is there, so a resume can finish it")
	assert.NotContains(t, warn.String(), "with its resume state removed", "it wasn't removed")
}

// TestResumeClean_ClearsOnlyItsOwnMarkOfATwin is the review's round 4, 2:
// the clear of a mark found its reservation by its own id and its
// upload's, and the store can hold twins with one id. One its own run's
// cleanup had marked was cleared too, and said to resume an upload with no
// state. Only this clean's mark is cleared.
func TestResumeClean_ClearsOnlyItsOwnMarkOfATwin(t *testing.T) {
	store := cleanStore(t)
	id := cleanID()
	savedState(t, id, "", time.Now().Add(-48*time.Hour))
	leftRun(t, store, id, "")
	twinMarkedByItsRun(t, store, id)
	lockStateDir(t)

	err := cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, cleanLock, id, false)
	require.Error(t, err, "it couldn't remove the state")
	removed := 0
	for _, r := range reservationsInFile(t, store) {
		if r["upload_id"] == id && r["state_removed"] == true {
			removed++
		}
	}
	assert.Equal(t, 1, removed, "the twin its run's cleanup marked is left marked, and this clean's mark is cleared")
}

// twinMarkedByItsRun puts in store a twin of the reservation of upload id,
// with its own id, made and left 10 minutes before it, by a run whose
// cleanup removed the upload's state (state_removed).
func twinMarkedByItsRun(t *testing.T, store, id string) {
	t.Helper()
	data, err := os.ReadFile(reservationsFile(store)) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &doc))
	var rs []map[string]any
	require.NoError(t, json.Unmarshal(doc["reservations"], &rs))
	var twin map[string]any
	for _, r := range rs {
		if r["upload_id"] == id {
			twin = map[string]any{}
			for k, v := range r {
				twin[k] = v
			}
		}
	}
	require.NotNil(t, twin)
	earlier := func(k string) {
		at, err := time.Parse(time.RFC3339Nano, twin[k].(string))
		require.NoError(t, err)
		twin[k] = at.Add(-10 * time.Minute)
	}
	for _, k := range []string{"made", "left", "stored", "expires"} {
		if _, ok := twin[k]; ok {
			earlier(k)
		}
	}
	twin["state_removed"], twin["location"] = true, "s3://b/p/"
	rs = append(rs, twin)
	doc["reservations"], err = json.Marshal(rs)
	require.NoError(t, err)
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(reservationsFile(store), data, 0o600))
}

// reservationsInFile is store's reservations as its file holds them.
func reservationsInFile(t *testing.T, store string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(reservationsFile(store)) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	var doc struct {
		Reservations []map[string]any `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc.Reservations
}
