package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestSameModTime_CoarserCopies pins #1643 item 1: a copy that keeps the
// modification time at millisecond precision (Java's File.setLastModified,
// tools that copy through it, some FUSE mounts) truncates it to 1 ms, and a
// FAT volume stores it in 2 s units, which Windows rounds up as well as
// down. Either made every file of a tree restored that way look changed, and
// the next sync uploaded it all again.
func TestSameModTime_CoarserCopies(t *testing.T) {
	recorded := time.Date(2026, 12, 1, 10, 30, 15, 123456789, time.UTC)
	tests := []struct {
		name  string
		local time.Time
		same  bool
	}{
		{"truncated to 1 ms", recorded.Truncate(time.Millisecond), true},
		{"FAT, rounded down", time.Date(2026, 12, 1, 10, 30, 14, 0, time.UTC), true},
		{"FAT, rounded up", time.Date(2026, 12, 1, 10, 30, 16, 0, time.UTC), true},
		{"an older copy", time.Date(2026, 12, 1, 10, 30, 12, 0, time.UTC), false},
		{"a newer one past FAT's rounding", time.Date(2026, 12, 1, 10, 30, 18, 0, time.UTC), false},
		{"a second later, not on FAT's grid", time.Date(2026, 12, 1, 10, 30, 17, 0, time.UTC), false},
		{"a millisecond later", recorded.Truncate(time.Millisecond).Add(time.Millisecond), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.same, sameModTime(tt.local, recorded))
		})
	}

	// A time already on FAT's grid rounds to itself only.
	even := time.Date(2026, 12, 1, 10, 30, 16, 0, time.UTC)
	assert.True(t, sameModTime(even, even))
	assert.False(t, sameModTime(even.Add(2*time.Second), even), "an exact time doesn't round up")
}
