//go:build linux || darwin

package manifest

import (
	"errors"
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
//
// The #2448 review, round 2:
//   - R1: a directory that can't be written to is read with access(2),
//     which an ACL or a privilege can make stricter than mkdir, so that
//     refusal is a ConditionalRefusal, unless the restore is refused
//     whatever, as for files that collide on any destination;
//   - R2: a destination that is, or is under, a dangling symlink was taken
//     for one that isn't there, which the restore makes, and it is refused;
//   - R3: one in a directory that can't be searched was refused as "open
//     destination directory", where the restore says "create destination
//     directory: mkdir".
func TestDryRunRefusal_RefusesADestinationItCantMake(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root makes a directory in one without write or search permission")
	}
	top := t.TempDir()
	locked := filepath.Join(top, "locked")
	require.NoError(t, os.Mkdir(locked, 0o500))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	unsearchable := filepath.Join(top, "unsearchable")
	require.NoError(t, os.Mkdir(unsearchable, 0o600))
	t.Cleanup(func() { _ = os.Chmod(unsearchable, 0o700) })
	file := filepath.Join(top, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	dangling := filepath.Join(top, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(top, "nothere"), dangling))
	collide, none := refusalCases[0], refusalCases[len(refusalCases)-1]
	before := names(t, top)

	for _, tc := range []struct {
		name, dest, says string
		c                refusalCase
		may              bool // decided by access(2) (R1)
	}{
		{"in a directory that can't be written to", filepath.Join(locked, "out"), "permission denied", none, true},
		{"two levels down in it", filepath.Join(locked, "out", "deeper"), "permission denied", none, true},
		{"in it, with files that collide on any destination", filepath.Join(locked, "out"), "permission denied", collide, false},
		{"under a file", filepath.Join(file, "out"), "not a directory", none, false},
		{"under a dangling symlink", filepath.Join(dangling, "out"), "no such file or directory", none, false},
		{"a dangling symlink", dangling, "file exists", none, false},
		{"in a directory that can't be searched", filepath.Join(unsearchable, "out"), "permission denied", none, false},
		{"two levels down in that", filepath.Join(unsearchable, "out", "deeper"), "permission denied", none, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se, targets := tc.c.extractor()
			got := se.DryRunRefusal(targets, tc.dest)
			require.Error(t, got, "the restore can't make it")
			se, targets = tc.c.extractor()
			want := se.RestoreRefusal(t.Context(), targets, tc.dest)
			require.Error(t, want, "nor can RestoreRefusal")

			var cond *ConditionalRefusal
			if tc.may {
				require.ErrorAs(t, got, &cond, "access(2) can be stricter than mkdir")
				assert.Equal(t, "no ACL or privilege lets the restore create the destination there", cond.If)
				got = cond.Err
			} else {
				assert.False(t, errors.As(got, &cond), "refused whatever: %v", got)
			}
			assert.ErrorContains(t, got, "create destination directory: mkdir ")
			assert.ErrorContains(t, got, tc.says)
			assert.EqualError(t, got, want.Error(), "as RestoreRefusal refuses it")
			assert.Equal(t, before, names(t, top), "neither makes anything")
			assert.Empty(t, names(t, locked))
		})
	}

	se, targets := none.extractor()
	assert.NoError(t, se.DryRunRefusal(targets, filepath.Join(top, "out", "deeper")), "one it can make")
	assert.Equal(t, before, names(t, top), "and doesn't")
}
