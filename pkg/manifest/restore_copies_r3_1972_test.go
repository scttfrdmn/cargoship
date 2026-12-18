package manifest

import (
	"fmt"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orders1972 are the orders of three entries in which the first, another
// file, comes first, between the other two, and last.
var orders1972 = [][3]int{{0, 1, 2}, {1, 0, 2}, {1, 2, 0}}

// orderName1972 says where order puts the first entry: "first", "between"
// or "last".
func orderName1972(order [3]int) string {
	return [3]string{"first", "between", "last"}[slices.Index(order[:], 0)]
}

// TestBatchRestore_ACopyIsFoundWhateverCameFirst pins #2017 review round 3's
// L-1. A restore compared each entry only with the first to claim its path,
// so another file at that path, recorded before a file's copies, hid them:
//   - X.txt beside x.txt's copies, on a destination that ignores case;
//   - b/x.txt beside a/x.txt's copies under --flatten, which CheckKeepCopies
//     missed too, on every destination.
//
// A --keep-copy of one of the copies was then refused as naming no copy, and
// each copy was counted as a collision. Now, in every order, the copies are
// found and the --keep-copy is taken. The restore is refused for the one
// collision there is, or, on a destination that tells X.txt from x.txt,
// writes both files.
func TestBatchRestore_ACopyIsFoundWhateverCameFirst(t *testing.T) {
	probe, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	fold, _ := caseInsensitive(probe, io.Discard)
	require.NoError(t, probe.Close())
	for _, c := range []struct {
		name             string
		other, a0, a     FileEntry
		keep, written    string
		flatten, onePath bool // whether the other file and x.txt are one path here
	}{
		{"case", entry1972(`C:\Data\X.txt`, 3, march1972(3, 9, 0)), entry1972(`C:\Data\x.txt`, 4, march1972(1, 10, 0)),
			entry1972(`c:\data\x.txt`, 5, march1972(2, 11, 30)), "c:/data/x.txt", "x.txt", false, fold},
		{"--flatten", entry1972(`C:\Data\b\x.txt`, 3, march1972(3, 9, 0)), entry1972(`C:\Data\a\x.txt`, 4, march1972(1, 10, 0)),
			entry1972(`c:\data\a\x.txt`, 5, march1972(2, 11, 30)), "c:/data/a/x.txt", "x.txt", true, true},
	} {
		for _, order := range orders1972 {
			files := []FileEntry{c.other, c.a0, c.a}
			m := caseVersion1982("v", "", `C:\Data`, "uploads/v/chunk", files[order[0]], files[order[1]], files[order[2]])
			t.Run(fmt.Sprintf("%s, %s %s", c.name, c.other.Path, orderName1972(order)), func(t *testing.T) {
				notes, err := NewSelectiveExtractor(m, nil, 0).SetFlatten(c.flatten).SetKeepCopies([]string{c.keep}).
					CheckKeepCopies(paths(m.Files))
				require.NoError(t, err, "the --keep-copy names one of x.txt's copies")
				assert.Equal(t, []string{c.a0.Path + ": left out for " + c.a.Path + ", which --keep-copy names"}, notes)

				dest, stats, err := restore1972(t, m, []*Manifest{m}, keepCopies1972(c.keep),
					func(se *SelectiveExtractor) { se.SetFlatten(c.flatten) })
				if c.onePath {
					require.Error(t, err, "two files restore to one path here")
					assert.NotErrorIs(t, err, ErrKeepCopy)
					assert.NotContains(t, err.Error(), "names no copy")
					assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
					entries, rerr := os.ReadDir(dest)
					require.NoError(t, rerr)
					assert.Empty(t, entries, "a refused restore writes nothing")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, int64(2), stats.Restored, "X.txt and x.txt")
				assert.Equal(t, int64(1), stats.CopiesLeftOut)
				assert.Equal(t, int64(5), sizeOf(t, dest, c.written), "the copy --keep-copy names")
				assert.Equal(t, int64(3), sizeOf(t, dest, "X.txt"))
			})
		}
	}
}

// TestBatchRestore_ThreeSpellingsOfTheRootAreOnePlace pins #2017 review
// round 4's L2: a file under three spellings of its root, C:\Data, c:\data
// and C:\DATA, all of its bytes, is one place with three copies. A restore
// writes the copy under the root as recorded and names the other two, once
// each, and list says so of one place.
func TestBatchRestore_ThreeSpellingsOfTheRootAreOnePlace(t *testing.T) {
	a0 := entry1972(`C:\Data\x.txt`, 4, march1972(1, 10, 0))
	a1, a2 := a0, a0
	a1.Path, a2.Path = `c:\data\x.txt`, `C:\DATA\x.txt`
	m := caseVersion1982("t", "", `C:\Data`, "uploads/t/chunk", a0, a1, a2)

	got := CopiesUnderRootSpellings(m)
	require.Len(t, got, 1, "one place")
	assert.Equal(t, []string{a0.Path, a1.Path, a2.Path}, got[0].Copies)
	assert.Equal(t, a0.Path, got[0].Written, "the copy under the root as recorded")

	notes, err := NewSelectiveExtractor(m, nil, 0).CheckKeepCopies(paths(m.Files))
	require.NoError(t, err)
	assert.Len(t, notes, 2, "one note for each copy left out: %q", notes)

	dest, stats, err := restore1972(t, m, []*Manifest{m})
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(1), stats.Restored)
	assert.Equal(t, int64(2), stats.CopiesLeftOut)
	assert.Equal(t, notes, stats.Copies, "the notes CheckKeepCopies gave")
	assert.Equal(t, int64(4), sizeOf(t, dest, "x.txt"))
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}
