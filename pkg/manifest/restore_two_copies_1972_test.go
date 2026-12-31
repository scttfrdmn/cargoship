package manifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roots1972 are the Windows roots of #1972, each with the other spelling of
// it and the separator its paths are recorded with.
var roots1972 = []struct{ name, root, other, sep string }{
	{"a UNC root in slash form", "//SRV/share", "//srv/share", "/"},
	{"a UNC root with `\\`", `\\SRV\share`, `\\srv\share`, `\`},
	{"a drive root with `\\`", `C:\Data`, `c:\data`, `\`},
	{"a drive root in slash form", "C:/Data", "c:/data", "/"},
}

// content1972 is the bytes the mock chunks hold for a file of size bytes
// (createMockChunks).
func content1972(size int64) []byte {
	return bytes.Repeat([]byte("test data\n"), int(size/10)+1)[:size]
}

// entry1972 is an entry of p, of size bytes, modified at mod, with the
// checksum of what the mock chunks hold for it, so a restore verifies it.
func entry1972(p string, size int64, mod time.Time) FileEntry {
	sum := sha256.Sum256(content1972(size))
	return FileEntry{Path: p, Size: size, ModTime: mod, Checksum: hex.EncodeToString(sum[:])}
}

// march1972 is a time on day of March 2026, in UTC.
func march1972(day, hour, minute int) time.Time {
	return time.Date(2026, time.March, day, hour, minute, 0, 0, time.UTC)
}

// copies1972 is the coordinator's u2/u3/u4/c1 shape of #1972, with checksums
// a restore verifies: u2, of root, stored x.txt as A0 (4 bytes); u3, of
// other, stored A (5 bytes); u4, of root, left x.txt alone; and a v0.51.1
// dataset prune compacted the chain into c1, of root, keying raw paths, so
// c1 holds A0 under root and A under other, and y.txt once. Nothing c1
// records orders the two copies. same makes A A0's bytes.
func copies1972(root, other, sep string, same bool) *Manifest {
	a0 := entry1972(root+sep+"x.txt", 4, march1972(1, 10, 0))
	a := entry1972(other+sep+"x.txt", 5, march1972(2, 11, 30))
	if same {
		a = entry1972(other+sep+"x.txt", 4, march1972(1, 10, 0))
	}
	return caseVersion1982("c1", "", root, "uploads/c1/chunk", a0, a, entry1972(root+sep+"y.txt", 2, march1972(1, 10, 0)))
}

// restore1972 restores every file m records from chain's chunks into a new
// destination, with the extractor set by each of with, and returns the
// destination, the stats and the error.
func restore1972(t *testing.T, m *Manifest, chain []*Manifest, with ...func(*SelectiveExtractor)) (string, *RestoreStats, error) {
	t.Helper()
	client := &mockS3Client{chunks: map[string][]byte{}}
	for _, v := range chain {
		if len(v.Files) > 0 {
			client.chunks[v.Chunks[0].S3Key] = buildZstdTar(t, v.Files)
		}
	}
	dest := t.TempDir()
	se := NewSelectiveExtractor(m, client, 0)
	for _, f := range with {
		f(se)
	}
	stats, err := se.BatchRestore(context.Background(), paths(m.Files), dest)
	return dest, stats, err
}

// sizeOf returns the size of the file at rel under dest, or -1 if there is
// none.
func sizeOf(t *testing.T, dest, rel string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dest, rel))
	if err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
		return -1
	}
	return fi.Size()
}

// TestBatchRestore_OneFileUnderTwoSpellingsOfTheRootIsOneFile pins #1972 for
// two copies of one file's bytes. A version that holds one file under two
// spellings of its Windows root, as a v0.51.1 dataset prune compacted a chain
// whose root changed case, couldn't be restored on any destination: both
// copies restore to x.txt, and checkOutputCollisions refused them as two
// files. When their bytes are one file's (sameBytes), the restore writes one
// copy, as MergeChain keeps one of a version deeper in a chain (#1982),
// whichever spelling c1's root has.
//
// #1993 review round 2 (M-A): `dataset prune --keep-last 1` of such a chain
// compacts it into c1 with no parent, which ResolveEffective returns as it
// is, so MergeChain's spellingsKept never sees it, and a restore of it is
// decided here alone.
func TestBatchRestore_OneFileUnderTwoSpellingsOfTheRootIsOneFile(t *testing.T) {
	for _, c := range roots1972 {
		for _, root := range []string{c.root, c.other} {
			other := c.other
			if root == c.other {
				other = c.root
			}
			t.Run(c.name+", c1 of "+root, func(t *testing.T) {
				c1 := copies1972(root, other, c.sep, true)
				eff, err := ResolveEffective(context.Background(), c1, nil)
				require.NoError(t, err)
				require.Same(t, c1, eff, "a version with no parent is its own file set")
				dest, stats, err := restore1972(t, eff, []*Manifest{c1})
				require.NoError(t, err, "one file's bytes under two spellings of the root are one file")
				assert.Zero(t, stats.Failed, "%v", stats.Errors)
				assert.Equal(t, int64(2), stats.Restored, "x.txt once, and y.txt")
				assert.Equal(t, int64(4), sizeOf(t, dest, "x.txt"))
				assert.Equal(t, int64(2), sizeOf(t, dest, "y.txt"))
				assert.ElementsMatch(t, []string{"x.txt", "y.txt"}, dirEntries(t, dest))
			})
		}
	}
}

// TestBatchRestore_TwoCopiesOfOneFileAreRefusedSoTheUserCanChoose pins #1972
// for two copies of different bytes, with the coordinator's constraint: the
// one under the root as recorded can be the older copy, A0, and nothing c1
// records orders them, so a restore of c1, or of a chain on it, still
// refuses, and writes nothing. The refusal was the one for two files
// (`… both restore to x.txt`), whose hint, "separate directories or without
// --flatten", doesn't help. It now names each copy with its size and
// modification time, and the way to choose one.
func TestBatchRestore_TwoCopiesOfOneFileAreRefusedSoTheUserCanChoose(t *testing.T) {
	for _, c := range roots1972 {
		for _, newest := range []string{"", c.root, c.other} {
			t.Run(c.name+", the newest version of "+newest, func(t *testing.T) {
				c1 := copies1972(c.root, c.other, c.sep, false)
				m, chain := c1, []*Manifest{c1}
				if newest != "" {
					u5 := caseVersion1982("u5", "c1", newest, "uploads/u5/chunk", entry1972(newest+c.sep+"z.txt", 3, march1972(3, 9, 0)))
					chain = []*Manifest{u5, c1}
					m = MergeChain(chain)
				} else {
					eff, err := ResolveEffective(context.Background(), c1, nil)
					require.NoError(t, err)
					require.Same(t, c1, eff, "M-A: a version with no parent is its own file set")
				}
				dest, _, err := restore1972(t, m, chain)
				require.Error(t, err, "neither A0 nor A is written in place of the other")
				t.Log(err)
				for _, want := range []string{
					strconv.Quote(c.root+c.sep+"x.txt") + " (4 bytes, modified 2026-03-01T10:00:00Z)",
					strconv.Quote(c.other+c.sep+"x.txt") + " (5 bytes, modified 2026-03-02T11:30:00Z)",
					"not recorded as the same bytes",
					"--keep-copy PATH",
					" (in slash form, which every shell passes as it is)",
					"--file",
				} {
					assert.ErrorContains(t, err, want)
				}
				if newest == "" {
					assert.ErrorContains(t, err, "such as --keep-copy "+slashed(true, c.root+c.sep+"x.txt")+" (in slash form",
						"an example of the flag, for the first copy the refusal names")
				}
				assert.NotContains(t, err.Error(), "without --flatten", "a hint that doesn't help")
				assert.Empty(t, dirEntries(t, dest), "a refused restore writes nothing")
			})
		}
	}
}

// TestBatchRestore_ACompactionUnderTheIssuesChain pins the test #1972 asks
// for: u3, of the root, stores x.txt as B (3 bytes) over c1, which holds A'
// under the root and A under its other spelling. A restore of the chain
// writes B, the newest (MergeChain decides it, #1982), and a restore of c1
// alone, whose two copies nothing orders, refuses rather than write A'.
func TestBatchRestore_ACompactionUnderTheIssuesChain(t *testing.T) {
	for _, c := range roots1972 {
		for _, newest := range []string{c.root, c.other} {
			t.Run(c.name+", u3 of "+newest, func(t *testing.T) {
				c1 := copies1972(c.root, c.other, c.sep, false)
				u3 := caseVersion1982("u3", "c1", newest, "uploads/u3/chunk", entry1972(newest+c.sep+"x.txt", 3, march1972(4, 8, 0)))
				chain := []*Manifest{u3, c1}
				dest, stats, err := restore1972(t, MergeChain(chain), chain)
				require.NoError(t, err)
				assert.Zero(t, stats.Failed, "%v", stats.Errors)
				assert.Equal(t, int64(3), sizeOf(t, dest, "x.txt"), "B, the newest x.txt")
				assert.Equal(t, int64(2), sizeOf(t, dest, "y.txt"))

				dest, _, err = restore1972(t, c1, []*Manifest{c1})
				assert.ErrorContains(t, err, "--keep-copy", "c1 alone: its two copies of x.txt are offered, not guessed")
				assert.Empty(t, dirEntries(t, dest))
			})
		}
	}
}

// TestBatchRestore_ANewerVersionsCopyOfOnePlaceWins pins #1972's rule across
// versions: of two entries at one place under two spellings of the root, from
// two versions of a merged view, the newer version's is the file, as
// placedFirst ranks them for the sync delta. v0.51.1's MergeChain gave such a
// view of a chain on a compaction (#1982), and the restore refused it as two
// files. It writes the newer copy, B, and leaves the older, A, out.
func TestBatchRestore_ANewerVersionsCopyOfOnePlaceWins(t *testing.T) {
	for _, c := range roots1972 {
		t.Run(c.name, func(t *testing.T) {
			c1 := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", entry1972(c.other+c.sep+"x.txt", 5, march1972(2, 11, 30)))
			u3 := caseVersion1982("u3", "c1", c.root, "uploads/u3/chunk", entry1972(c.root+c.sep+"x.txt", 3, march1972(4, 8, 0)))
			b, a := u3.Files[0], c1.Files[0]
			a.chainDepth = 1
			for _, files := range [][]FileEntry{{b, a}, {a, b}} {
				merged := *u3
				merged.Chunks = append(slices.Clone(u3.Chunks), c1.Chunks...)
				merged.Files = files
				dest, stats, err := restore1972(t, &merged, []*Manifest{u3, c1})
				require.NoError(t, err, "the newer version's copy is the file")
				assert.Zero(t, stats.Failed, "%v", stats.Errors)
				assert.Equal(t, int64(1), stats.Restored)
				assert.Equal(t, int64(3), sizeOf(t, dest, "x.txt"), "B, u3's")
			}
		})
	}
}

// TestBatchRestore_TwoFilesUnderAWindowsRootStillCollide keeps #908's and
// #912's refusals under a Windows root, where #1972's copies are found: two
// names under the root are two files, even when they differ only in case or
// the root's spelling differs too, and two places of one basename collide
// under --flatten.
func TestBatchRestore_TwoFilesUnderAWindowsRootStillCollide(t *testing.T) {
	for _, c := range roots1972 {
		t.Run(c.name, func(t *testing.T) {
			for _, pair := range [][2]string{
				{c.root + c.sep + "README", c.root + c.sep + "readme"},
				{c.root + c.sep + "README", c.other + c.sep + "readme"},
			} {
				v := caseVersion1982("v", "", c.root, "uploads/v/chunk",
					entry1972(pair[0], 4, march1972(1, 10, 0)), entry1972(pair[1], 5, march1972(2, 11, 30)))
				dest, _, err := restore1972(t, v, []*Manifest{v})
				if destIgnoresCase(t, t.TempDir()) {
					require.Error(t, err, "%v: two files, and one place for them here", pair)
					assert.ErrorContains(t, err, "both restore to")
					assert.Empty(t, dirEntries(t, dest))
				} else {
					require.NoError(t, err, "%v: two files, and two places for them here", pair)
					assert.Len(t, dirEntries(t, dest), 2)
				}
			}

			v := caseVersion1982("v", "", c.root, "uploads/v/chunk",
				entry1972(c.root+c.sep+"a"+c.sep+"x.txt", 4, march1972(1, 10, 0)),
				entry1972(c.other+c.sep+"b"+c.sep+"x.txt", 5, march1972(2, 11, 30)))
			dest, _, err := restore1972(t, v, []*Manifest{v}, func(se *SelectiveExtractor) { se.SetFlatten(true) })
			require.Error(t, err, "--flatten: a/x.txt and b/x.txt are two files")
			assert.ErrorContains(t, err, "both restore to x.txt")
			assert.Empty(t, dirEntries(t, dest))
		})
	}
}

// keepCopies1972 sets an extractor's --keep-copy paths.
func keepCopies1972(paths ...string) func(*SelectiveExtractor) {
	return func(se *SelectiveExtractor) { se.SetKeepCopies(paths) }
}

// TestBatchRestore_KeepCopyChoosesACopy pins #1972's way to choose: of two
// copies of different bytes, --keep-copy (SetKeepCopies) names one by its
// recorded path, in either separator, and the restore writes that copy
// alone at its place, with the version's other files, and names the copy it
// left out.
func TestBatchRestore_KeepCopyChoosesACopy(t *testing.T) {
	for _, c := range roots1972 {
		for _, newest := range []string{"", c.root, c.other} {
			t.Run(c.name+", the newest version of "+newest, func(t *testing.T) {
				c1 := copies1972(c.root, c.other, c.sep, false)
				m, chain, files := c1, []*Manifest{c1}, []string{"x.txt", "y.txt"}
				if newest != "" {
					u5 := caseVersion1982("u5", "c1", newest, "uploads/u5/chunk", entry1972(newest+c.sep+"z.txt", 3, march1972(3, 9, 0)))
					chain = []*Manifest{u5, c1}
					m, files = MergeChain(chain), append(files, "z.txt")
				}
				a0, a := c.root+c.sep+"x.txt", c.other+c.sep+"x.txt"
				for _, k := range []struct {
					keep       string
					size       int64
					kept, left string
				}{
					{a, 5, a, a0},
					{a0, 4, a0, a},
					{slashed(true, a), 5, a, a0},
				} {
					dest, stats, err := restore1972(t, m, chain, keepCopies1972(k.keep))
					require.NoError(t, err, "--keep-copy %s", k.keep)
					assert.Zero(t, stats.Failed, "%v", stats.Errors)
					assert.Equal(t, int64(len(files)), stats.Restored)
					assert.ElementsMatch(t, files, dirEntries(t, dest))
					assert.Equal(t, k.size, sizeOf(t, dest, "x.txt"), "--keep-copy %s: that copy", k.keep)
					assert.Equal(t, int64(1), stats.CopiesLeftOut)
					assert.Equal(t, []string{k.left + ": left out for " + k.kept + ", which --keep-copy names"}, stats.Copies)
				}
			})
		}
	}
}

// TestBatchRestore_ACopyLeftOutIsNamed pins what a restore says of each copy
// #1972 leaves out: of one file's bytes, the copy under the root as recorded
// is written, whichever sorts first, and of a newer version's copy and an
// older one, the newer.
func TestBatchRestore_ACopyLeftOutIsNamed(t *testing.T) {
	for _, c := range roots1972 {
		t.Run(c.name, func(t *testing.T) {
			for _, root := range []string{c.root, c.other} {
				other := c.other
				if root == c.other {
					other = c.root
				}
				_, stats, err := restore1972(t, copies1972(root, other, c.sep, true), nil)
				require.NoError(t, err)
				assert.Equal(t, int64(1), stats.CopiesLeftOut)
				assert.Equal(t, []string{other + c.sep + "x.txt: left out for " + root + c.sep + "x.txt, which holds the same bytes"},
					stats.Copies, "c1 of %s", root)
			}

			c1 := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", entry1972(c.other+c.sep+"x.txt", 5, march1972(2, 11, 30)))
			u3 := caseVersion1982("u3", "c1", c.root, "uploads/u3/chunk", entry1972(c.root+c.sep+"x.txt", 3, march1972(4, 8, 0)))
			b, a := u3.Files[0], c1.Files[0]
			a.chainDepth = 1
			merged := *u3
			merged.Chunks = append(slices.Clone(u3.Chunks), c1.Chunks...)
			merged.Files = []FileEntry{a, b}
			_, stats, err := restore1972(t, &merged, []*Manifest{u3, c1})
			require.NoError(t, err)
			assert.Equal(t, []string{a.Path + ": left out for " + b.Path + ", a newer version's copy"}, stats.Copies)
		})
	}
}

// TestBatchRestore_AKeepCopyThatChoosesNothingIsRefused pins that a
// --keep-copy is never ignored without a word: one that names no copy of a
// file one version records under two spellings of its root, among the files
// of the restore, refuses it, as does one of two that name copies of one
// file, and nothing is written. An older version's copy isn't one to choose:
// the newer version's is the file. Nor is one of two files at one path.
func TestBatchRestore_AKeepCopyThatChoosesNothingIsRefused(t *testing.T) {
	c := roots1972[2] // C:\Data
	a0, a, y := c.root+c.sep+"x.txt", c.other+c.sep+"x.txt", c.root+c.sep+"y.txt"
	c1 := copies1972(c.root, c.other, c.sep, false)

	dest, _, err := restore1972(t, c1, []*Manifest{c1})
	require.ErrorIs(t, err, ErrTwoCopies, "no --keep-copy")
	assert.NotErrorIs(t, err, ErrKeepCopy)
	assert.Empty(t, dirEntries(t, dest))

	for _, keep := range [][]string{{y}, {c.root + c.sep + "nope.txt"}, {"x.txt"}, {a, a0}, {a, y}} {
		dest, _, err := restore1972(t, c1, []*Manifest{c1}, keepCopies1972(keep...))
		require.ErrorIs(t, err, ErrKeepCopy, "--keep-copy %q", keep)
		t.Log(err)
		assert.Empty(t, dirEntries(t, dest), "--keep-copy %q: nothing is written", keep)
	}
	_, _, err = restore1972(t, c1, []*Manifest{c1}, keepCopies1972(a, a0))
	assert.ErrorContains(t, err, "names two copies of one file")
	_, _, err = restore1972(t, c1, []*Manifest{c1}, keepCopies1972(y))
	assert.ErrorContains(t, err, "--keep-copy "+strconv.Quote(y)+" names no copy")

	same := copies1972(c.root, c.other, c.sep, true)
	dest, stats, err := restore1972(t, same, []*Manifest{same}, keepCopies1972(a))
	require.NoError(t, err, "of one file's bytes, --keep-copy names the copy read")
	assert.Equal(t, []string{a0 + ": left out for " + a + ", which --keep-copy names"}, stats.Copies)
	assert.Equal(t, int64(4), sizeOf(t, dest, "x.txt"))

	older := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", entry1972(a, 5, march1972(2, 11, 30)))
	u3 := caseVersion1982("u3", "c1", c.root, "uploads/u3/chunk", entry1972(a0, 3, march1972(4, 8, 0)))
	b, o := u3.Files[0], older.Files[0]
	o.chainDepth = 1
	merged := *u3
	merged.Chunks = append(slices.Clone(u3.Chunks), older.Chunks...)
	merged.Files = []FileEntry{b, o}
	_, _, err = restore1972(t, &merged, []*Manifest{u3, older}, keepCopies1972(a))
	assert.ErrorIs(t, err, ErrKeepCopy, "an older version's copy")

	v := caseVersion1982("v", "", c.root, "uploads/v/chunk",
		entry1972(c.root+c.sep+"a"+c.sep+"x.txt", 4, march1972(1, 10, 0)), entry1972(c.other+c.sep+"b"+c.sep+"x.txt", 5, march1972(2, 11, 30)))
	_, _, err = restore1972(t, v, []*Manifest{v}, keepCopies1972(v.Files[0].Path), func(se *SelectiveExtractor) { se.SetFlatten(true) })
	assert.ErrorIs(t, err, ErrKeepCopy, "--flatten: two files at one path, not two copies")

	posix := caseVersion1982("p", "", "/src", "uploads/p/chunk", entry1972("/src/x.txt", 4, march1972(1, 10, 0)))
	_, _, err = restore1972(t, posix, []*Manifest{posix}, keepCopies1972("/src/x.txt"))
	assert.ErrorIs(t, err, ErrKeepCopy, "a version with no copies")
}

// TestCheckOutputCollisions_ASplitFilesCopiesAreComparedWhole pins that #1972
// compares a split file's copies part by part (samePartsBytes), as MergeChain
// does: the parts of one file's bytes under two spellings of the root are one
// file, and a part that differs, or one missing, makes two.
func TestCheckOutputCollisions_ASplitFilesCopiesAreComparedWhole(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	part := func(p string, i int, sum string) FileEntry {
		return FileEntry{Path: p, Size: 8, PartIndex: i, TotalParts: 2, Length: 4, Checksum: sum, S3Key: "uploads/c1/chunk"}
	}
	a0, a := `C:\Data\big.bin`, `c:\data\big.bin`
	for _, c := range []struct {
		name  string
		other []FileEntry
		same  bool
	}{
		{"the same parts", []FileEntry{part(a, 0, "s0"), part(a, 1, "s1")}, true},
		{"a part that differs", []FileEntry{part(a, 0, "s0"), part(a, 1, "sX")}, false},
		{"a part missing", []FileEntry{part(a, 0, "s0")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Manifest{SourcePath: `C:\Data`, Files: append([]FileEntry{part(a0, 0, "s0"), part(a0, 1, "s1")}, c.other...)}
			var entries []*FileEntry
			for i := range m.Files {
				entries = append(entries, &m.Files[i])
			}
			_, copies, err := NewSelectiveExtractor(m, &mockS3Client{}, 0).checkOutputCollisions(root, dest, entries)
			if c.same {
				require.NoError(t, err)
				assert.Equal(t, []leftOutCopy{{a, a + `: left out for ` + a0 + `, which holds the same bytes`, whySame}}, copies)
			} else {
				assert.ErrorIs(t, err, ErrTwoCopies)
			}
		})
	}
}

// TestBatchRestore_AnUnstoredCopyDecidesNothing pins #902's rule for #1972's
// copies, as MergeChain keeps it: of one version's two copies, one never
// stored (a failed run recorded it), the stored one is the file.
func TestBatchRestore_AnUnstoredCopyDecidesNothing(t *testing.T) {
	for _, c := range roots1972 {
		t.Run(c.name, func(t *testing.T) {
			c1 := copies1972(c.root, c.other, c.sep, false)
			for _, unstored := range []int{0, 1} {
				m := *c1
				m.Files = slices.Clone(c1.Files)
				m.Files[unstored].S3Key = ""
				stored := m.Files[1-unstored]
				// The #3175 review: the pre-flight leaves it out too, and
				// doesn't say it fails as not stored (#3163).
				var refused []RefusedTarget
				dest, stats, err := restore1972(t, &m, []*Manifest{c1}, func(se *SelectiveExtractor) {
					refused = se.UnwritableTargets(paths(m.Files), t.TempDir())
				})
				require.NoError(t, err)
				assert.Empty(t, refused, "the pre-flight refuses no copy")
				assert.Zero(t, stats.Failed, "%v", stats.Errors)
				assert.Equal(t, stored.Size, sizeOf(t, dest, "x.txt"), "the stored copy")
				assert.Equal(t, []string{m.Files[unstored].Path + ": left out for " + stored.Path + ", which is stored, as this copy never was"},
					stats.Copies)
			}

			// Of two copies neither of which was stored, neither is
			// preferred: they are decided as two stored ones are.
			m := *c1
			m.Files = slices.Clone(c1.Files)
			m.Files[0].S3Key, m.Files[1].S3Key = "", ""
			_, _, err := restore1972(t, &m, []*Manifest{c1})
			assert.ErrorIs(t, err, ErrTwoCopies)
			assert.ErrorContains(t, err, strconv.Quote(m.Files[0].Path)+" (4 bytes")
			assert.ErrorContains(t, err, strconv.Quote(m.Files[1].Path)+" (5 bytes")
		})
	}
}

// TestCheckOutputCollisions_WhatIsntACopy pins the paths #1972 doesn't take
// for copies of one file, which keep their refusal: a separator variant of
// one path (#1004), which is one spelling, and a path that isn't under the
// root, beside one under it at its place.
func TestCheckOutputCollisions_WhatIsntACopy(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	for _, pair := range [][2]string{{`C:\Data\x.txt`, "C:/Data/x.txt"}, {`C:\Data\x.txt`, "x.txt"}} {
		m := caseVersion1982("v", "", `C:\Data`, "uploads/v/chunk",
			entry1972(pair[0], 4, march1972(1, 10, 0)), entry1972(pair[1], 5, march1972(2, 11, 30)))
		_, copies, err := NewSelectiveExtractor(m, &mockS3Client{}, 0).checkOutputCollisions(root, dest, []*FileEntry{&m.Files[0], &m.Files[1]})
		assert.ErrorContains(t, err, "both restore to x.txt", "%v", pair)
		assert.NotErrorIs(t, err, ErrTwoCopies, "%v", pair)
		assert.Empty(t, copies)
	}
}

// TestCheckOutputCollisions_TheHintNamesWhatMadeThePairOnePath pins the #1993
// review round 2 nit: the refusal of two files at one path named the
// destination's folding of case and normalization whenever it folds, and
// --flatten whether it was given or not, as when a root's case, which the
// destination doesn't decide, made the pair one path. It names each only
// for a pair it made one.
func TestCheckOutputCollisions_TheHintNamesWhatMadeThePairOnePath(t *testing.T) {
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	fold, _ := caseInsensitive(root, io.Discard)
	foldNorm, _ := normalizationInsensitive(root, io.Discard)
	const flat, sameCase, sameNorm = "or without --flatten", "ignores case", "ignores Unicode normalization"
	for _, c := range []struct {
		name, root, a, b string
		flatten, collide bool
		want             []string
	}{
		{"--flatten", "/src", "/src/a/c.txt", "/src/b/c.txt", true, true, []string{flat}},
		{"case", "/src", "/src/README", "/src/readme", false, fold, []string{sameCase}},
		{"normalization", "/src", "/src/caf\u00e9", "/src/cafe\u0301", false, foldNorm, []string{sameNorm}},
		{"a separator variant", `C:\Data`, `C:\Data\x.txt`, "C:/Data/x.txt", false, true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := caseVersion1982("v", "", c.root, "uploads/v/chunk", entry1972(c.a, 4, march1972(1, 10, 0)), entry1972(c.b, 5, march1972(2, 11, 30)))
			se := NewSelectiveExtractor(m, &mockS3Client{}, 0).SetFlatten(c.flatten)
			_, _, err := se.checkOutputCollisions(root, dest, []*FileEntry{&m.Files[0], &m.Files[1]})
			if !c.collide {
				assert.NoError(t, err, "two paths here")
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, "restore them to separate directories")
			for _, s := range []string{flat, sameCase, sameNorm} {
				if slices.Contains(c.want, s) {
					assert.ErrorContains(t, err, s)
				} else {
					assert.NotContains(t, err.Error(), s)
				}
			}
		})
	}
}

// TestBatchRestore_ManyCopiesAreCounted pins that the copies a restore
// leaves out are all counted, with a capped number named, and that its
// refusal counts every file it can't choose a copy of, naming a capped number.
func TestBatchRestore_ManyCopiesAreCounted(t *testing.T) {
	var same, differ []FileEntry
	for i := range 25 {
		name := fmt.Sprintf(`\f%02d.txt`, i)
		same = append(same, entry1972(`C:\Data`+name, 4, march1972(1, 10, 0)), entry1972(`c:\data`+name, 4, march1972(1, 10, 0)))
		if i < 12 {
			differ = append(differ, entry1972(`C:\Data`+name, 4, march1972(1, 10, 0)), entry1972(`c:\data`+name, 5, march1972(2, 11, 30)))
		}
	}
	m := caseVersion1982("c1", "", `C:\Data`, "uploads/c1/chunk", same...)
	_, stats, err := restore1972(t, m, []*Manifest{m})
	require.NoError(t, err)
	assert.Equal(t, int64(25), stats.Restored)
	assert.Equal(t, int64(25), stats.CopiesLeftOut)
	assert.Len(t, stats.Copies, maxRecordedErrors)

	m = caseVersion1982("c1", "", `C:\Data`, "uploads/c1/chunk", differ...)
	_, _, err = restore1972(t, m, []*Manifest{m})
	require.ErrorIs(t, err, ErrTwoCopies)
	assert.ErrorContains(t, err, "12 file(s) that one version records")
	assert.Equal(t, maxListedCollisions, strings.Count(err.Error(), ".txt: "), "the list is capped")
}

// TestDescribeCopies pins how the refusal names a copy: its modification
// time in UTC, whatever zone it was recorded in, or that none was.
func TestDescribeCopies(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	got := describeCopies("x.txt", []*FileEntry{
		{Path: `C:\Data\x.txt`, Size: 4, ModTime: time.Date(2026, time.March, 1, 5, 0, 0, 0, est)},
		{Path: `c:\data\x.txt`, Size: 5},
	})
	assert.Equal(t, `x.txt: "C:\\Data\\x.txt" (4 bytes, modified 2026-03-01T10:00:00Z) or "c:\\data\\x.txt" (5 bytes, no modification time recorded)`, got)
}

// TestBatchRestore_OfCopiesNoneUnderTheRootAsSpelledTheFirstIsWritten pins
// the order #1972 keeps one of one file's bytes in when no copy is under the
// root as the manifest spells it, as spellingsKept does: the first in slash
// form, whatever order the manifest lists them in.
func TestBatchRestore_OfCopiesNoneUnderTheRootAsSpelledTheFirstIsWritten(t *testing.T) {
	a, b := entry1972(`C:\Data\x.txt`, 4, march1972(1, 10, 0)), entry1972(`c:\data\x.txt`, 4, march1972(1, 10, 0))
	for _, files := range [][]FileEntry{{a, b}, {b, a}} {
		m := caseVersion1982("c1", "", `C:\DATA`, "uploads/c1/chunk", files...)
		_, stats, err := restore1972(t, m, []*Manifest{m})
		require.NoError(t, err)
		assert.Equal(t, []string{b.Path + ": left out for " + a.Path + ", which holds the same bytes"}, stats.Copies)
	}
}
