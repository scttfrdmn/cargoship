package cmd

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseMixedRoot_AWindowsRootsCase pins #1826's failure scenario on the
// upload side: `upload c:\data --incremental --prev-manifest` on a version of
// `C:\data` exited 2 as a version of another source root. NTFS and SMB
// compare names without case, and GetFullPathName keeps the case the user
// typed, so it is the same root. A POSIX root keeps its case. here is the
// upload's root as filepath.Abs gives it.
func TestRefuseMixedRoot_AWindowsRootsCase(t *testing.T) {
	for _, c := range []struct {
		prev, file, here string
		mixed            bool
	}{
		{`C:\data`, `C:\data\x.txt`, `c:\data`, false},
		{`C:\Data`, `C:\Data\x.txt`, `C:\data`, false},
		{`\\server\share`, `\\server\share\x.txt`, `\\SERVER\share`, false},
		{"//server/share", "//server/share/x.txt", `\\SERVER\share`, false},
		{"/data", "/data/x.txt", "/Data", true},
	} {
		prev := &manifest.Manifest{UploadID: "u1", SourcePath: c.prev,
			Files: []manifest.FileEntry{{Path: c.file, S3Key: "uploads/u1/files/x.txt"}}}
		err := refuseMixedRoot(io.Discard, prev, c.here, mixedRootsRuleOf(false), incrementalWay{})
		if c.mixed {
			assert.True(t, errors.Is(err, ErrUsage), "%q on %q: %v", c.here, c.prev, err)
		} else {
			assert.NoError(t, err, "%q on %q", c.here, c.prev)
		}
	}
}
