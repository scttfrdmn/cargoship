package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigEdit_RemoveUnedited pins #2892 review round 8, on every OS:
// once the editor failed, config --edit removes the example it created only
// while that is still as it wrote it, a regular file holding the same bytes.
// A file that was there before, one changed since, and anything else at the
// path are kept.
func TestConfigEdit_RemoveUnedited(t *testing.T) {
	const example = "# example\naws:\n  region: us-west-2\n"
	for _, tc := range []struct {
		name string
		// before is whether a file holding example was there before the
		// edit started.
		before bool
		// then changes the file once the edit started, as an editor might.
		then    func(t *testing.T, path string)
		removed bool
		// gone is whether nothing is at the path afterwards.
		gone bool
	}{
		{name: "created, then left as written", removed: true, gone: true},
		{name: "created, then changed", then: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte(example+"# mine\n"), 0o600))
		}},
		{name: "created, then emptied", then: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, nil, 0o600))
		}},
		{name: "created, then removed", then: func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
		}, gone: true},
		{name: "created, then replaced by a directory", then: func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700))
		}},
		{name: "created, then replaced by a link to the same text", then: func(t *testing.T, path string) {
			other := filepath.Join(t.TempDir(), "other.yaml")
			require.NoError(t, os.WriteFile(other, []byte(example), 0o600))
			require.NoError(t, os.Remove(path))
			if err := os.Symlink(other, path); err != nil {
				t.Skipf("can't make a symbolic link here: %v", err)
			}
		}},
		{name: "there before, holding the example", before: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cargoship.yaml")
			if tc.before {
				require.NoError(t, os.WriteFile(path, []byte(example), 0o600))
			}
			e, err := StartConfigEdit(path, example)
			require.NoError(t, err)
			require.Equal(t, !tc.before, e.Created)
			if tc.then != nil {
				tc.then(t, path)
			}

			removed, err := e.RemoveUnedited()
			require.NoError(t, err)
			assert.Equal(t, tc.removed, removed)
			if _, err := os.Lstat(path); tc.gone {
				assert.ErrorIs(t, err, os.ErrNotExist)
			} else {
				assert.NoError(t, err, "a file it was to keep was removed")
			}
		})
	}
}
