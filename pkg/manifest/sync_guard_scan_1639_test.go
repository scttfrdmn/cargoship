package manifest

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestDeletionGuard_CheckScan pins #1639's review: an unattended writer's full
// version is checked against the count its cycles last found, not against a
// dataset that keeps every path it ever saw.
func TestDeletionGuard_CheckScan(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	const record = "/state/manifest-cache/abc.lastscan"
	tests := []struct {
		name      string
		guard     DeletionGuard
		scanned   int
		last      int
		wantEmpty bool
		wantGone  int // > 0: a *DeletionCapError with this many gone
	}{
		{name: "a count of 0 checks nothing", scanned: 4, last: 0},
		{name: "more than before", scanned: 120, last: 100},
		{name: "half gone is at the cap", scanned: 50, last: 100},
		{name: "over the cap", scanned: 40, last: 100, wantGone: 60},
		{name: "one file left", scanned: 1, last: 4, wantGone: 3},
		{name: "a raised cap", guard: DeletionGuard{MaxDeletePercent: 60}, scanned: 40, last: 100},
		{name: "cap off", guard: DeletionGuard{MaxDeletePercent: 100}, scanned: 1, last: 100},
		{name: "empty source", scanned: 0, last: 100, wantEmpty: true},
		{name: "an empty source allowed", guard: DeletionGuard{AllowEmptySource: true}, scanned: 0, last: 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.guard.MaxDeleteOptIn = "max_delete_percent on this watch path in the config"
			err := tt.guard.CheckScan("/src", tt.scanned, tt.last, at, record)
			var empty *EmptySourceError
			var capErr *DeletionCapError
			assert.Equal(t, tt.wantEmpty, errors.As(err, &empty), "EmptySourceError: %v", err)
			if assert.Equal(t, tt.wantGone > 0, errors.As(err, &capErr), "DeletionCapError: %v", err) && capErr != nil {
				assert.Equal(t, tt.wantGone, capErr.Deleted)
				assert.Equal(t, tt.last, capErr.PreviousFiles)
				assert.True(t, capErr.Full)
				assert.Equal(t, record, capErr.LastScanRecord)
				assert.True(t, capErr.LastScanAt.Equal(at))
			}
			if !tt.wantEmpty && tt.wantGone == 0 {
				assert.NoError(t, err)
			}
			assert.Equal(t, err == nil || tt.wantEmpty, tt.guard.WithinCap(tt.scanned, tt.last) || tt.scanned == 0,
				"WithinCap agrees with CheckScan")
		})
	}
}

// TestDeletionCapError_LastScan: the refusal names the counts, when the
// writer last found them, and both ways past a real loss: the record to
// delete, and the cap.
func TestDeletionCapError_LastScan(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	err := DeletionGuard{MaxDeleteOptIn: "max_delete_percent on this watch path in the config"}.
		CheckScan("/mnt/share", 40, 100, at, "/state/manifest-cache/abc.lastscan")
	msg := err.Error()
	assert.Contains(t, msg, "refusing to upload a full version of /mnt/share: its scan found 40 files, 60 fewer than "+
		"the 100 this writer's cycles found at 2026-12-01T09:30:00Z (60%, over the 50% cap)")
	assert.Contains(t, msg, "Check that /mnt/share is fully mounted")
	assert.Contains(t, msg, "exclude_patterns")
	assert.Contains(t, msg, "delete /state/manifest-cache/abc.lastscan on the writer host")
	assert.Contains(t, msg, "max_delete_percent on this watch path in the config (100 turns it off)")

	err = DeletionGuard{}.CheckScan("/mnt/share", 1, 4, at, "/r")
	assert.Contains(t, err.Error(), "its scan found 1 file, 3 fewer than the 4")
}

// TestDeletionCapError_FullNamesTheCauses: an interactive full version's
// refusal names what, besides a missing mount, leaves files out (#1639
// review).
func TestDeletionCapError_FullNamesTheCauses(t *testing.T) {
	replaced := guardPrevious(4)
	replaced.SourcePath = "/src"
	err := DeletionGuard{}.CheckFull("/src", []FileInfo{{Path: "f1"}}, replaced)
	for _, cause := range []string{"sub-mount", "renamed only in case", "new excludes", "without --track-deletes", "#1713"} {
		assert.Contains(t, err.Error(), cause)
	}
}
