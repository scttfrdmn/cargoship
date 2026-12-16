//go:build unix

package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDryRunRefusal_RefusesADestinationItCantMake pins #2146 review I1.
// RestoreRefusal makes a destination that isn't there first, and refuses
// the restore when it can't, before any retrieval (#2128). DryRunRefusal
// took any destination that isn't there for one the restore makes empty,
// so a dry run into a directory that can't be written to said nothing, and
// the restore was refused: "create destination directory: mkdir …:
// permission denied". It now refuses it as RestoreRefusal does, and makes
// nothing. A destination under a file is refused as RestoreRefusal
// refuses it too (N3).
func TestDryRunRefusal_RefusesADestinationItCantMake(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root makes a directory in one without write permission")
	}
	top := t.TempDir()
	locked := filepath.Join(top, "locked")
	require.NoError(t, os.Mkdir(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	file := filepath.Join(top, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	none := refusalCases[len(refusalCases)-1] // nothing else to refuse

	for _, tc := range []struct{ name, dest, says string }{
		{"in a directory that can't be written to", filepath.Join(locked, "out"), "permission denied"},
		{"two levels down in it", filepath.Join(locked, "out", "deeper"), "permission denied"},
		{"under a file", filepath.Join(file, "out"), "not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se, targets := none.extractor()
			got := se.DryRunRefusal(targets, tc.dest)
			require.Error(t, got, "the restore can't make it")
			assert.ErrorContains(t, got, "create destination directory: mkdir ")
			assert.ErrorContains(t, got, tc.says)
			assert.Equal(t, []string{"file", "locked"}, names(t, top), "a dry run makes nothing")
			assert.Empty(t, names(t, locked))

			se, targets = none.extractor()
			assert.EqualError(t, got, se.RestoreRefusal(t.Context(), targets, tc.dest).Error(), "as RestoreRefusal refuses it")
		})
	}

	se, targets := none.extractor()
	assert.NoError(t, se.DryRunRefusal(targets, filepath.Join(top, "out", "deeper")), "one it can make")
	assert.Equal(t, []string{"file", "locked"}, names(t, top), "and doesn't")
}
