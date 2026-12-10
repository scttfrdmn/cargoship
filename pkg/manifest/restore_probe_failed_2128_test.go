package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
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
		collides bool   // ErrOutputCollision
		assumed  bool   // ErrProbeFailed, and the probe's error
		hint     string // what the refusal says of the destination's case, if anything
	}{
		{"a case pair, on a probe that failed", byCase, false, true, failed, true, true,
			"the destination filesystem is assumed to ignore case"},
		{"a case pair, on a probe that answered", byCase, false, true, nil, true, false, "the destination filesystem ignores case"},
		{"a case pair, on a probe that found case kept", byCase, false, false, nil, false, false, ""},
		{"a case pair, on a probe that failed and assumed case kept", byCase, false, false, failed, false, false, ""},
		{"a --flatten pair, on a probe that failed", byFlatten, true, true, failed, true, false, ""},
		{"a case pair beside a --flatten pair, on a probe that failed", append(append([]FileEntry{}, byCase...), byFlatten...),
			true, true, failed, true, false, "the destination filesystem is assumed to ignore case"},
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
			// #2128 delta review, nit: an assumed answer isn't stated as fact.
			if tc.hint != "" {
				assert.ErrorContains(t, err, "; "+tc.hint+")")
			} else {
				assert.NotContains(t, err.Error(), "ignore case")
				assert.NotContains(t, err.Error(), "ignores case)")
			}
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
				assert.ErrorContains(t, err, "; the destination volume makes 8.3 short names (Windows)")
				assert.NotErrorIs(t, err, ErrProbeFailed)
				return
			}
			// #2128 delta review, nit: an assumed answer isn't stated as fact.
			assert.ErrorContains(t, err, "; the destination volume is assumed to make 8.3 short names (Windows)")
			assert.ErrorIs(t, err, ErrProbeFailed)
			assert.ErrorIs(t, err, failed)
			assert.ErrorContains(t, err, "so the restore assumed its volume makes 8.3 short names: "+failed.Error())
		})
	}
}

// TestRestoreRefusal_ANormalizationPairOnAFailedProbe pins the second
// pass's normalization answer (#2128 review, delta Low 1): café.txt stored
// composed (NFC) and decomposed (NFD) are one path only on a destination
// that ignores normalization. On a probe that failed, as macOS's assumes
// one does, the pair is refused with ErrProbeFailed. Beside a Foo/foo pair
// on a case probe that answered, the refusal holds whatever the
// normalization probe would answer: a collision only.
func TestRestoreRefusal_ANormalizationPairOnAFailedProbe(t *testing.T) {
	failed := fmt.Errorf("normalization probe: %w", &fs.PathError{Op: "openat", Path: ".cargoship-norm-probe-0a1b2c3d4e5f-e\u0301",
		Err: fs.ErrPermission})
	byNorm := []FileEntry{{Path: "/src/caf\u00e9.txt", Size: 1}, {Path: "/src/cafe\u0301.txt", Size: 1}}
	byCase := []FileEntry{{Path: "/src/Foo.txt", Size: 1}, {Path: "/src/foo.txt", Size: 1}}
	for _, tc := range []struct {
		name    string
		files   []FileEntry
		assumed bool
	}{
		{"an NFC/NFD pair", byNorm, true},
		{"an NFC/NFD pair beside a Foo/foo pair the case probe answered", append(append([]FileEntry{}, byNorm...), byCase...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := refusalCase{files: tc.files}
			se, targets := c.extractor()
			se.caseProbe = func(*os.Root) (bool, error) { return true, nil }
			se.normProbe = func(*os.Root) (bool, error) { return true, failed }
			err := se.RestoreRefusal(t.Context(), targets, c.destWith(t))
			require.ErrorIs(t, err, ErrOutputCollision)
			// #2128 delta review, nit: an assumed answer isn't stated as fact.
			assert.ErrorContains(t, err, "the destination filesystem is assumed to ignore Unicode normalization (NFC/NFD)")
			assert.NotContains(t, err.Error(), "filesystem ignores Unicode normalization")
			if !tc.assumed {
				assert.ErrorContains(t, err, "the destination filesystem ignores case;", "the case probe answered")
				assert.NotErrorIs(t, err, ErrProbeFailed, "Foo/foo is one path whatever normalization does")
				return
			}
			assert.ErrorIs(t, err, ErrProbeFailed)
			assert.ErrorIs(t, err, fs.ErrPermission, "the probe's error")
			assert.ErrorContains(t, err, "so the restore assumed it ignores Unicode normalization: "+failed.Error())
		})
	}

	// With the real probes, on macOS, which takes a destination it can't
	// probe to ignore both case and normalization: a read-only one.
	t.Run("an NFC/NFD pair on a read-only destination, with the real probes", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("only macOS assumes a destination it can't probe ignores normalization")
		}
		if os.Geteuid() == 0 {
			t.Skip("root writes in a read-only directory")
		}
		c := refusalCase{files: byNorm}
		se, targets := c.extractor()
		dest := c.destWith(t)
		require.NoError(t, os.Chmod(dest, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dest, 0o700) })
		err := se.RestoreRefusal(t.Context(), targets, dest)
		require.ErrorIs(t, err, ErrOutputCollision)
		assert.ErrorIs(t, err, ErrProbeFailed)
		assert.ErrorIs(t, err, fs.ErrPermission, "the probe's error")
		assert.ErrorContains(t, err, "so the restore assumed it ignores case: case probe: ")
		assert.ErrorContains(t, err, "; and it ignores Unicode normalization: normalization probe: ")
	})
}

// TestAskedOnce pins the short-name probe's wrapping (shortNamesProbe,
// #2128 delta review, Low 2): asked once, it keeps its answer and why it is
// assumed, every time it is asked, and so carries the assumption into the
// restore's second pass, where an 8.3 pair it alone makes one path is
// refused with ErrProbeFailed. Dropping why left the pair a collision only.
func TestAskedOnce(t *testing.T) {
	failed := errors.New("short-name probe: GetShortPathName: The request is not supported")
	asked := 0
	probe := askedOnce(func() (bool, error) { asked++; return true, failed })
	for range 2 {
		makes, assumed := probe()
		assert.True(t, makes)
		assert.ErrorIs(t, assumed, failed)
	}
	assert.Equal(t, 1, asked, "asked once")

	m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: "/src/LongFileName.txt"}, {Path: "/src/LONGFI~1.TXT"}}}
	entries := []*FileEntry{&m.Files[0], &m.Files[1]}
	se := NewSelectiveExtractor(m, nil, 0)
	se.caseProbe = func(*os.Root) (bool, error) { return true, nil }
	se.normProbe = func(*os.Root) (bool, error) { return false, nil }
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	_, _, err = se.collisionsProbing(root, dest, entries, askedOnce(func() (bool, error) { return true, failed }))
	require.ErrorIs(t, err, ErrOutputCollision)
	assert.ErrorIs(t, err, ErrProbeFailed, "the assumption reaches the second pass")
	assert.ErrorIs(t, err, failed)
	_, _, err = se.collisionsProbing(root, dest, entries, askedOnce(func() (bool, error) { return true, nil }))
	require.ErrorIs(t, err, ErrOutputCollision)
	assert.NotErrorIs(t, err, ErrProbeFailed, "a probe that answered")
}
