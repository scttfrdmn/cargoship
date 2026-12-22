package migration

import "testing"

// TestExtractLimit_LeavesATenthOfTheFreeSpace pins #2736's limit on what a
// migration's extraction may write: 90% of the free space, and never 0,
// which is no limit at all.
func TestExtractLimit_LeavesATenthOfTheFreeSpace(t *testing.T) {
	for _, tc := range []struct{ free, want int64 }{
		{0, 1}, {1, 1}, {10, 9}, {1000, 900}, {16 << 30, 16<<30 - 16<<30/10},
	} {
		if got := extractLimit(tc.free); got != tc.want {
			t.Errorf("extractLimit(%d) = %d, want %d", tc.free, got, tc.want)
		}
	}
}
