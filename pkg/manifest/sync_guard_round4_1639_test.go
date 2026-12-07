package manifest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeletionCapError_PercentNeverReadsAsWithinTheCap pins #1639's round-4
// review: the share was truncated, so 101 of 200 files read "50%, over the
// 50% cap". It rounds up, so a drop over the cap never reads as at or under
// it.
func TestDeletionCapError_PercentNeverReadsAsWithinTheCap(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	for name, err := range map[string]error{
		"a scan":       DeletionGuard{}.CheckScan("/src", 99, 200, at, "/state/abc.lastscan"),
		"a full scan":  DeletionGuard{}.ScanDrop("/src", 99, 200, at, "/state/abc.lastscan"),
		"a version":    &DeletionCapError{Root: "/src", Deleted: 101, PreviousFiles: 200, MaxPercent: 50, OptIn: "--max-delete-percent"},
		"a full one":   &DeletionCapError{Root: "/src", Deleted: 101, PreviousFiles: 200, MaxPercent: 50, OptIn: "--max-delete-percent", Full: true, PreviousUploadID: "u"},
		"one in three": &DeletionCapError{Root: "/src", Deleted: 1, PreviousFiles: 3, MaxPercent: 33, OptIn: "--max-delete-percent"},
	} {
		require.Error(t, err, name)
		assert.NotRegexp(t, `\b50%, over the 50% cap`, err.Error(), name)
		assert.NotRegexp(t, `\b33%, over the 33% cap`, err.Error(), name)
	}
	assert.Contains(t, DeletionGuard{}.ScanDrop("/src", 99, 200, at, "/r").Error(), "(51%, over the 50% cap)")
	assert.Contains(t, (&DeletionCapError{Root: "/src", Deleted: 1, PreviousFiles: 3, MaxPercent: 33}).Error(),
		"(34%, over the 33% cap)")
	for _, tt := range []struct{ deleted, previous, want int }{{1, 3, 34}, {100, 200, 50}, {101, 200, 51}, {3, 4, 75}, {0, 4, 0}, {1, 0, 0}} {
		assert.Equal(t, tt.want, (&DeletionCapError{Deleted: tt.deleted, PreviousFiles: tt.previous}).Percent(), "%d of %d", tt.deleted, tt.previous)
	}
}

// TestDeletionCapError_LastScanResetIsAbsolute pins #1639's round-4 review:
// the rm commands are run from another directory (beside compose.yaml, or
// wherever an operator's shell is), so a relative record path named the
// wrong file.
func TestDeletionCapError_LastScanResetIsAbsolute(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	e := DeletionGuard{}.ScanDrop("/src", 1, 4, time.Now(), filepath.Join("state", "abc.lastscan"))
	abs := filepath.Join(wd, "state", "abc.lastscan")
	assert.Contains(t, e.LastScanReset(), "`docker compose exec ghostship rm '"+abs+"'`")
	assert.Contains(t, e.LastScanReset(), "`rm '"+abs+"'` on a host")
}
