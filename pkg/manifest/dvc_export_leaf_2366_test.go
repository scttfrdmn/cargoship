package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateDVCFiles_RefusesWhatIsNotARegularFile pins #2366 item 1: only a
// regular file at <file>.dvc is an existing .dvc file to keep. A directory or
// a FIFO there counted as one: dvc export reported it skipped and exited 0,
// with no .dvc file for the file at all, the shape of #2301. It is refused,
// with --force too, and left as it was.
func TestGenerateDVCFiles_RefusesWhatIsNotARegularFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, leaf string)
		clause string
	}{
		{"a directory", func(t *testing.T, leaf string) {
			require.NoError(t, os.Mkdir(leaf, 0o700))
		}, "refusing to write data.txt.dvc: it is a directory"},
		{"a FIFO", func(t *testing.T, leaf string) {
			if err := mkfifoIfSupported(leaf); err != nil {
				t.Skipf("no FIFO here: %v", err)
			}
		}, "refusing to write data.txt.dvc: it is not a regular file"},
	} {
		for _, overwrite := range []bool{false, true} {
			name := tc.name
			if overwrite {
				name += ", with --force"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				leaf := filepath.Join(dir, "data.txt.dvc")
				tc.setup(t, leaf)
				before, err := os.Lstat(leaf)
				require.NoError(t, err)

				m := makeTestManifest([]FileEntry{{Path: "data.txt", Size: 5, ContentHash: "abc", S3Key: "k"}})
				var skipped []string
				n, err := m.GenerateDVCFiles(dir, &DVCGenerateOptions{Overwrite: overwrite,
					OnSkip: func(p string) { skipped = append(skipped, p) }})
				require.Error(t, err, "what is at data.txt.dvc isn't a .dvc file to keep")
				assert.Contains(t, err.Error(), tc.clause)
				assert.Zero(t, n)
				assert.Empty(t, skipped, "it isn't reported kept")

				after, err := os.Lstat(leaf)
				require.NoError(t, err)
				assert.Equal(t, before.Mode().Type(), after.Mode().Type(), "what is at data.txt.dvc is left as it was")
			})
		}
	}
}
