package manifest

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRootOf_ACasePairThatDoesntLineUpIsTwoRoots pins #1826 review round 3
// (L1). One byte length doesn't line two roots up: `C:\Ks\s` and `C:\kſ\ſ`
// (the Kelvin sign, U+212A, is three bytes, and ſ, U+017F, two) are nine
// bytes each, and strings.EqualFold folds each pair, but NTFS keeps both
// apart. They counted as one root, and mergeKeys copied the older path's `\`
// into the middle of the newest root's ſ, so both copies of x.txt restored
// at x.txt, and OutsideSourceRoot counted none outside the root. Without
// the separator between (`C:\Kss`, `C:\kſſ`) two NTFS directories merged
// silently. Each rune pair must be of one width and fold equal.
func TestRootOf_ACasePairThatDoesntLineUpIsTwoRoots(t *testing.T) {
	const kelvin, longS = "\u212A", "\u017F"
	for _, c := range []struct{ name, newer, older string }{
		{"with a separator between", `C:\k` + longS + `\` + longS, `C:\` + kelvin + `s\s`},
		{"without one", `C:\k` + longS + longS, `C:\` + kelvin + "ss"},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Len(t, c.older, len(c.newer), "the two roots are of one byte length")
			chain := []*Manifest{
				rootedVersion("u2", "u1", c.newer, c.newer+`\x.txt`),
				rootedVersion("u1", "", c.older, c.older+`\x.txt`),
			}
			assert.Len(t, MixedSourceRoots(chain), 2, "NTFS keeps the two names apart")
			m := MergeChain(chain)
			assert.ElementsMatch(t, []string{c.newer + `\x.txt`, c.older + `\x.txt`}, paths(m.Files))
			assert.Equal(t, 1, OutsideSourceRoot(m).Files, "the older x.txt isn't under the newest root")
		})
	}
}

// TestMergeChain_ARespellingLinesUpRuneByRune pins #1826 review round 3 (L1)
// at MergeChain's respelling (mergeKeys). A version compacted from a chain of
// two roots holds paths outside its own root (OutsideSourceRoot): the older
// version's root is `C:\Ks\s` (the Kelvin sign), and it holds `C:\kſ\ſ\x.txt`,
// another NTFS directory's. The newer version's root, `C:\KS\S`, is the same
// root, so the older version's paths under it are keyed by the newer
// spelling. x.txt isn't under it, though strings.EqualFold folds `C:\kſ\ſ` to
// it at one byte length, so it keeps its own key, and the newer version's
// tombstone of it applies. Respelled byte for byte, its key took a `\` in the
// middle of the Kelvin sign's place, and the deleted x.txt came back.
func TestMergeChain_ARespellingLinesUpRuneByRune(t *testing.T) {
	const kelvin, longS = "\u212A", "\u017F"
	gone := `C:\k` + longS + `\` + longS + `\x.txt`
	newer := rootedVersion("u2", "u1", `C:\`+kelvin+`S\S`, `C:\`+kelvin+`S\S\y.txt`)
	newer.DeletedPaths = []string{gone}
	chain := []*Manifest{newer, rootedVersion("u1", "", `C:\`+kelvin+`s\s`, gone, `C:\`+kelvin+`s\s\y.txt`)}
	require.Empty(t, MixedSourceRoots(chain), "the two roots are one but for case")
	assert.Equal(t, []string{`C:\` + kelvin + `S\S\y.txt`}, paths(MergeChain(chain).Files),
		"x.txt is deleted, and y.txt is the newer version's")
}

// rootForms1826 are the four spellings of a root F1 pinned, each with the
// separator its writer records: a Windows writer's `\` forms, read on any
// OS, and the slash forms.
var rootForms1826 = []struct{ name, old, newer, sep string }{
	{`a drive root with \, on any OS`, `C:\Data`, `c:\data`, `\`},
	{`a UNC root with \, on any OS`, `\\server\share`, `\\SERVER\share`, `\`},
	{"a UNC root in slash form", "//server/share", "//SERVER/share", "/"},
	{"a drive root in slash form", "C:/Data", "c:/data", "/"},
}

// rootedAt is version n of dataset u1 under root, building on prev, with
// whether its sync tracks deletes, storing names and deleting deleted, each
// under root.
func rootedAt(n int, prev string, td bool, root, sep string, names []string, deleted ...string) *Manifest {
	var files []FileEntry
	for _, f := range names {
		files = append(files, fileEntry(root+sep+f, "d"+strings.Repeat("x", n)+f, int64(n)))
	}
	var gone []string
	for _, d := range deleted {
		gone = append(gone, root+sep+d)
	}
	v := datasetVersion(n, prev, tracked(td), files, gone...)
	v.SourcePath = root
	return v
}

// TestUnrecordedDrops_ATombstoneUnderTheRootsOtherCase pins #1826 review
// round 3 (L2a): UnrecordedDrops notes a tombstone where a restore of its
// version would write the path (restoredAt), as it places each copy. v2
// recorded y deleted, under the other spelling of v1's root, while the
// syncs tracked deletes, so the prune that drops v1's y names it and goes
// ahead: nothing is unrecorded. A tombstone placed as RelativeToSource
// places it, as on be4468ce, said nothing of y, and the prune refused.
func TestUnrecordedDrops_ATombstoneUnderTheRootsOtherCase(t *testing.T) {
	for _, c := range rootForms1826 {
		t.Run(c.name, func(t *testing.T) {
			plan, dropped := planOf(t, []*Manifest{
				rootedAt(1, "", true, c.old, c.sep, []string{"x", "y"}),
				rootedAt(2, "u1", true, c.newer, c.sep, nil, "y"),
				rootedAt(3, "u2", false, c.newer, c.sep, []string{"x"}),
			}, 1)
			require.Equal(t, []string{c.old + c.sep + "y"}, dropped, "the prune drops v1's y")
			assert.Empty(t, plan.UnrecordedDrops(dropped), "v2 recorded y deleted")
		})
	}
}

// TestUnrecordedDrops_AForkThatStoresUnderTheRootsOtherCase pins #1826
// review round 3 (L2b): each copy is placed, and each stored mention noted,
// where a restore of its version would write it. v2a recorded y deleted
// under one spelling of the root; v2b, a fork beside it, stored y again
// under the other, and v3 builds on v2a. A keep-last 1 keeps v3 and drops
// v2b's copy of y, which no tombstone after it excuses, so the prune names
// y. With either placed as RelativeToSource places it, the `\` forms named
// nothing, and the prune dropped v2b's copy silently.
func TestUnrecordedDrops_AForkThatStoresUnderTheRootsOtherCase(t *testing.T) {
	for _, c := range rootForms1826 {
		t.Run(c.name, func(t *testing.T) {
			v2b := rootedAt(2, "u1", true, c.old, c.sep, []string{"y"})
			v2b.UploadID = "u2b"
			plan, dropped := planOf(t, []*Manifest{
				rootedAt(1, "", true, c.old, c.sep, []string{"x", "y"}),
				rootedAt(2, "u1", true, c.newer, c.sep, nil, "y"),
				v2b,
				rootedAt(3, "u2", false, c.newer, c.sep, []string{"x"}),
			}, 1)
			require.Len(t, dropped, 1)
			unrecorded := plan.UnrecordedDrops(dropped)
			if assert.Len(t, unrecorded, 1, "v2b's copy of y is dropped, and no tombstone after it excuses it") {
				assert.Equal(t, "y", path.Base(strings.ReplaceAll(unrecorded[0], `\`, "/")))
			}
		})
	}
}
