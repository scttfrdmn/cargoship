package manifest

import (
	"crypto/md5" //nolint:gosec // a FileEntry's ContentHash is an MD5 (#188), compared here, not trusted
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_CopiesOfOneSizeAndTimeWithTwoChecksumsAreRefused pins
// #2017 review round 2's L1: two single-part copies of one size and one
// modification time whose checksums differ, as a file edited in place
// without changing its length leaves them, aren't one file's bytes. Nor are
// two with no checksum whose content hashes differ, or two with neither at
// two offsets. The restore is refused, CheckKeepCopies says so first, and
// CopiesUnderRootSpellings says a restore refuses it.
func TestBatchRestore_CopiesOfOneSizeAndTimeWithTwoChecksumsAreRefused(t *testing.T) {
	sha := func(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
	md := func(s string) string { sum := md5.Sum([]byte(s)); return hex.EncodeToString(sum[:]) } //nolint:gosec // as above
	for _, c := range roots1972 {
		for _, k := range []struct {
			name   string
			differ func(a, b *FileEntry)
		}{
			{"two checksums", func(a, b *FileEntry) { b.Checksum = sha("tesT") }},
			{"no checksum and two content hashes", func(a, b *FileEntry) {
				a.Checksum, b.Checksum = "", ""
				a.ContentHash, b.ContentHash = md("test"), md("tesT")
			}},
			{"neither, at two offsets", func(a, b *FileEntry) {
				a.Checksum, b.Checksum = "", ""
				a.ArchiveOffset, b.ArchiveOffset = 512, 1536
			}},
		} {
			t.Run(c.name+", "+k.name, func(t *testing.T) {
				a := entry1972(c.root+c.sep+"x.txt", 4, march1972(1, 10, 0))
				b := a
				b.Path = c.other + c.sep + "x.txt"
				k.differ(&a, &b)
				m := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", a, b)
				require.Equal(t, m.Files[0].Size, m.Files[1].Size)
				require.True(t, m.Files[0].ModTime.Equal(m.Files[1].ModTime))

				dest, _, err := restore1972(t, m, []*Manifest{m})
				require.ErrorIs(t, err, ErrTwoCopies, "one size and one time don't make two copies one file")
				assert.Empty(t, dirEntries(t, dest))
				_, err = NewSelectiveExtractor(m, nil, 0).CheckKeepCopies(paths(m.Files))
				assert.ErrorIs(t, err, ErrTwoCopies)
				got := CopiesUnderRootSpellings(m)
				require.Len(t, got, 1)
				assert.Empty(t, got[0].Written, "a restore refuses it")
			})
		}
	}
}

// TestCheckKeepCopies_DecidesAsTheRestoreDoes pins that CheckKeepCopies,
// which a restore runs before it requests a Glacier retrieval and a dry run
// reports (#2017 review round 2), decides each version's copies as
// BatchRestore does: the same refusal, word for word, or the same copies
// left out, for the restores of #1972's tests.
func TestCheckKeepCopies_DecidesAsTheRestoreDoes(t *testing.T) {
	type restoreCase struct {
		name  string
		m     *Manifest
		chain []*Manifest
		with  []func(*SelectiveExtractor)
	}
	var cases []restoreCase
	for _, c := range roots1972 {
		a0, a, y := c.root+c.sep+"x.txt", c.other+c.sep+"x.txt", c.root+c.sep+"y.txt"
		c1 := copies1972(c.root, c.other, c.sep, false)
		same := copies1972(c.root, c.other, c.sep, true)
		u5 := caseVersion1982("u5", "c1", c.other, "uploads/u5/chunk", entry1972(c.other+c.sep+"z.txt", 3, march1972(3, 9, 0)))
		merged := MergeChain([]*Manifest{u5, c1})
		unstored := *c1
		unstored.Files = slices.Clone(c1.Files)
		unstored.Files[0].S3Key = ""
		older := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", entry1972(a, 5, march1972(2, 11, 30)))
		u3 := caseVersion1982("u3", "c1", c.root, "uploads/u3/chunk", entry1972(a0, 3, march1972(4, 8, 0)))
		newer, old := u3.Files[0], older.Files[0]
		old.chainDepth = 1
		across := *u3
		across.Chunks = append(slices.Clone(u3.Chunks), older.Chunks...)
		across.Files = []FileEntry{old, newer}
		cases = append(cases,
			restoreCase{c.name + ": two copies", c1, []*Manifest{c1}, nil},
			restoreCase{c.name + ": --keep-copy of one", c1, []*Manifest{c1}, []func(*SelectiveExtractor){keepCopies1972(a)}},
			restoreCase{c.name + ": --keep-copy in slash form", c1, []*Manifest{c1}, []func(*SelectiveExtractor){keepCopies1972(slashed(true, a0))}},
			restoreCase{c.name + ": --keep-copy of no copy", c1, []*Manifest{c1}, []func(*SelectiveExtractor){keepCopies1972(y)}},
			restoreCase{c.name + ": --keep-copy of both", c1, []*Manifest{c1}, []func(*SelectiveExtractor){keepCopies1972(a, a0)}},
			restoreCase{c.name + ": one file's bytes", same, []*Manifest{same}, nil},
			restoreCase{c.name + ": one file's bytes, --keep-copy", same, []*Manifest{same}, []func(*SelectiveExtractor){keepCopies1972(a)}},
			restoreCase{c.name + ": a merged chain", merged, []*Manifest{u5, c1}, nil},
			restoreCase{c.name + ": a merged chain, --keep-copy", merged, []*Manifest{u5, c1}, []func(*SelectiveExtractor){keepCopies1972(a)}},
			restoreCase{c.name + ": an unstored copy", &unstored, []*Manifest{c1}, nil},
			restoreCase{c.name + ": a newer version's copy", &across, []*Manifest{u3, older}, nil},
			restoreCase{c.name + ": a newer version's copy, --keep-copy of the older", &across, []*Manifest{u3, older},
				[]func(*SelectiveExtractor){keepCopies1972(a)}},
			restoreCase{c.name + ": --flatten", c1, []*Manifest{c1},
				[]func(*SelectiveExtractor){keepCopies1972(a), func(se *SelectiveExtractor) { se.SetFlatten(true) }}},
		)
		// Two files, not copies, at one path under --flatten: the restore
		// refuses them as a collision, which CheckKeepCopies doesn't look
		// for, and a --keep-copy of one names no copy.
		v := caseVersion1982("v", "", c.root, "uploads/v/chunk",
			entry1972(c.root+c.sep+"a"+c.sep+"x.txt", 4, march1972(1, 10, 0)), entry1972(c.other+c.sep+"b"+c.sep+"x.txt", 5, march1972(2, 11, 30)))
		flatten := func(se *SelectiveExtractor) { se.SetFlatten(true) }
		cases = append(cases,
			restoreCase{c.name + ": two files under --flatten", v, []*Manifest{v}, []func(*SelectiveExtractor){flatten}},
			restoreCase{c.name + ": two files under --flatten, --keep-copy", v, []*Manifest{v},
				[]func(*SelectiveExtractor){flatten, keepCopies1972(v.Files[0].Path)}},
		)
		// #2017 review round 3: another file, X.txt, recorded before or after
		// x.txt's copies, which a destination that ignores case makes one path.
		for _, otherFirst := range []bool{true, false} {
			x := entry1972(c.root+c.sep+"X.txt", 3, march1972(3, 9, 0))
			files := append([]FileEntry{x}, c1.Files[:2]...)
			if !otherFirst {
				files = append(slices.Clone(c1.Files[:2]), x)
			}
			beside := caseVersion1982("b", "", c.root, "uploads/b/chunk", files...)
			name := fmt.Sprintf("%s: X.txt beside the copies, first %v", c.name, otherFirst)
			cases = append(cases,
				restoreCase{name, beside, []*Manifest{beside}, nil},
				restoreCase{name + ", --keep-copy", beside, []*Manifest{beside}, []func(*SelectiveExtractor){keepCopies1972(slashed(true, a))}},
			)
		}
	}
	for _, rc := range cases {
		t.Run(rc.name, func(t *testing.T) {
			_, stats, restoreErr := restore1972(t, rc.m, rc.chain, rc.with...)
			se := NewSelectiveExtractor(rc.m, nil, 0)
			for _, f := range rc.with {
				f(se)
			}
			notes, err := se.CheckKeepCopies(paths(rc.m.Files))
			switch {
			case errors.Is(restoreErr, ErrTwoCopies) || errors.Is(restoreErr, ErrKeepCopy):
				require.Error(t, err, "the restore refused: %v", restoreErr)
				assert.True(t, strings.HasPrefix(restoreErr.Error(), err.Error()), "the same refusal:\n%v\n%v", restoreErr, err)
				for _, sentinel := range []error{ErrTwoCopies, ErrKeepCopy} {
					assert.Equal(t, errors.Is(restoreErr, sentinel), errors.Is(err, sentinel), "%v", sentinel)
				}
			case restoreErr != nil:
				require.ErrorContains(t, restoreErr, "output path collision", "the restore refused two files at one path")
				assert.NoError(t, err, "which CheckKeepCopies doesn't look for")
			default:
				require.NoError(t, err)
				assert.Equal(t, stats.Copies, nonEmpty(notes), "the copies the restore left out")
			}
		})
	}

	t.Run("a split file's copies", func(t *testing.T) {
		dest := t.TempDir()
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		part := func(p string, i int, sum string) FileEntry {
			return FileEntry{Path: p, Size: 8, PartIndex: i, TotalParts: 2, Length: 4, Checksum: sum, S3Key: "uploads/c1/chunk"}
		}
		a0, a := `C:\Data\big.bin`, `c:\data\big.bin`
		for _, other := range [][]FileEntry{{part(a, 0, "s0"), part(a, 1, "s1")}, {part(a, 0, "s0"), part(a, 1, "sX")}} {
			m := &Manifest{SourcePath: `C:\Data`, Files: append([]FileEntry{part(a0, 0, "s0"), part(a0, 1, "s1")}, other...)}
			var entries []*FileEntry
			for i := range m.Files {
				entries = append(entries, &m.Files[i])
			}
			se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
			_, copies, restoreErr := se.checkOutputCollisions(root, dest, entries)
			notes, err := se.CheckKeepCopies(paths(m.Files))
			if restoreErr != nil {
				assert.Equal(t, restoreErr.Error(), err.Error())
				continue
			}
			require.NoError(t, err)
			require.Len(t, copies, 1)
			assert.Equal(t, []string{copies[0].note}, notes, "one note for the copy, not one for each of its parts")
		}
	})

	t.Run("a target that doesn't resolve", func(t *testing.T) {
		c := roots1972[2]
		c1 := copies1972(c.root, c.other, c.sep, false)
		notes, err := NewSelectiveExtractor(c1, nil, 0).CheckKeepCopies([]string{c.root + c.sep + "y.txt", "nope.txt"})
		require.NoError(t, err, "fails on its own, as the restore's does")
		assert.Empty(t, notes)
		_, err = NewSelectiveExtractor(c1, nil, 0).SetKeepCopies([]string{c.root + c.sep + "x.txt"}).
			CheckKeepCopies([]string{c.root + c.sep + "x.txt"})
		assert.ErrorIs(t, err, ErrKeepCopy, "one copy of the file is in the restore, so no copy of one at its place")
	})
}

// nonEmpty is s, or nil when it is empty, as RestoreStats.Copies is.
func nonEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// TestCopiesUnderRootSpellings pins what list and verify are told of each
// file a version records under two spellings of its root (#2017 review
// round 2): where a restore writes it, its copies, the copy a restore
// writes or none when it refuses, and a note naming each copy that says so.
func TestCopiesUnderRootSpellings(t *testing.T) {
	for _, c := range roots1972 {
		t.Run(c.name, func(t *testing.T) {
			a0, a := c.root+c.sep+"x.txt", c.other+c.sep+"x.txt"
			desc := "x.txt: " + strconv.Quote(a0) + " (4 bytes, modified 2026-03-01T10:00:00Z) or " + strconv.Quote(a)

			got := CopiesUnderRootSpellings(copies1972(c.root, c.other, c.sep, false))
			require.Len(t, got, 1)
			assert.Equal(t, "x.txt", got[0].Path)
			assert.Equal(t, []string{a0, a}, got[0].Copies)
			assert.Empty(t, got[0].Written)
			assert.Equal(t, desc+" (5 bytes, modified 2026-03-02T11:30:00Z), not recorded as the same bytes: a restore refuses "+
				"it until --keep-copy names one, such as --keep-copy "+slashed(true, a0)+" (in slash form, which every shell passes as it is)",
				got[0].Note())

			got = CopiesUnderRootSpellings(copies1972(c.root, c.other, c.sep, true))
			require.Len(t, got, 1)
			assert.Equal(t, a0, got[0].Written, "the copy under the root as recorded")
			assert.Equal(t, desc+" (4 bytes, modified 2026-03-01T10:00:00Z), the same bytes, so a restore writes "+strconv.Quote(a0),
				got[0].Note())

			unstored := copies1972(c.root, c.other, c.sep, false)
			unstored.Files[1].S3Key = ""
			got = CopiesUnderRootSpellings(unstored)
			require.Len(t, got, 1)
			assert.Equal(t, a0, got[0].Written)
			assert.Contains(t, got[0].Note(), ": a restore writes "+strconv.Quote(a0)+", the only copy stored")

			older := caseVersion1982("c1", "", c.root, "uploads/c1/chunk", entry1972(a, 5, march1972(2, 11, 30)))
			u3 := caseVersion1982("u3", "c1", c.root, "uploads/u3/chunk", entry1972(a0, 3, march1972(4, 8, 0)))
			newer, old := u3.Files[0], older.Files[0]
			old.chainDepth = 1
			across := *u3
			across.Files = []FileEntry{old, newer}
			got = CopiesUnderRootSpellings(&across)
			require.Len(t, got, 1)
			assert.Equal(t, a0, got[0].Written)
			assert.Contains(t, got[0].Note(), ": a restore writes "+strconv.Quote(a0)+", a newer version's copy")

			sub := caseVersion1982("s", "", c.root, "uploads/s/chunk", entry1972(c.root+c.sep+"D"+c.sep+"X.txt", 4, march1972(1, 10, 0)),
				entry1972(c.other+c.sep+"D"+c.sep+"X.txt", 5, march1972(2, 11, 30)))
			got = CopiesUnderRootSpellings(sub)
			require.Len(t, got, 1)
			assert.Equal(t, "D/X.txt", got[0].Path, "in slash form, in the case recorded")
			assert.True(t, strings.HasPrefix(got[0].Note(), "D/X.txt: "), got[0].Note())

			assert.Nil(t, CopiesUnderRootSpellings(caseVersion1982("n", "", c.root, "uploads/n/chunk",
				entry1972(c.root+c.sep+"x.txt", 4, march1972(1, 10, 0)), entry1972(c.root+c.sep+"X.txt", 4, march1972(1, 10, 0)))),
				"two files, which differ in case, aren't copies")
		})
	}
}

// TestKeepCopyExample pins the --keep-copy a refusal and list's note offer:
// a copy's recorded path in slash form, which every shell passes as it is,
// double-quoted when it holds a character a shell splits, globs or runs on.
// #2017 review round 3: round 2 quoted with strconv.Quote, whose double
// quotes sh reads a $ or a ` within, as in $RECYCLE.BIN. A path holding a
// character some shell reads even within double quotes is offered with a
// word to quote it for the shell.
func TestKeepCopyExample(t *testing.T) {
	const asIs = " (in slash form, which every shell passes as it is)"
	quoteIt := func(read string) string {
		return " (in slash form; quote it for your shell, since shells read its " + read + " differently)"
	}
	for p, want := range map[string]string{
		`C:\Data\x.txt`:                 "C:/Data/x.txt" + asIs,
		`\\SRV\share\d\x.txt`:           "//SRV/share/d/x.txt" + asIs,
		"c:/data/x-1_2.tar.gz":          "c:/data/x-1_2.tar.gz" + asIs,
		`C:\Data\café.txt`:              "C:/Data/café.txt" + asIs,
		`C:\Data\a+b=c@d.txt`:           "C:/Data/a+b=c@d.txt" + asIs,
		`C:\My Data\x.txt`:              `"C:/My Data/x.txt"` + asIs,
		`C:\Data\it's.txt`:              `"C:/Data/it's.txt"` + asIs,
		`C:\Data\x(1).txt`:              `"C:/Data/x(1).txt"` + asIs,
		"//srv/share/x&y.txt":           `"//srv/share/x&y.txt"` + asIs,
		`C:\Data\semi;colon.txt`:        `"C:/Data/semi;colon.txt"` + asIs,
		`C:\Data\Smith, J.txt`:          `"C:/Data/Smith, J.txt"` + asIs,
		`C:\Data\a,b.txt`:               `"C:/Data/a,b.txt"` + asIs,
		`C:\Data\~x^y#[1]{2}.txt`:       `"C:/Data/~x^y#[1]{2}.txt"` + asIs,
		`C:\$RECYCLE.BIN\x.txt`:         "C:/$RECYCLE.BIN/x.txt" + quoteIt("$"),
		"C:\\Data\\a`b.txt":             "C:/Data/a`b.txt" + quoteIt("`"),
		`C:\Data\wow!.txt`:              "C:/Data/wow!.txt" + quoteIt("!"),
		`C:\Data\100%.txt`:              "C:/Data/100%.txt" + quoteIt("%"),
		`C:\$Data\$x!y%z!.txt`:          "C:/$Data/$x!y%z!.txt" + quoteIt("$, ! and %"),
		`C:\$Data\it's $x and !y.txt`:   "C:/$Data/it's $x and !y.txt" + quoteIt("$ and !"),
		"/srv/data/a\"b.txt":            "/srv/data/a\"b.txt" + quoteIt(`"`),
		`C:\Data\one word, $two!.txt`:   "C:/Data/one word, $two!.txt" + quoteIt("$ and !"),
		`C:\Data\no-special-chars.json`: "C:/Data/no-special-chars.json" + asIs,
		// #2017 review round 4: PowerShell takes curly quotes for quotes.
		"C:\\Data\\it\u2018s.txt":     "C:/Data/it\u2018s.txt" + quoteIt("\u2018"),
		"C:\\Data\\it\u2019s.txt":     "C:/Data/it\u2019s.txt" + quoteIt("\u2019"),
		"C:\\Data\\\u201cx\u201d.txt": "C:/Data/\u201cx\u201d.txt" + quoteIt("\u201c and \u201d"),
		"C:\\Data\\\u201ex.txt":       "C:/Data/\u201ex.txt" + quoteIt("\u201e"),
	} {
		assert.Equal(t, "such as --keep-copy "+want, keepCopyExample(p), p)
	}
}
