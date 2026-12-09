//go:build !windows

package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreRefusal_ADestinationItCantMake pins #2128's check when the
// destination can't be made: it returns why, as BatchRestore's MkdirAll
// would, so the restore requests no retrieval, and it makes nothing. A
// parent it can't write in stands for any such failure.
func TestRestoreRefusal_ADestinationItCantMake(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in a directory without write permission")
	}
	top := t.TempDir()
	locked := filepath.Join(top, "locked")
	require.NoError(t, os.Mkdir(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	c := refusalCases[len(refusalCases)-1] // nothing to refuse
	se, targets := c.extractor()
	err := se.RestoreRefusal(t.Context(), targets, filepath.Join(locked, "out", "deeper"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "create destination directory")
	assert.ErrorIs(t, err, os.ErrPermission)
	entries, rerr := os.ReadDir(locked)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nothing is made there")
}
