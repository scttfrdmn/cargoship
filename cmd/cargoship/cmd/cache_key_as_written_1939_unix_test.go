//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCacheKeyPathAsWritten pins #1939 for each watch path watchRoot takes:
// the source path an agent before v0.52.0 keyed its manifest cache entry by
// is the directory watchRoot gave then. That was the path as written, and,
// for a link it followed, what EvalSymlinks gave for the path, which is
// relative for a relative path through a relative link. watchRoot makes that
// absolute now, so the key moved too. #3170: the cycle looks for an entry
// under that key, and refuses one with the format floor's way on, since
// every one there is a release's before v0.58.0.
func TestCacheKeyPathAsWritten(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, d := range []string{"src", "data"} {
		require.NoError(t, os.Mkdir(filepath.Join(base, d), 0o750))
	}
	require.NoError(t, os.Symlink("data", filepath.Join(base, "rel")))
	require.NoError(t, os.Symlink(filepath.Join(base, "data"), filepath.Join(base, "abs")))
	t.Chdir(base)

	for _, tc := range []struct{ path, want string }{
		{"src", "src"},
		{"./src", "./src"},
		{"src/", "src/"},
		{filepath.Join(base, "src"), filepath.Join(base, "src")},
		{"rel", "data"},
		{"rel/", "data"},
		{"abs", filepath.Join(base, "data")},
		{filepath.Join(base, "rel"), filepath.Join(base, "data")},
		{"missing", "missing"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			dir, _, err := watchRoot(tc.path, true, "", rootLinkHints{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, cacheKeyPathAsWritten(tc.path, dir))
		})
	}
}
