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
// to have no fixed number of inodes (#2757 review, round 2): APFS makes
// inodes as it needs them, and its f_ffree grows with the free space. It
// logs the numbers. A temp dir on another filesystem is skipped.
func TestInodeStat_AnAPFSTempDirHasNoFixedInodes(t *testing.T) {
	dir := t.TempDir()
	var st unix.Statfs_t
	require.NoError(t, unix.Statfs(dir, &st))
	fstype := unix.ByteSliceToString(st.Fstypename[:])
	files, ffree, err := getInodeStat(dir)
	require.NoError(t, err)
	free, err := getAvailableDiskSpace(dir)
	require.NoError(t, err)
	n, fixed := fixedInodes(files, ffree, free)
	t.Logf("%s: %s, f_bsize %d, f_bavail %d (%d bytes free), f_files %d, f_ffree %d (%.1f bytes free each): fixed %v, %d",
		dir, fstype, st.Bsize, st.Bavail, free, files, ffree, float64(free)/float64(max(ffree, 1)), fixed, n)
	if fstype != "apfs" {
		t.Skipf("the temp dir is on %s, not APFS", fstype)
	}
	assert.False(t, fixed, "an APFS temp dir was taken to have a fixed %d inodes free", n)
}
