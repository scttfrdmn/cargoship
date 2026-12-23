//go:build unix

package migration

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFreeBytes_ANoSizeFilesystemIsUnknownNotFull pins the #2800 review: a
// filesystem that reports no blocks at all, as a FUSE mount whose filesystem
// doesn't answer statfs does (libfuse then reports zeros), has no known free
// space, so it is errNoSize, not 0 bytes free, which migrate refuses. One
// that reports a size and none free is full.
func TestFreeBytes_ANoSizeFilesystemIsUnknownNotFull(t *testing.T) {
	tests := []struct {
		name          string
		blocks        uint64
		bavail, bsize int64
		want          int64
		noSize        bool
	}{
		{name: "no size, as libfuse reports", blocks: 0, bavail: 0, bsize: 512, noSize: true},
		{name: "no size, whatever it says is free", blocks: 0, bavail: 10, bsize: 4096, noSize: true},
		{name: "full", blocks: 1 << 20, bavail: 0, bsize: 4096, want: 0},
		{name: "root used the reserve", blocks: 1 << 20, bavail: -2, bsize: 4096, want: -8192},
		{name: "free", blocks: 1 << 20, bavail: 3, bsize: 4096, want: 12288},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := freeBytes("/mnt/x", tc.blocks, tc.bavail, tc.bsize)
			if tc.noSize {
				assert.True(t, errors.Is(err, errNoSize), "err = %v", err)
				assert.ErrorContains(t, err, "/mnt/x")
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
