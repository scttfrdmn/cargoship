//go:build darwin

package migration

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestInodeStat_AnAPFSTempDirHasNoFixedInodes reads what statfs reports of a
// temp dir on this Mac, read-only, and checks that migrate takes an APFS one
// to have no fixed number of inodes (#2757 review, rounds 2 and 3): APFS
// makes inodes as it needs them, which its f_fstypename says. It logs the
// numbers. A temp dir on another filesystem is skipped.
func TestInodeStat_AnAPFSTempDirHasNoFixedInodes(t *testing.T) {
	dir := t.TempDir()
	var st unix.Statfs_t
	require.NoError(t, unix.Statfs(dir, &st))
	fstype := unix.ByteSliceToString(st.Fstypename[:])
	files, ffree, kind, err := getInodeStat(dir)
	require.NoError(t, err)
	free, err := getAvailableDiskSpace(dir)
	require.NoError(t, err)
	n, limited, entryBlocks := entryLimits(kind, files, ffree)
	t.Logf("%s: %s, f_bsize %d, f_bavail %d (%d bytes free), f_files %d, f_ffree %d (%.1f bytes free each): "+
		"kind %d, limited %v (%d), entry blocks %v",
		dir, fstype, st.Bsize, st.Bavail, free, files, ffree, float64(free)/float64(max(ffree, 1)), kind, limited, n, entryBlocks)
	if fstype != "apfs" {
		t.Skipf("the temp dir is on %s, not APFS", fstype)
	}
	assert.Equal(t, inodesDynamic, kind)
	assert.False(t, limited, "an APFS temp dir was taken to have a fixed %d inodes free", n)
	assert.True(t, entryBlocks)
}
