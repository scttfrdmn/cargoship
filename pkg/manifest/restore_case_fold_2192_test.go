package manifest

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foldPairs are pairs of names that one case-insensitive filesystem opens
// as one file and another may keep apart (#2192). strings.ToLower, which
// outputKey folded case with, maps neither ſ (U+017F) to s nor ς to σ.
var foldPairs = []struct{ name, a, b string }{
	{"long s", "s", "ſ"},
	{"long s, capital", "S", "ſ"},
	{"final sigma", "σ", "ς"},
	{"final sigma, capital", "Σ", "ς"},
	{"micro sign", "µ", "μ"},
	{"micro sign, capital mu", "µ", "Μ"},
	{"dotless i", "ı", "i"},
	{"dotless i, capital", "ı", "I"},
	{"capital I with dot", "İ", "i"},
	{"capital I with dot, capital", "İ", "I"},
	{"capital I with dot, i and dot above", "İ", "i\u0307"},
	{"sharp s", "ß", "ss"},
	{"capital sharp s", "ẞ", "ß"},
	{"capital sharp s, ss", "ẞ", "ss"},
	{"fi ligature", "ﬁ", "fi"},
	{"st ligature", "ﬆ", "st"},
	{"Kelvin sign", "\u212a", "k"},
	{"Kelvin sign, capital", "\u212a", "K"},
	{"Angstrom sign", "\u212b", "å"},
	{"Ohm sign", "\u2126", "ω"},
	{"titlecase dz", "ǅ", "ǆ"},
	{"titlecase dz, capital", "ǅ", "Ǆ"},
	{"titlecase lj", "ǈ", "ǉ"},
	{"alpha with ypogegrammeni", "ᾳ", "ᾼ"},
	{"alpha with ypogegrammeni, alpha iota", "ᾳ", "αι"},
	{"n after apostrophe", "ŉ", "ʼn"},
	{"Cherokee", "Ꭰ", "ꭰ"},
	{"Georgian Mtavruli", "Ა", "ა"},
	{"Georgian Asomtavruli", "Ⴀ", "ⴀ"},
	{"beta symbol", "ϐ", "β"},
	{"theta symbol", "ϑ", "θ"},
	{"capital theta symbol", "ϴ", "θ"},
	{"long s with dot above", "ẛ", "ṡ"},
	{"prosgegrammeni", "\u1fbe", "ι"},
	{"Armenian ech yiwn", "և", "եւ"},
	{"fullwidth A", "Ａ", "ａ"},
	{"Deseret", "\U00010400", "\U00010428"},
	{"circled A", "Ⓐ", "ⓐ"},
	{"Roman numeral one", "Ⅰ", "ⅰ"},
	{"e acute", "É", "é"},
	{"y diaeresis", "ÿ", "Ÿ"},
	{"Glagolitic", "Ⰰ", "ⰰ"},
	{"turned v", "Ʌ", "ʌ"},
	{"small capital I", "Ɪ", "ɪ"},
	{"CJK compatibility ideograph", "\uf900", "豈"},
}

// TestOutputKey_FoldsAsTheDestinationDoes pins #2192 on the filesystem the
// test runs on: two output paths have one key exactly when it opens them as
// one file. On a case-insensitive APFS volume, ſ.txt and s.txt were one
// file, and restored into one, with exit 0, as their keys differed. Folding
// more than the destination does refuses a restore that works there. A
// case-sensitive destination folds nothing (TestBatchRestore_CaseOnlyCollision).
func TestOutputKey_FoldsAsTheDestinationDoes(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	fold, err := caseInsensitive(root, io.Discard)
	require.NoError(t, err)
	foldNorm, err := normalizationInsensitive(root, io.Discard)
	require.NoError(t, err)
	if !fold {
		t.Skip("the test's temporary directory keeps case")
	}
	for i, p := range foldPairs {
		a, b := fmt.Sprintf("p%02d-%s.txt", i, p.a), fmt.Sprintf("p%02d-%s.txt", i, p.b)
		one := opensAsOne(t, a, b)
		assert.Equal(t, one, outputKey(a, fold, foldNorm) == outputKey(b, fold, foldNorm),
			"%s (%q, %q): the destination opens them as one file: %v (ignores normalization: %v)",
			p.name, p.a, p.b, one, foldNorm)
	}
}

// destFoldsAs is a SelectiveExtractor of m whose probes say the destination
// ignores case, and Unicode normalization when foldNorm, as a
// case-insensitive APFS volume does (both) or NTFS (case only).
func destFoldsAs(m *Manifest, client *mockS3Client, foldNorm bool) *SelectiveExtractor {
	se := NewSelectiveExtractor(m, client, 0)
	se.caseProbe = func(*os.Root) (bool, error) { return true, nil }
	se.normProbe = func(*os.Root) (bool, error) { return foldNorm, nil }
	return se
}

// TestCheckOutputCollisions_FoldsCaseAsAPFS pins #2192 on every platform,
// for a destination that ignores case and normalization, as a
// case-insensitive APFS volume does. Each pair was measured on one
// (TestOutputKey_FoldsAsTheDestinationDoes): ſ.txt and s.txt, and ς.txt and
// σ.txt, were restored into one file there, with exit 0.
func TestCheckOutputCollisions_FoldsCaseAsAPFS(t *testing.T) {
	cases := []struct {
		name, a, b string
		one        bool // APFS opens them as one file
	}{
		{"long s", "ſ", "s", true},
		{"final sigma", "ς", "σ", true},
		{"final sigma, capital", "ς", "Σ", true},
		{"micro sign", "µ", "μ", true},
		{"sharp s, full folding", "ß", "ss", true},
		{"capital sharp s", "ẞ", "ss", true},
		{"fi ligature", "ﬁ", "fi", true},
		{"Kelvin sign", "\u212a", "k", true},
		{"Cherokee, which cases.Fold swaps", "Ꭰ", "ꭰ", true},
		{"Deseret, outside the BMP", "\U00010400", "\U00010428", true},
		{"capital I with dot, decomposed", "İ", "i\u0307", true},
		{"dotless i", "ı", "i", false},
		{"dotless i, capital", "ı", "I", false},
		{"capital I with dot, as ToLower folded it", "İ", "i", false},
		{"two letters, one with a mark", "áι", "aί", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := "/src/d/"+tc.a+".txt", "/src/d/"+tc.b+".txt"
			m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: a}, {Path: b}}}
			dest := t.TempDir()
			root, err := os.OpenRoot(dest)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			_, _, err = destFoldsAs(m, nil, true).checkOutputCollisions(root, dest, []*FileEntry{&m.Files[0], &m.Files[1]})
			if !tc.one {
				assert.NoError(t, err, "APFS keeps %q and %q apart, so both restore", tc.a, tc.b)
				return
			}
			require.ErrorIs(t, err, ErrOutputCollision, "%q and %q are one file on APFS", tc.a, tc.b)
			assert.Contains(t, err.Error(), "ignores case")
			assert.NotContains(t, err.Error(), "normalization", "case alone makes them one path")
		})
	}
}

// TestCheckOutputCollisions_FoldedRenameAcrossVersions pins #2192 for #1043's
// cross-version path, which compares with the same key: ſ.md in an older
// version and s.md in a newer one are one file on APFS, so the older name is
// superseded by the newer. Compared lower-cased, they were two paths, and
// either version's content could be the file left on disk.
func TestCheckOutputCollisions_FoldedRenameAcrossVersions(t *testing.T) {
	v1 := &Manifest{UploadID: "v1", SourcePath: "/src", Files: []FileEntry{
		{Path: "/src/ſ.md", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"}}}
	v2 := &Manifest{UploadID: "v2", PreviousManifestID: "v1", SourcePath: "/src", Files: []FileEntry{
		{Path: "/src/s.md", S3Key: "uploads/v2/shard-0/chunk-0.tar.zst"}}}
	eff := MergeChain([]*Manifest{v2, v1})
	require.Len(t, eff.Files, 2)
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	superseded, _, err := destFoldsAs(eff, nil, true).checkOutputCollisions(root, dest,
		[]*FileEntry{&eff.Files[0], &eff.Files[1]})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"/src/ſ.md": "/src/s.md"}, superseded, "the older name is the newer's")
}

// TestCheckOutputCollisions_UpcasesOffWindows pins the fold of a destination
// that ignores case but not normalization, off Windows (upcase): Unicode's
// simple uppercase mapping of each character in the BMP, as no table there
// can be asked. On Windows it is the system's table, which
// TestOutputKey_FoldsAsTheDestinationDoes measures against the volume.
func TestCheckOutputCollisions_UpcasesOffWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows upcases by its own table")
	}
	cases := []struct {
		name, a, b string
		one        bool
	}{
		{"long s", "ſ", "s", true},
		{"final sigma", "ς", "σ", true},
		{"dotless i", "ı", "I", true},
		{"micro sign", "µ", "Μ", true},
		{"titlecase dz", "ǅ", "Ǆ", true},
		{"e acute", "é", "É", true},
		{"Kelvin sign", "\u212a", "k", false},
		{"capital I with dot", "İ", "i", false},
		{"sharp s", "ß", "ss", false},
		{"capital sharp s", "ẞ", "ß", false},
		{"Deseret, outside the BMP", "\U00010400", "\U00010428", false},
		{"normalization", "\u00e9", "e\u0301", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := "/src/"+tc.a+".txt", "/src/"+tc.b+".txt"
			m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: a}, {Path: b}}}
			dest := t.TempDir()
			root, err := os.OpenRoot(dest)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			_, _, err = destFoldsAs(m, nil, false).checkOutputCollisions(root, dest, []*FileEntry{&m.Files[0], &m.Files[1]})
			if tc.one {
				require.ErrorIs(t, err, ErrOutputCollision)
				assert.Contains(t, err.Error(), "ignores case")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestCheckOutputCollisions_UpcasesAsNTFS pins the fold of an NTFS
// destination on Windows (upcase) to what windows-latest's NTFS was measured
// to do (#2192). It keeps ſ.txt and s.txt, and ς.txt and σ.txt, apart, so
// both restore, as APFS doesn't. It keeps İ.txt and i.txt, the Kelvin sign
// and k, ẞ and ß, ǅ and ǆ, and 𐐀 and 𐐨 apart too, which strings.ToLower
// folded to one key and refused. TestOutputKey_FoldsAsTheDestinationDoes
// asks the volume itself.
func TestCheckOutputCollisions_UpcasesAsNTFS(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows can ask its upcase table")
	}
	cases := []struct {
		name, a, b string
		one        bool // windows-latest's NTFS opened them as one file
	}{
		{"long s", "ſ", "s", false},
		{"final sigma", "ς", "σ", false},
		{"micro sign", "µ", "Μ", false},
		{"dotless i", "ı", "I", false},
		{"capital I with dot", "İ", "i", false},
		{"Kelvin sign", "\u212a", "k", false},
		{"capital sharp s", "ẞ", "ß", false},
		{"titlecase dz", "ǅ", "ǆ", false},
		{"Deseret, outside the BMP", "\U00010400", "\U00010428", false},
		{"e acute", "é", "É", true},
		{"alpha with ypogegrammeni", "ᾳ", "ᾼ", true},
		{"circled a", "ⓐ", "Ⓐ", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := "/src/"+tc.a+".txt", "/src/"+tc.b+".txt"
			m := &Manifest{SourcePath: "/src", Files: []FileEntry{{Path: a}, {Path: b}}}
			dest := t.TempDir()
			root, err := os.OpenRoot(dest)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()
			_, _, err = destFoldsAs(m, nil, false).checkOutputCollisions(root, dest, []*FileEntry{&m.Files[0], &m.Files[1]})
			if tc.one {
				require.ErrorIs(t, err, ErrOutputCollision, "%q and %q are one file on NTFS", tc.a, tc.b)
				assert.Contains(t, err.Error(), "ignores case")
			} else {
				assert.NoError(t, err, "NTFS keeps %q and %q apart, so both restore", tc.a, tc.b)
			}
		})
	}
}

// TestBatchRestore_FoldedNamesOnTheDestination pins #2192 end to end, on the
// filesystem the test runs on: a restore of ſ.txt and s.txt, or of ς.txt
// and σ.txt, is refused, writing nothing, where the destination opens the
// two as one file, and restores both where it doesn't. On a
// case-insensitive APFS volume it restored both into one file and reported
// err=<nil> restored=2.
func TestBatchRestore_FoldedNamesOnTheDestination(t *testing.T) {
	for _, pair := range [][2]string{{"s", "ſ"}, {"σ", "ς"}} {
		t.Run(pair[0]+"/"+pair[1], func(t *testing.T) {
			const key = "uploads/u/shard-0/chunk-0.tar.zst"
			a, b := "/src/"+pair[0]+".txt", "/src/"+pair[1]+".txt"
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
				Files:  []FileEntry{{Path: a, Size: 64, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: b, Size: 64, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			one := opensAsOne(t, pair[0]+".txt", pair[1]+".txt")
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{a, b}, dest)
			if !one {
				require.NoError(t, err)
				assert.Equal(t, int64(2), stats.Restored)
				assert.Len(t, dirEntries(t, dest), 2, "the destination keeps both")
				return
			}
			require.ErrorIs(t, err, ErrOutputCollision, "%v, with %d file(s) on disk", stats, len(dirEntries(t, dest)))
			assert.Empty(t, dirEntries(t, dest), "a refused restore writes nothing")
		})
	}
}
