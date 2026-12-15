package archivefs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResolve_KeepsASpaceAtEitherEnd pins #2366: Resolve trimmed the white
// space around a path, so a name that begins or ends with a space resolved to
// another name, or to none. The archive shell now quotes a path (`" lead.txt"`),
// so what reaches Resolve is the name as written, and is kept.
func TestResolve_KeepsASpaceAtEitherEnd(t *testing.T) {
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "lead.txt", Size: 1, ModTime: time.Now()},
		{Path: " lead.txt", Size: 2, ModTime: time.Now()},
		{Path: "trail.txt", Size: 3, ModTime: time.Now()},
		{Path: "trail.txt ", Size: 4, ModTime: time.Now()},
		{Path: "dir /x.txt", Size: 5, ModTime: time.Now()},
	}}
	vfs := New(m)
	for _, tc := range []struct{ cwd, p, want string }{
		{"", " lead.txt", " lead.txt"},
		{"", "trail.txt ", "trail.txt "},
		{"", "/ lead.txt", " lead.txt"},
		{"dir ", "x.txt", "dir /x.txt"},
		{"", "dir ", "dir "},
		{"", "lead.txt", "lead.txt"},
	} {
		got := vfs.Resolve(tc.cwd, tc.p)
		assert.Equal(t, tc.want, got, "Resolve(%q, %q)", tc.cwd, tc.p)
	}

	if fe := vfs.Stat(vfs.Resolve("", " lead.txt")); assert.NotNil(t, fe) {
		assert.Equal(t, int64(2), fe.Size, "the leading-space file, not lead.txt")
	}
	if fe := vfs.Stat(vfs.Resolve("", "trail.txt ")); assert.NotNil(t, fe) {
		assert.Equal(t, int64(4), fe.Size, "the trailing-space file, not trail.txt")
	}
	assert.True(t, vfs.IsDir(vfs.Resolve("", "dir ")), "a directory whose name ends with a space")
}
