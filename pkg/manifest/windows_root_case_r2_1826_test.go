package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDroppedPaths_AWindowsRootsCase pins #1826 review round 2 (F1). A
// prune placed each file as RelativeToSource does, not as a restore reads
// the version: `\` was a separator only on Windows, and a UNC root in slash
// form, as a Windows writer has recorded one since v0.45.0, kept its case.
// So with two spellings of the root, the kept view and the pruned version
// placed a file differently, and the prune named a replaced copy, or a kept
// file, as dropped: it refused, or warned, falsely. v2 replaces x and keeps
// v1's y, so a keep-last 1 drops nothing.
func TestDroppedPaths_AWindowsRootsCase(t *testing.T) {
	for _, c := range []struct {
		name, old, newer, sep string
	}{
		{`a drive root with \, on any OS`, `C:\Data`, `c:\data`, `\`},
		{`a UNC root with \, on any OS`, `\\server\share`, `\\SERVER\share`, `\`},
		{"a UNC root in slash form", "//server/share", "//SERVER/share", "/"},
		{"a drive root in slash form", "C:/Data", "c:/data", "/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v1 := datasetVersion(1, "", tracked(false),
				[]FileEntry{fileEntry(c.old+c.sep+"x", "uploads/u1/files/d1x", 1), fileEntry(c.old+c.sep+"y", "uploads/u1/files/d1y", 1)})
			v1.SourcePath = c.old
			v2 := datasetVersion(2, "u1", tracked(false), []FileEntry{fileEntry(c.newer+c.sep+"x", "uploads/u2/files/d2x", 2)})
			v2.SourcePath = c.newer
			plan, dropped := planOf(t, []*Manifest{v1, v2}, 1)
			assert.Empty(t, dropped, "v2 replaces x and keeps y")
			assert.Empty(t, plan.UnrecordedDrops(dropped))
		})
	}
}

// TestRootOf_ACasePairOfTwoWidthsIsTwoRoots pins #1826 review round 2 (F4).
// strings.EqualFold folds more than NTFS does: the Kelvin sign (U+212A)
// folds to k, but NTFS's upcase table keeps them two names. Two roots that
// differ so counted as one, so `upload --incremental` accepted a chain that
// restore then refused, its files outside the root (underFoldedRoot compares
// the root's bytes). They are two roots, and MergeChain keeps both files.
func TestRootOf_ACasePairOfTwoWidthsIsTwoRoots(t *testing.T) {
	const kelvin = "\u212A"
	chain := []*Manifest{
		rootedVersion("u2", "u1", `C:\`+kelvin, `C:\`+kelvin+`\x.txt`),
		rootedVersion("u1", "", `C:\k`, `C:\k\x.txt`),
	}
	assert.Len(t, MixedSourceRoots(chain), 2, "the Kelvin sign and k are two names on NTFS")
	var m *Manifest
	require.NotPanics(t, func() { m = MergeChain(chain) })
	assert.ElementsMatch(t, []string{`C:\` + kelvin + `\x.txt`, `C:\k\x.txt`}, paths(m.Files))
	assert.Equal(t, "C:/"+kelvin, RelativeToSource("C:/k", "C:/"+kelvin), "it isn't the root")
}

// TestRelativeToSource_ADriveRelativeRootsCase pins #1826 review round 2
// (K2): a drive-relative Windows root, "C:foo", has no case either.
func TestRelativeToSource_ADriveRelativeRootsCase(t *testing.T) {
	assert.Equal(t, "x.txt", RelativeToSource("C:foo", "c:FOO/x.txt"))
	assert.Equal(t, "c:FOOD/x.txt", RelativeToSource("C:foo", "c:FOOD/x.txt"), "at a segment boundary")
}

// TestMergeChain_ARootsCaseIsRespelledAtASegmentBoundary pins #1826 review
// round 2 (K3): only a path under the older version's root is respelled to
// the newest version's root. `c:\database\z` isn't under `c:\data`, so it
// keeps its spelling, and stays a file apart from `C:\Database\z`.
func TestMergeChain_ARootsCaseIsRespelledAtASegmentBoundary(t *testing.T) {
	m := MergeChain([]*Manifest{
		rootedVersion("u2", "u1", `C:\Data`, `C:\Data\x.txt`, `C:\Database\z.txt`),
		rootedVersion("u1", "", `c:\data`, `c:\data\x.txt`, `c:\database\z.txt`),
	})
	assert.ElementsMatch(t, []string{`C:\Data\x.txt`, `C:\Database\z.txt`, `c:\database\z.txt`}, paths(m.Files))
}
