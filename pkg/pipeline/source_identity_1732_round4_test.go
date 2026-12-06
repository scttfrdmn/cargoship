package pipeline

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReparsePointError_NamesWhatItIs pins the third item of the #1732
// security review's round 4. On Windows a file that is a reparse point is
// refused when it is opened, and each was said to be "now a symlink". A Data
// Deduplication file is no link, and it was there at the scan. The error
// names what it is from its reparse tag.
func TestReparsePointError_NamesWhatItIs(t *testing.T) {
	const path = `C:\src\d\f.dat`
	for _, tc := range []struct {
		name      string
		tag       uint32
		want, not string
	}{
		{"a symbolic link", 0xA000000C, "is now a symlink", ""},
		{"a tag that couldn't be read", 0, "is now a symlink", ""},
		{"a deduplicated file", 0x80000013,
			"is a deduplicated file (Windows Data Deduplication), which cargoship can't read safely", "symlink"},
		{"a cloud file", 0x9000101A, "is a reparse point (tag 0x9000101A), not a regular file cargoship can read safely", "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := reparsePointError(path, tc.tag)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, strconv.Quote(path))
			if tc.not != "" {
				assert.NotContains(t, err.Error(), tc.not)
			}
		})
	}
}

// TestWindowsReparsePoints_OneRuleForTheScanAndTheOpen pins the #1732
// review's round 5, nit 4. The scan walked a directory that is a reparse
// point but no link (a OneDrive folder, 0x9000601A) as a directory, and the
// open refused every reparse point on a file's path, so each file under a
// OneDrive folder failed the run. Both now go by whether the tag is a name
// surrogate (IsReparseTagNameSurrogate, 0x20000000): one is a link, which
// neither follows, and any other is the directory it is. A tag that couldn't
// be read is a link.
func TestWindowsReparsePoints_OneRuleForTheScanAndTheOpen(t *testing.T) {
	const path, dir, reparse = `C:\src\d\f.dat`, fileAttributeDirectory, fileAttributeReparsePoint
	for _, tc := range []struct {
		name  string
		attrs uint32
		tag   uint32
		want  os.FileMode // the scan's
	}{
		{"a directory", dir, 0, os.ModeDir},
		{"a symbolic link", dir | reparse, 0xA000000C, os.ModeSymlink},
		{"a junction", dir | reparse, 0xA0000003, os.ModeSymlink},
		{"a WSL symbolic link", dir | reparse, 0xA000001D, os.ModeSymlink},
		{"a tag that couldn't be read", dir | reparse, 0, os.ModeSymlink},
		{"a OneDrive folder", dir | reparse, 0x9000601A, os.ModeDir},
		{"a cloud folder", dir | reparse, 0x9000001A, os.ModeDir},
		{"another non-surrogate tag", dir | reparse, 0x80000017, os.ModeDir},
		{"a file", 0, 0, 0},
		{"a deduplicated file", reparse, 0x80000013, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := windowsScanMode(tc.attrs, tc.tag)
			assert.Equal(t, tc.want, mode, "the scan's type, tag %#x", tc.tag)
			err := windowsPathDir(path, "d", tc.attrs, tc.tag)
			switch tc.want {
			case os.ModeDir:
				assert.NoError(t, err, "the open reads through what the scan walks")
			case os.ModeSymlink:
				assert.ErrorContains(t, err, "d on its path is now a symlink", "and follows no link the scan doesn't")
			default:
				assert.ErrorContains(t, err, "d on its path is no longer a directory")
			}
			assert.Equal(t, tc.want == os.ModeSymlink, reparseIsLink(tc.tag) && tc.attrs&reparse != 0)
		})
	}
}
