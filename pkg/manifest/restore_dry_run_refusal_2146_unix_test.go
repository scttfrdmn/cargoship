//go:build linux || darwin

package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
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
//
// Round 3:
//   - N1b: on Linux, faccessat2 with AT_EACCESS is mkdir's own check, so
//     its EACCES refuses the restore whatever; it was a ConditionalRefusal,
//     which only macOS's check, and Linux's without faccessat2, needs
//     (mkdirCheckIsDefinite);
//   - N1c: where the destination's refusal is conditional, files that
//     collide on any destination are the reason given, which the restore
//     gives wherever it can make the destination: it gave the destination's;
//   - N1a: and where the files' refusal is conditional too, both are said:
//     only the destination's was, which read as if a restore that can make
//     it goes ahead.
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
	caseOnly := refusalCase{name: "names that differ only in case", files: []FileEntry{{Path: "/src/x.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/X.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	before := names(t, top)
	definite := mkdirCheckIsDefinite(t, top)

	for _, tc := range []struct {
		name, dest, says string
		c                refusalCase
		may              bool // decided by a check that can be stricter than mkdir's (R1), unless definite (N1b)
	}{
		{"in a directory that can't be written to", filepath.Join(locked, "out"), "permission denied", none, true},
		{"two levels down in it", filepath.Join(locked, "out", "deeper"), "permission denied", none, true},
		{"in it, with files that collide on any destination", filepath.Join(locked, "out"), "permission denied", collide, true},
		{"in it, with names that differ only in case", filepath.Join(locked, "out"), "permission denied", caseOnly, true},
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
			switch {
			case tc.may && !definite && tc.c.name == collide.name:
				// N1c: refused whatever; where the restore can make the
				// destination, for the files, which it then refuses for.
				assert.False(t, errors.As(got, &cond), "refused whatever: %v", got)
				assert.ErrorIs(t, got, ErrOutputCollision, "the reason given wherever the restore can make it")
				assert.Equal(t, before, names(t, top), "neither makes anything")
				return
			case tc.may && !definite:
				require.ErrorAs(t, got, &cond, "access(2) can be stricter than mkdir")
				assert.Equal(t, "no ACL or privilege lets the restore create the destination there", cond.If)
				if tc.c.name == caseOnly.name {
					// N1a: and if one does, refused for the case.
					assert.Contains(t, got.Error(), "the destination ignores case", "both are said")
					require.NotNil(t, cond.Otherwise)
					assert.Equal(t, "the destination ignores case", cond.Otherwise.If)
					assert.ErrorIs(t, cond.Otherwise.Err, ErrOutputCollision)
					assert.Nil(t, cond.Otherwise.Otherwise)
				} else {
					assert.Nil(t, cond.Otherwise, "nothing else refuses it")
				}
				got = cond.Err
			default:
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

// TestMkdirAccess pins how canMakeIn decides (the #2448 review, round 3).
// A check that is mkdir's own, Linux's faccessat2, answers definitely, EACCES
// included (N1b). One the kernel doesn't have, or that a seccomp filter
// refuses, answers ENOSYS or EPERM, and the fallback answers instead, as
// one where there is none, macOS's: its EACCES isn't definite, and any
// other error, as EROFS, is what mkdir gives (N2). x/sys's own fallback
// checked the mode bits alone, and found no read-only volume.
func TestMkdirAccess(t *testing.T) {
	fails := func(err error) func() error { return func() error { return err } }
	for _, tc := range []struct {
		name            string
		check, fallback func() error
		definite        bool
		want            error
		fellBack        bool
	}{
		{"faccessat2 allows it", fails(nil), fails(syscall.EACCES), true, nil, false},
		{"faccessat2 refuses it", fails(syscall.EACCES), fails(nil), true, syscall.EACCES, false},
		{"faccessat2 finds a read-only volume", fails(syscall.EROFS), fails(nil), true, syscall.EROFS, false},
		{"no faccessat2, and access(2) refuses it", fails(syscall.ENOSYS), fails(syscall.EACCES), false, syscall.EACCES, true},
		{"no faccessat2, and access(2) finds a read-only volume", fails(syscall.ENOSYS), fails(syscall.EROFS), false,
			syscall.EROFS, true},
		{"faccessat2 refused by seccomp, and access(2) allows it", fails(syscall.EPERM), fails(nil), false, nil, true},
		{"no check, as on macOS", nil, fails(syscall.EACCES), false, syscall.EACCES, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fellBack := false
			fallback := func() error { fellBack = true; return tc.fallback() }
			definite, err := mkdirAccess(tc.check, fallback)
			assert.Equal(t, tc.definite, definite)
			assert.Equal(t, tc.fellBack, fellBack)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
		})
	}
}
