package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSameModTime_ExFATPrecision pins #1454: exFAT stores modification times
// in 10 ms units, so a tree restored onto it (common on external drives) and
// synced again read as changed in every file, and was uploaded again in full.
func TestSameModTime_ExFATPrecision(t *testing.T) {
	recorded := time.Date(2026, 12, 1, 10, 30, 15, 123456789, time.UTC)
	exfat := recorded.Truncate(10 * time.Millisecond)
	require.Equal(t, 120*time.Millisecond, time.Duration(exfat.Nanosecond()))

	assert.True(t, sameModTime(exfat, recorded), "an exFAT-truncated time is the same time")
	assert.False(t, sameModTime(exfat.Add(-10*time.Millisecond), recorded), "an older copy is still a change")

	entry := FileEntry{Size: 5, ModTime: recorded}
	assert.False(t, hasChanged(FileInfo{Path: "a", Size: 5, ModTime: exfat}, entry, nil))
	assert.False(t, FileChanged(5, exfat, entry), "upload --incremental applies the same rule")
	assert.True(t, FileChanged(6, exfat, entry))
}
