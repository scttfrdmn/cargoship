//go:build linux || darwin

package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDryRunRetrievalRefusal_ADirectoryItCanWriteInButNotRead pins #2504.
// The restore writes through os.Root, which opens the destination, and each
// directory under it on the way to the one a file goes in, for reading. A
// dry run asked of that directory only what mkdir needs, write and search,
// so one the restore can write in but not read (0333) passed the dry run,
// and RestoreRefusal refused it: "dry run says fine, restore refuses". It
// now asks read and search of each, and refuses as RestoreRefusal does.
func TestDryRunRetrievalRefusal_ADirectoryItCanWriteInButNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without read permission")
	}
	for _, tc := range []struct {
		name  string
		modes map[string]os.FileMode // directories under the destination, "" for itself, and their modes
		files []FileEntry
		says  string // {dest} is the destination
		ifs   string // what a refusal the restore may make is made for; "" for one it makes whatever
	}{
		{"files in a directory it can't read", map[string]os.FileMode{"wx": 0o333},
			[]FileEntry{{Path: "/src/wx/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}},
			"write in destination directory {dest}/wx: permission denied", writeIf},
		{"a directory the restore makes in one it can't read", map[string]os.FileMode{"wx": 0o333},
			[]FileEntry{{Path: "/src/wx/new/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}},
			"create destination directory: mkdir {dest}/wx/new: permission denied", mkdirIf},
		{"files under a directory it can't read", map[string]os.FileMode{"a": 0o333, "a/b": 0o755},
			[]FileEntry{{Path: "/src/a/b/c.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}},
			"write in destination directory {dest}/a/b: permission denied", writeIf},
		{"a destination it can't read", map[string]os.FileMode{"": 0o333},
			[]FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}},
			// DryRunRefusal opens it, as the restore does: refused whatever.
			"open destination directory: open {dest}: permission denied", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "dest")
			require.NoError(t, os.Mkdir(dest, 0o700))
			dirs := make([]string, 0, len(tc.modes))
			for d := range tc.modes {
				dirs = append(dirs, d)
			}
			slices.Sort(dirs) // a parent before what is under it
			for _, d := range dirs {
				if d != "" {
					require.NoError(t, os.Mkdir(filepath.Join(dest, d), 0o700))
				}
			}
			for _, d := range slices.Backward(dirs) {
				require.NoError(t, os.Chmod(filepath.Join(dest, d), tc.modes[d]))
			}
			t.Cleanup(func() {
				for _, d := range dirs {
					_ = os.Chmod(filepath.Join(dest, d), 0o700)
				}
			})
			says := strings.ReplaceAll(tc.says, "{dest}", dest)

			c := refusalCase{files: tc.files}
			se, targets := c.extractor()
			want := se.RestoreRefusal(t.Context(), targets, dest)
			require.EqualError(t, want, says, "the restore's refusal")

			se, targets = c.extractor()
			got := se.DryRunRetrievalRefusal(targets, dest)
			require.Error(t, got, "the dry run refuses it too")
			var cond *ConditionalRefusal
			if tc.ifs == "" || mkdirCheckIsDefinite(t, dest) {
				assert.False(t, errors.As(got, &cond), "the kernel's own check: %v", got)
				assert.EqualError(t, got, says, "as RestoreRefusal refuses it")
				return
			}
			require.ErrorAs(t, got, &cond, "a check that can be stricter than the restore's")
			assert.Equal(t, tc.ifs, cond.If)
			assert.EqualError(t, cond.Err, says, "as RestoreRefusal refuses it")
		})
	}
}
