//go:build windows

package manifest

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestShortNamesProbe_AFailedProbe pins the Windows wiring of the
// short-name probe (#2128 delta review, Low 2). makesShortNames fails
// closed: on a root it can't write in, here a closed one, it answers that
// the volume makes short names, and why it assumed so. shortNamesProbe
// keeps both, each time it is asked, and the restore's collision check
// carries the assumption into its second pass: an 8.3 pair the volume
// alone makes one path is refused with ErrProbeFailed, not as a collision
// that holds whatever the destination.
func TestShortNamesProbe_AFailedProbe(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	require.NoError(t, root.Close()) // so each probe of it fails

	makes, assumed := makesShortNames(root, dest, io.Discard)
	assert.True(t, makes, "it fails closed")
	assert.ErrorIs(t, assumed, os.ErrClosed)
	assert.ErrorContains(t, assumed, "short-name probe: ")

	probe := shortNamesProbe(root, dest, io.Discard)
	require.NotNil(t, probe, "Windows probes")
	for range 2 {
		makes, assumed = probe()
		assert.True(t, makes)
		assert.ErrorIs(t, assumed, os.ErrClosed, "why, each time it is asked")
	}

	m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: "/src/LongFileName.txt"}, {Path: "/src/LONGFI~1.TXT"}}}
	entries := []*FileEntry{&m.Files[0], &m.Files[1]}
	se := NewSelectiveExtractor(m, nil, 0)
	se.caseProbe = func(*os.Root) (bool, error) { return true, nil }
	se.normProbe = func(*os.Root) (bool, error) { return false, nil }
	_, _, err = se.collisionsProbing(root, dest, entries, shortNamesProbe(root, dest, io.Discard))
	require.ErrorIs(t, err, ErrOutputCollision)
	assert.ErrorIs(t, err, ErrProbeFailed, "the assumption reaches the second pass")
	assert.ErrorIs(t, err, os.ErrClosed, "the probe's error")
	assert.ErrorContains(t, err, "so the restore assumed its volume makes 8.3 short names: short-name probe: ")
}
