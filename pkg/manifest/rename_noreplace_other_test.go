//go:build !linux && !darwin

package manifest

import (
	"sync/atomic"
	"testing"
)

// forceNoExclusiveRename is a no-op here: renameNoReplace has no kernel
// rename that refuses to replace on this platform, and publishes by an
// Lstat then a rename. It returns a count that stays 0.
func forceNoExclusiveRename(t *testing.T) *atomic.Int32 {
	t.Helper()
	return &atomic.Int32{}
}
