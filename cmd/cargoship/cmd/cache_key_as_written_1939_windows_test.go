//go:build windows

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCacheKeyPathAsWritten_Windows pins #1939 for the watch paths Windows
// takes that aren't absolute but aren't plain relative paths either (#1961
// review): \data is on the working directory's drive, and C:data in drive C's
// current directory. Neither is absolute to filepath.IsAbs, so the path an
// agent backs up now is another key, and the key before v0.52.0 is each as
// written, as for .\data and data\.
func TestCacheKeyPathAsWritten_Windows(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(base, "data"), 0o750))
	t.Chdir(base)

	for _, path := range []string{`\data`, `C:data`, `.\data`, `data\`} {
		t.Run(path, func(t *testing.T) {
			require.False(t, filepath.IsAbs(path))
			dir, _, err := watchRoot(path, true, "", rootLinkHints{})
			require.NoError(t, err)
			assert.Equal(t, path, cacheKeyPathAsWritten(path, dir))
		})
	}
}
