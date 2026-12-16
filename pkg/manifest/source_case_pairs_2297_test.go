package manifest

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCasePairs (#2297 review): a directory that holds two names equal but
// for the case of their ASCII letters is found as a walk lists it, and
// only such a directory: names in two directories, a name under another,
// and names with no letter aren't one.
func TestCasePairs(t *testing.T) {
	type visit struct {
		path string
		dir  bool
	}
	for _, tc := range []struct {
		name string
		walk []visit
		want string
	}{
		{name: "a file beside a directory equal but for case",
			walk: []visit{{"/r", true}, {"/r/a", false}, {"/r/sub", true}, {"/r/sub/Dir", true},
				{"/r/sub/Dir/x", false}, {"/r/sub/dir", false}},
			want: "/r/sub/dir"},
		{name: "two files", walk: []visit{{"/r", true}, {"/r/A.txt", false}, {"/r/a.txt", false}}, want: "/r/a.txt"},
		{name: "beside a directory the walk went down into and back up from",
			walk: []visit{{"/r", true}, {"/r/Dir", true}, {"/r/Dir/sub", true}, {"/r/Dir/sub/x", false},
				{"/r/b", false}, {"/r/dir", false}},
			want: "/r/dir"},
		{name: "a root given with a trailing separator",
			walk: []visit{{"/r/", true}, {"/r/A", false}, {"/r/a", false}}, want: "/r/a"},
		{name: "names equal but for case in two directories",
			walk: []visit{{"/r", true}, {"/r/a", true}, {"/r/a/X", false}, {"/r/b", true}, {"/r/b/x", false}}},
		{name: "a name under one equal but for case",
			walk: []visit{{"/r", true}, {"/r/d", true}, {"/r/d/D", true}, {"/r/d/D/x", false}}},
		{name: "names with no letter", walk: []visit{{"/r", true}, {"/r/1", false}, {"/r/2", false}}},
		{name: "letters beyond ASCII (round 2)", walk: []visit{{"/r", true}, {"/r/Ä", false}, {"/r/ä", false}}, want: "/r/ä"},
		{name: "one name", walk: []visit{{"/r", true}, {"/r/Data", true}, {"/r/Data/data", false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c CasePairs
			found := ""
			for _, v := range tc.walk {
				if c.See(filepath.FromSlash(v.path), v.dir) {
					require.Empty(t, found, "only the first pair is reported")
					found = filepath.ToSlash(c.Found())
				}
			}
			assert.Equal(t, tc.want, found)
			assert.Equal(t, tc.want, filepath.ToSlash(c.Found()))
		})
	}
}

// TestCasePairs_AWalkOfASource: CasePairs fed by filepath.Walk finds a
// directory that holds dir and Dir/, where the filesystem can hold both,
// and nothing in a tree that holds no such pair (#2297 review).
func TestCasePairs_AWalkOfASource(t *testing.T) {
	walk := func(root string) string {
		var c CasePairs
		require.NoError(t, filepath.Walk(root, func(path string, info fs.FileInfo, err error) error {
			require.NoError(t, err)
			c.See(path, info.IsDir())
			return nil
		}))
		return c.Found()
	}
	root := t.TempDir()
	for _, p := range []string{"a.dat", "sub/Dir/x.dat", "sub/other/dir", "Sub2/y"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, p), nil, 0o600))
	}
	assert.Empty(t, walk(root))
	if foldsCaseOn(t, root) {
		return // this filesystem can't hold sub/dir beside sub/Dir/
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "dir"), nil, 0o600))
	assert.Equal(t, filepath.Join(root, "sub", "dir"), walk(root))
}

// TestProbeSourceFoldsCase_ReadsBelowARootOfNumbers (#2297 review): a root
// whose names hold no ASCII letter, as one of 2024/ and 2025/, is answered
// by the names of the directories in it, and a link is not followed.
func TestProbeSourceFoldsCase_ReadsBelowARootOfNumbers(t *testing.T) {
	want := foldsCaseOn(t, t.TempDir())
	root := t.TempDir()
	for _, d := range []string{"2024", "2025/07"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o750))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "001"), nil, 0o600))
	assert.Nil(t, ProbeSourceFoldsCase(root), "no name holds a letter")

	elsewhere := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "Data.csv"), nil, 0o600))
	if err := os.Symlink(elsewhere, filepath.Join(root, "999")); err == nil {
		assert.Nil(t, ProbeSourceFoldsCase(root), "a link is not followed")
	}

	require.NoError(t, os.WriteFile(filepath.Join(root, "2025", "07", "Data.csv"), nil, 0o600))
	if got := ProbeSourceFoldsCase(root); assert.NotNil(t, got, "a name two directories down") {
		assert.Equal(t, want, *got)
	}
}

// TestMergeChain_ADirectoryThatKeepsCaseBelowARootThatIgnoresIt is the
// review's repro of #2297 (#2297 review): sub/ keeps case below a root
// that ignores it, and holds both the file dir and the directory Dir/. A
// version whose scan sees both records that its source keeps case, so the
// merge keeps both, and the version after it, which stores Dir/x again,
// hides neither; one version that holds both passes verify. With the
// root's answer alone recorded, the merge lost Dir/x, and the next version
// lost dir.
func TestMergeChain_ADirectoryThatKeepsCaseBelowARootThatIgnoresIt(t *testing.T) {
	v1 := foldingVersion(t, "true", "v1", "a", "sub/Dir/x")
	assert.Equal(t, map[string]string{"a": "v1", "sub/Dir/x": "v1", "sub/dir": "v2"},
		mergedFiles(foldingVersion(t, "false", "v2", "sub/dir"), v1))
	assert.Equal(t, map[string]string{"a": "v1", "sub/Dir/x": "v3", "sub/dir": "v2"},
		mergedFiles(foldingVersion(t, "false", "v3", "sub/Dir/x"), foldingVersion(t, "false", "v2", "sub/dir"), v1))
	assert.Empty(t, PathTypeCollisions(foldingVersion(t, "false", "v1", "a", "sub/dir", "sub/Dir/x")))

	// What the root's answer alone made of it.
	assert.Equal(t, map[string]string{"a": "v1", "sub/dir": "v2"},
		mergedFiles(foldingVersion(t, "true", "v2", "sub/dir"), v1))
	assert.Equal(t, map[string]string{"a": "v1", "sub/Dir/x": "v3"},
		mergedFiles(foldingVersion(t, "true", "v3", "sub/Dir/x"), foldingVersion(t, "true", "v2", "sub/dir"), v1))
}

// TestPathTypeCollisions_FoldsAsTheRestoreDoes (#2297 review): of a source
// that ignores case, verify folds names as a restore to a destination that
// ignores case and normalization does, so Ä/x beside ä, and a name in NFD
// beside its NFC form, are pairs, as the restore finds them, though the
// merge folds only ASCII letters and keeps both.
func TestPathTypeCollisions_FoldsAsTheRestoreDoes(t *testing.T) {
	nfd, nfcUpper := string([]rune{0x65, 0x301}), string(rune(0xC9)) // é in NFD, and É in NFC
	assert.Equal(t, []PathTypeCollision{{Path: "/src/" + nfd, Under: "/src/" + nfcUpper + "/x", Files: 1}},
		PathTypeCollisions(foldingVersion(t, "true", "v1", nfd, nfcUpper+"/x")), "NFD beside NFC, of another case")
	assert.Equal(t, []PathTypeCollision{{Path: "/src/ä", Under: "/src/Ä/x", Files: 1}},
		PathTypeCollisions(foldingVersion(t, "true", "v1", "a", "ä", "Ä/x")))
	assert.Empty(t, PathTypeCollisions(foldingVersion(t, "false", "v1", "a", "ä", "Ä/x")))
	assert.Equal(t, map[string]string{"Ä/x": "v1", "ä": "v1"}, mergedFiles(foldingVersion(t, "true", "v1", "ä", "Ä/x")),
		"the merge keeps both")
}

// TestCasePairs_FoldsAsVerifyDoes pins #2297's review, round 2, point 2:
// the pair check folds names as verify does (foldedKey, foldsFully), not
// by ASCII letters alone. Verify of a version that records that its source
// ignores case folds fully, as a restore to APFS does, while the pair
// check folded only ASCII letters, so a source that keeps apart names APFS
// folds together, as NTFS keeps straße and strasse, or an NFD name and its
// NFC form, recorded that it ignores case. Verify of that version then
// failed, and `sync --force` recorded the same, so it failed for good. Such
// a pair now records that the source keeps case, the merge's safe side,
// and verify compares exactly.
func TestCasePairs_FoldsAsVerifyDoes(t *testing.T) {
	nfd, nfc := string([]rune{0x65, 0x301}), string(rune(0xE9)) // é in NFD and in NFC
	sharpS, kelvin, longS := string(rune(0xDF)), string(rune(0x212A)), string(rune(0x17F))
	for _, tc := range []struct {
		name string
		a, b string // a file, then a directory, in /r
		pair bool
	}{
		{name: "straße beside strasse/", a: "stra" + sharpS + "e", b: "strasse", pair: true},
		{name: "NFD beside NFC", a: nfd, b: nfc, pair: true},
		{name: "NFD beside NFC of another case", a: nfd, b: string(rune(0xC9)), pair: true},
		{name: "the Kelvin sign beside k", a: kelvin, b: "k", pair: true},
		{name: "the long s beside S", a: longS, b: "S", pair: true},
		{name: "ß beside s", a: sharpS, b: "s"},
		{name: "two digits", a: "1", b: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c CasePairs
			c.See("/r", true)
			c.See("/r/"+tc.a, false)
			assert.Equal(t, tc.pair, c.See("/r/"+tc.b, true))
			v := foldingVersion(t, "true", "v1", tc.a, tc.b+"/x")
			assert.Equal(t, tc.pair, len(PathTypeCollisions(v)) > 0, "a pair is what verify finds")
		})
	}
}

// TestPairKey_ASCIINamesFoldAsVerifyDoes pins the pair check's fast path
// (#2297 review round 3): a name of ASCII characters alone is upper-cased
// rather than folded, which holds only while verify's fold (foldedKey,
// foldsFully) takes each such name to its upper case. Every ASCII
// character, and every two of them, is held to it, k and s among them,
// which fold with the Kelvin sign and the long s; names beyond ASCII are
// folded.
func TestPairKey_ASCIINamesFoldAsVerifyDoes(t *testing.T) {
	for a := range utf8.RuneSelf {
		one := string(rune(a))
		if got, want := pairKey(one), foldedKey(one, foldsFully, true); got != want {
			t.Fatalf("pairKey(%q) = %q, verify folds it to %q", one, got, want)
		}
		for b := range utf8.RuneSelf {
			two := one + string(rune(b))
			if got, want := pairKey(two), foldedKey(two, foldsFully, true); got != want {
				t.Fatalf("pairKey(%q) = %q, verify folds it to %q", two, got, want)
			}
		}
	}
	for _, name := range []string{"stra" + string(rune(0xDF)) + "e", string(rune(0x212A)), string(rune(0x17F)),
		string([]rune{0x65, 0x301}), "IMG_0001.jpeg" + string(rune(0xE9))} {
		assert.Equal(t, foldedKey(name, foldsFully, true), pairKey(name), "%q", name)
	}
}
