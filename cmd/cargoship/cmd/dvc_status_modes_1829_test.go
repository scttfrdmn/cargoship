package cmd

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDVCStatus_ModesOnThePath pins how dvc status reads an lstat's mode on
// the path of a file it couldn't open (#1829 review round 2), by the modes
// Go's Lstat gives on Windows since Go 1.23, which a test can't make every
// kind of: a junction or a mount point is ModeIrregular without ModeDir, and
// was taken for a file, so every file under one was reported "missing". A
// OneDrive folder is ModeDir with ModeIrregular, a directory the open reads
// through, so it isn't a link. And a reparse point that is neither a link
// nor a directory, such as a OneDrive placeholder file, gets a warning with
// the open's reason, which names its tag.
func TestDVCStatus_ModesOnThePath(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          fs.FileMode
		link, reparse bool
	}{
		{"a symbolic link", fs.ModeSymlink, true, false},
		{"ModeIrregular: a junction, a mount point or a reparse file (Windows)", fs.ModeIrregular, true, true},
		{"a OneDrive folder (Windows)", fs.ModeDir | fs.ModeIrregular, false, false},
		{"a directory", fs.ModeDir, false, false},
		{"a regular file", 0, false, false},
		{"a FIFO", fs.ModeNamedPipe, false, false},
		{"a device", fs.ModeDevice | fs.ModeCharDevice, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.link, linkOnPath(tc.mode), "as a directory on the path, a link")
			assert.Equal(t, tc.reparse, reparseFile(tc.mode), "as the file, a reparse point the warning names")
		})
	}
	assert.Equal(t, "a symbolic link", linkKind(fs.ModeSymlink))
	assert.Equal(t, "a junction, mount point or other reparse point", linkKind(fs.ModeIrregular))
}
