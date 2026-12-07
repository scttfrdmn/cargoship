//go:build unix

package pipeline

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArchive_ATimeChangedInPlaceKeepsTheIdentity pins the first item of the
// #1732 security review's round 4. On APFS, and on FreeBSD's UFS2, setting a
// file's modification time before its birth time moves the birth time too.
// So a `touch -t` that backdated a file in place, between the scan and the
// archive, changed the identity the open checks, and the run failed. The
// identity carries a birth time only where nothing changes it: statx's btime
// on Linux.
func TestArchive_ATimeChangedInPlaceKeepsTheIdentity(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "x.txt")
	write1732(t, path, "cargoship-test 1732 backdated\n")
	file := scan1732(t, src, nil)["x.txt"]
	require.NotEmpty(t, scannedID(file))

	old := time.Date(2001, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, old, old)) // in place, as touch -t does

	archived, said := archive1711(t, src, file)
	assert.Empty(t, said, "the file is the one the scan found")
	assert.Equal(t, "cargoship-test 1732 backdated\n", archived)
}

// TestScan_RecordsTheSizeAndTimesOfTheFileItIdentifies pins the second item
// of round 4. The identity was read in the directory the scan holds open, but
// the size and times still came from Walk's lstat, by path. With the file's
// directory swapped for a link to one outside the tree after Walk listed it,
// the scan recorded the identity of the file in the tree and the size, times
// and access time (which tiering reads) of the file outside. They come from
// the same stat as the identity now.
func TestScan_RecordsTheSizeAndTimesOfTheFileItIdentifies(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	const public = "cargoship-test 1732 public\n"
	inTree := filepath.Join(src, "b", "key")
	write1732(t, inTree, public)
	write1732(t, filepath.Join(outside, "secret", "key"), secretContent1711+" and then some more bytes")
	inTime := time.Date(2020, 6, 1, 12, 0, 0, 0, time.UTC)
	outTime := time.Date(2010, 1, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(inTree, inTime, inTime))
	require.NoError(t, os.Chtimes(filepath.Join(outside, "secret", "key"), outTime, outTime))

	swapped := false
	found := scan1732(t, src, func(path string) {
		if !swapped && path == filepath.Join(src, "b") {
			swapped = true
			require.NoError(t, os.Rename(filepath.Join(src, "b"), filepath.Join(src, "b.real")))
			require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(src, "b")))
		}
	})
	require.True(t, swapped, "the walk visits b")
	file, ok := found["b/key"]
	require.True(t, ok, "the scan finds b/key")

	assert.Equal(t, int64(len(public)), file.Size, "the size of the file the scan identified")
	assert.True(t, file.ModTime.Equal(inTime), "its modification time, not %s", file.ModTime)
	atime, err := time.Parse(time.RFC3339, file.Metadata["atime"])
	require.NoError(t, err)
	assert.True(t, atime.Equal(inTime), "its access time, not %s", atime)
}
