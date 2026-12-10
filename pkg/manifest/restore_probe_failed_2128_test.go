package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreRefusal_ACollisionOnAFailedProbe pins #2128 review: a
// collision that holds only by an answer the restore assumed about its
// destination, because the probe that asks failed (a destination briefly
// full or read-only), is refused with ErrProbeFailed beside
// ErrOutputCollision, and the refusal names the probe's error, so that a
// check of a job leaves it pending. With the probe answering, the same pair
// is a collision only, and so is one that holds whatever the destination
// (--flatten's), with or beside it.
func TestRestoreRefusal_ACollisionOnAFailedProbe(t *testing.T) {
	failed := fmt.Errorf("case probe: %w", &fs.PathError{Op: "openat", Path: ".cargoship-case-probe-0a1b2c3d4e5f-Aa",
		Err: fs.ErrPermission})
	byCase := []FileEntry{{Path: "/src/Foo.txt", Size: 1}, {Path: "/src/foo.txt", Size: 1}}
	byFlatten := []FileEntry{{Path: "/src/x/config.txt", Size: 1}, {Path: "/src/y/config.txt", Size: 1}}
	for _, tc := range []struct {
		name     string
		files    []FileEntry
		flatten  bool
		folds    bool
		probeErr error
		collides bool // ErrOutputCollision
		assumed  bool // ErrProbeFailed, and the probe's error
	}{
		{"a case pair, on a probe that failed", byCase, false, true, failed, true, true},
		{"a case pair, on a probe that answered", byCase, false, true, nil, true, false},
		{"a case pair, on a probe that found case kept", byCase, false, false, nil, false, false},
		{"a case pair, on a probe that failed and assumed case kept", byCase, false, false, failed, false, false},
		{"a --flatten pair, on a probe that failed", byFlatten, true, true, failed, true, false},
		{"a case pair beside a --flatten pair, on a probe that failed", append(append([]FileEntry{}, byCase...), byFlatten...),
			true, true, failed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := refusalCase{files: tc.files, flatten: tc.flatten}
			se, targets := c.extractor()
			asked := 0
			se.caseProbe = func(*os.Root) (bool, error) { asked++; return tc.folds, tc.probeErr }
			dest := c.destWith(t)
			err := se.RestoreRefusal(t.Context(), targets, dest)
			assert.Equal(t, 1, asked, "the destination is probed once")
			assert.Empty(t, dirEntries(t, dest), "nothing is written")
			if !tc.collides {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrOutputCollision)
			if !tc.assumed {
				assert.NotErrorIs(t, err, ErrProbeFailed, "the collision holds whatever the destination")
				return
			}
			assert.ErrorIs(t, err, ErrProbeFailed)
			assert.ErrorIs(t, err, fs.ErrPermission, "the probe's error")
			assert.ErrorContains(t, err, "1 output path collision(s)")
			assert.ErrorContains(t, err, "/src/Foo.txt and /src/foo.txt both restore to foo.txt")
			assert.ErrorContains(t, err, "the destination couldn't be probed, so the restore assumed it ignores case: "+
				"case probe: openat .cargoship-case-probe-0a1b2c3d4e5f-Aa: permission denied")
		})
	}
}

// TestRestoreRefusal_AShortNamePairOnAFailedProbe pins the same for #2071's
// 8.3 pair, through the short-name probe's seam: the probe fails closed, so
// a volume it can't ask is taken to make short names, and a pair it alone
// makes one path is refused with ErrProbeFailed. With the probe answering,
// it is a collision only.
func TestRestoreRefusal_AShortNamePairOnAFailedProbe(t *testing.T) {
	failed := errors.New("short-name probe: open cargoship-restore-probe-0a1b2c3d.tmp: not enough space on the disk")
	files := []FileEntry{{Path: "/src/LongFileName.txt", Size: 1}, {Path: "/src/LONGFI~1.TXT", Size: 1}}
	for _, probeErr := range []error{failed, nil} {
		t.Run(fmt.Sprintf("probe error %v", probeErr), func(t *testing.T) {
			c := refusalCase{files: files}
			se, targets := c.extractor()
			se.caseProbe = func(*os.Root) (bool, error) { return true, nil }
			asked := 0
			se.probe = func(*os.Root, string) func() (bool, error) {
				return func() (bool, error) { asked++; return true, probeErr }
			}
			err := se.RestoreRefusal(t.Context(), targets, c.destWith(t))
			require.ErrorIs(t, err, ErrOutputCollision)
			assert.ErrorContains(t, err, "restore under one name there")
			assert.Equal(t, 1, asked, "the volume is asked once")
			if probeErr == nil {
				assert.NotErrorIs(t, err, ErrProbeFailed)
				return
			}
			assert.ErrorIs(t, err, ErrProbeFailed)
			assert.ErrorIs(t, err, failed)
			assert.ErrorContains(t, err, "so the restore assumed its volume makes 8.3 short names: "+failed.Error())
		})
	}
}
