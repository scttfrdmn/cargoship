package manifest

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// permutations1972 returns every order of n entries, as index lists.
func permutations1972(n int) [][]int {
	if n == 1 {
		return [][]int{{0}}
	}
	var out [][]int
	for _, p := range permutations1972(n - 1) {
		for i := 0; i <= len(p); i++ {
			out = append(out, slices.Insert(slices.Clone(p), i, n-1))
		}
	}
	return out
}

// inOrder1972 is files in order, as entries of a manifest whose root is
// `C:\Data`.
func inOrder1972(files []FileEntry, order []int) []*FileEntry {
	m := &Manifest{SourcePath: `C:\Data`}
	for _, i := range order {
		m.Files = append(m.Files, files[i])
	}
	entries := make([]*FileEntry, len(m.Files))
	for i := range m.Files {
		entries[i] = &m.Files[i]
	}
	return entries
}

// TestOutputCollisions_FoldsOnlyBetweenFiles pins #2017 review round 3's L-1
// on a destination that ignores case and on one that doesn't, whatever the
// host's filesystem, and in every order of the entries. Each file is found
// first, with its copies under spellings of the root, and paths are folded
// only between files:
//   - X.txt beside x.txt's two copies, with a --keep-copy of one: on a
//     destination that ignores case, one collision, between the two files,
//     and no word of the --keep-copy; on one that doesn't, no refusal and
//     one copy left out;
//   - without a --keep-copy, ErrTwoCopies, and the collision where it is
//     one;
//   - a separator variant of a copy (#1004) is a second file, one collision,
//     however the entries are ordered;
//   - a newer version's X.txt supersedes an older version's x.txt, each of
//     its copies, and copies of x.txt of which one is the newest version's
//     are the newer file;
//   - an older version's Readme.md beside a newer version's README.md and
//     readme.md, two files: one collision, whichever name is compared with
//     the older first.
func TestOutputCollisions_FoldsOnlyBetweenFiles(t *testing.T) {
	dest := t.TempDir()
	other := entry1972(`C:\Data\X.txt`, 3, march1972(3, 9, 0))
	a0, a := entry1972(`C:\Data\x.txt`, 4, march1972(1, 10, 0)), entry1972(`c:\data\x.txt`, 5, march1972(2, 11, 30))
	run := func(files []FileEntry, order []int, fold bool, keep ...string) (map[string]string, []leftOutCopy, error) {
		entries := inOrder1972(files, order)
		se := NewSelectiveExtractor(&Manifest{SourcePath: `C:\Data`, Files: derefs1972(entries)}, nil, 0).SetKeepCopies(keep)
		return se.outputCollisions(dest, entries, fold, false, nil, assumedAnswers{})
	}
	for _, order := range permutations1972(3) {
		name := fmt.Sprint(order)
		t.Run("X.txt beside x.txt's copies "+name, func(t *testing.T) {
			for _, fold := range []bool{true, false} {
				_, copies, err := run([]FileEntry{other, a0, a}, order, fold, "c:/data/x.txt")
				if !fold {
					require.NoError(t, err)
					require.Len(t, copies, 1)
					assert.Equal(t, a0.Path, copies[0].path)
					continue
				}
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrKeepCopy)
				assert.NotContains(t, err.Error(), "names no copy")
				assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
				assert.ErrorContains(t, err, "the destination filesystem ignores case")

				_, _, err = run([]FileEntry{other, a0, a}, order, fold)
				assert.ErrorIs(t, err, ErrTwoCopies, "no --keep-copy chooses")
				assert.ErrorIs(t, err, ErrOutputCollision, "#2128 review: and the collision, which no flag lifts")
				assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
			}
			_, _, err := run([]FileEntry{other, a0, a}, order, false)
			assert.ErrorIs(t, err, ErrTwoCopies)
			assert.NotContains(t, err.Error(), "collision", "X.txt and x.txt are two paths here")
		})

		t.Run("a separator variant of a copy "+name, func(t *testing.T) {
			variant := entry1972("C:/Data/x.txt", 6, march1972(4, 8, 0))
			for _, fold := range []bool{true, false} {
				_, _, err := run([]FileEntry{variant, a0, a}, order, fold, "C:/Data/x.txt")
				require.Error(t, err, "a separator variant is a second file")
				assert.NotErrorIs(t, err, ErrKeepCopy, "the --keep-copy names a copy, in slash form")
				assert.NotErrorIs(t, err, ErrTwoCopies)
				assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
				assert.ErrorContains(t, err, "both restore to x.txt")
			}
		})

		t.Run("a rename across versions "+name, func(t *testing.T) {
			newer := other // the newest version's
			o0, o := a0, a
			o0.chainDepth, o.chainDepth = 1, 1
			o.Size, o.Checksum = o0.Size, o0.Checksum // the same bytes: one file
			superseded, _, err := run([]FileEntry{newer, o0, o}, order, true)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{o0.Path: newer.Path, o.Path: newer.Path}, superseded, "each copy of the older name")

			superseded, _, err = run([]FileEntry{newer, o0, o}, order, false)
			require.NoError(t, err)
			assert.Empty(t, superseded, "two paths here")

			older := other
			older.chainDepth = 1
			n0 := a0
			n0.chainDepth = 1 // a copy of x.txt from the older version, beside the newest version's
			superseded, _, err = run([]FileEntry{older, n0, a}, order, true)
			require.NoError(t, err)
			require.Len(t, superseded, 1)
			assert.Contains(t, []string{a0.Path, a.Path}, superseded[older.Path], "x.txt is the newer file, by its newest copy")
		})

		t.Run("an older name beside two of a newer version's "+name, func(t *testing.T) {
			old := entry1972(`C:\Data\Readme.md`, 3, march1972(1, 10, 0))
			old.chainDepth = 1
			readme, lower := entry1972(`C:\Data\README.md`, 4, march1972(2, 10, 0)), entry1972(`C:\Data\readme.md`, 5, march1972(2, 10, 0))
			_, _, err := run([]FileEntry{old, readme, lower}, order, true)
			require.Error(t, err, "the newer version's two names are two files, whichever the older name is compared with first")
			assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
			assert.ErrorContains(t, err, `C:\Data\README.md`)
			assert.ErrorContains(t, err, `C:\Data\readme.md`)
		})
	}
}

// TestOutputCollisions_TwoVersionsFilesAtOneFlattenedPathCollide pins #2017
// review round 4's L1: a newer version's a\x.txt and an older version's
// b\x.txt, which it left alone, are two files that --flatten puts at one
// path. They aren't a rename across versions, whose names differ only as the
// destination folds them, so the older isn't superseded, which under
// --newest-name-wins would leave b\x.txt silently unrestored: it is one
// collision, in either order, on a destination that folds case or not.
func TestOutputCollisions_TwoVersionsFilesAtOneFlattenedPathCollide(t *testing.T) {
	dest := t.TempDir()
	newer := entry1972(`C:\Data\a\x.txt`, 4, march1972(2, 10, 0))
	older := entry1972(`C:\Data\b\x.txt`, 5, march1972(1, 10, 0))
	older.chainDepth = 1
	for _, order := range permutations1972(2) {
		for _, fold := range []bool{true, false} {
			t.Run(fmt.Sprintf("%v, fold %v", order, fold), func(t *testing.T) {
				entries := inOrder1972([]FileEntry{newer, older}, order)
				se := NewSelectiveExtractor(&Manifest{SourcePath: `C:\Data`, Files: derefs1972(entries)}, nil, 0).
					SetFlatten(true).SetNewestNameWins(true)
				superseded, _, err := se.outputCollisions(dest, entries, fold, false, nil, assumedAnswers{})
				require.Error(t, err, "b\\x.txt is another file, not an older name for a\\x.txt")
				assert.ErrorContains(t, err, "refusing to restore: 1 output path collision(s)")
				assert.ErrorContains(t, err, "or without --flatten")
				assert.Empty(t, superseded)
			})
		}
	}
}

// derefs1972 is entries' files.
func derefs1972(entries []*FileEntry) []FileEntry {
	out := make([]FileEntry, len(entries))
	for i, e := range entries {
		out[i] = *e
	}
	return out
}
