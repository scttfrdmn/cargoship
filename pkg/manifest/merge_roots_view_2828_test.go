package manifest

import (
	"fmt"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootedVersion2828 is version n of a dataset at root, storing paths, each
// under the S3Key "v<n>/<path>", after version n-1, and deleting deleted.
func rootedVersion2828(n int, root string, paths []string, deleted ...string) *Manifest {
	files := make([]FileEntry, 0, len(paths))
	for _, p := range paths {
		files = append(files, fileEntry(p, fmt.Sprintf("v%d/%s", n, p), int64(n)))
	}
	prev := ""
	if n > 1 {
		prev = fmt.Sprintf("u%d", n-1)
	}
	m := datasetVersion(n, prev, tracked(true), files, deleted...)
	m.SourcePath = root
	return m
}

// TestMergeChain_AViewHoldingAWindowsEntryKeepsItsRootsCase pins #2828.
// Under --allow-mixed-roots, v1 is uploaded from Windows at C:\Data, v2
// from Linux at /data, and v3 from Linux at /Data: /data/x and /Data/x are
// two files, and the chain keeps both. A view of v1 and v2, as a prune
// compacts it and a fleet writer's cache saves it, holds a Windows writer's
// entry, so it read as a Windows writer's version (windowsVersion), its root
// /data as a Windows one, and /Data, the same but for case, as one too
// (chainRootsOf). The merge over it keyed /data/x as /Data/x (mergeKeys),
// v3's, and dropped it, while the prune named no drop. A second prune that
// compacted v3 over that view dropped v2's data with it. A root is a
// Windows writer's by itself and the files under it now.
func TestMergeChain_AViewHoldingAWindowsEntryKeepsItsRootsCase(t *testing.T) {
	v1 := rootedVersion2828(1, `C:\Data`, []string{`C:\Data\a`})
	v2 := rootedVersion2828(2, "/data", []string{"/data/x"})
	v3 := rootedVersion2828(3, "/Data", []string{"/Data/x"})
	want := []string{"v1/C:\\Data\\a", "v2//data/x", "v3//Data/x"}
	require.ElementsMatch(t, want, slices.Collect(keysOf2828(MergeChain([]*Manifest{v3, v2, v1}))), "the chain")

	plan, dropped := planOf(t, []*Manifest{v1, v2, v3}, 2)
	require.Equal(t, []string{"u2"}, plan.CompactIDs)
	assert.Empty(t, dropped)
	comp := MergeView([]*Manifest{v2, v1})
	comp.PreviousManifestID = ""
	assert.ElementsMatch(t, want, slices.Collect(keysOf2828(MergeChain([]*Manifest{v3, comp}))), "the merge over the compaction")

	// A second prune, keeping v4 alone, compacts v3 over the compaction.
	v4 := rootedVersion2828(4, "/Data", []string{"/Data/y"})
	plan, dropped = planOf(t, []*Manifest{comp, v3, v4}, 1)
	require.Equal(t, []string{"u4"}, plan.CompactIDs)
	assert.Empty(t, dropped)
	assert.Contains(t, slices.Collect(keysOf2828(MergeView([]*Manifest{v3, comp}))), "v2//data/x", "the second compaction")
}

// TestMergeChain_AWindowsRootIsOneRootWhateverTheNewestVersion pins #2828's
// second shape. mergeKeys spelled a Windows root that differs from another
// only in case as the newest version spells it (#1826), and as itself when
// the newest version's root was another: under --allow-mixed-roots, v1 at
// C:\Data and v2 at C:\data, one directory on NTFS, were two roots once v3,
// uploaded from Linux at /Data, was the newest. So v2's tombstone of
// C:\data\a named no entry, and v1's deleted C:\Data\a came back into HEAD,
// and v2's newer C:\data\b sat beside v1's older C:\Data\b. A view of v1
// and v2, whose newest is v2, read them as one root. Each Windows root is
// spelled as the newest version of that root spells it now.
func TestMergeChain_AWindowsRootIsOneRootWhateverTheNewestVersion(t *testing.T) {
	v1 := rootedVersion2828(1, `C:\Data`, []string{`C:\Data\a`, `C:\Data\b`})
	v2 := rootedVersion2828(2, `C:\data`, []string{`C:\data\b`}, `C:\data\a`)
	v3 := rootedVersion2828(3, "/Data", []string{"/Data/y"})
	want := []string{"v2/C:\\data\\b", "v3//Data/y"}
	assert.ElementsMatch(t, want, slices.Collect(keysOf2828(MergeChain([]*Manifest{v3, v2, v1}))), "the chain")
	view := MergeView([]*Manifest{v2, v1})
	assert.ElementsMatch(t, want, slices.Collect(keysOf2828(MergeChain([]*Manifest{v3, view}))), "the merge over the view")
}

// TestMergeChain_AViewMergesAsTheChain_Model is #2828's property over
// generated chains: under --allow-mixed-roots, of versions at /Data, /data,
// C:\Data or C:\data, storing a few files and deleting a few others, the
// merge over a view of each older part of the chain, as a prune compacts
// it and a fleet writer's cache saves it, holds the entries the merge of
// the chain holds, no more and no fewer. No version records how its source
// compares names, and no place changes type, so no rename in case (#2703)
// or type hide (#2195) takes part: only which roots are one root. No root
// is under another: Windows roots nested in each other that differ in case
// are #2836's.
func TestMergeChain_AViewMergesAsTheChain_Model(t *testing.T) {
	runs := 3000
	if testing.Short() {
		runs = 500
	}
	roots := []string{"/Data", "/data", `C:\Data`, `C:\data`}
	rels := []string{"x", "y", "sub/z"}
	tried := 0
	for run := range runs {
		r := rand.New(rand.NewPCG(2828, uint64(run)))
		n := 2 + r.IntN(4)
		chain := make([]*Manifest, n) // newest first
		for v := 1; v <= n; v++ {
			root := roots[r.IntN(len(roots))]
			sep := "/"
			if strings.HasPrefix(root, "C:") {
				sep = `\`
			}
			var paths, deleted []string
			for _, rel := range rels {
				p := root + sep + strings.ReplaceAll(rel, "/", sep)
				switch r.IntN(3) {
				case 0:
					paths = append(paths, p)
				case 1:
					if v > 1 {
						deleted = append(deleted, p)
					}
				}
			}
			chain[n-v] = rootedVersion2828(v, root, paths, deleted...)
		}
		want := slices.Sorted(keysOf2828(MergeChain(chain)))
		for split := 1; split < n; split++ {
			view := MergeView(chain[split:])
			got := slices.Sorted(keysOf2828(MergeChain(append(slices.Clone(chain[:split]), view))))
			if !slices.Equal(want, got) {
				t.Fatalf("run %d, split %d: the merge over the view holds %v, and the chain %v\n%s", run, split, got, want, describe2828(chain))
			}
			tried++
		}
	}
	t.Logf("%d merges over a view", tried)
}

// keysOf2828 is the S3Keys of m's files.
func keysOf2828(m *Manifest) func(func(string) bool) {
	return func(yield func(string) bool) {
		for _, f := range m.Files {
			if !yield(f.S3Key) {
				return
			}
		}
	}
}

// describe2828 is chain, newest first, as the model tests report it.
func describe2828(chain []*Manifest) string {
	var b strings.Builder
	for _, m := range chain {
		flag := "nothing"
		if m.SourceFoldsCase != nil {
			flag = fmt.Sprint(*m.SourceFoldsCase)
		}
		fmt.Fprintf(&b, "  %s at %s, folds %s:", m.UploadID, m.SourcePath, flag)
		for _, f := range m.Files {
			fmt.Fprintf(&b, " %s", f.Path)
		}
		for _, p := range m.DeletedPaths {
			fmt.Fprintf(&b, " -%s", p)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestMergeChain_AViewHidesNoFileTheChainKeeps_Model is #2823 review rounds
// 2 and 3's model, which found #2828, over chains whose places change type
// in case: under --allow-mixed-roots, of versions at /Data, /data, C:\Data
// or C:\data, each recording that its source keeps case, ignores it, or
// nothing, and each storing files at dir, Dir/x, DIR/y, a and A/b, a newer
// file of a version whose source ignores case hides an older directory's
// files the same but for case (#2195), and
//
//   - the merge of the chain holds no entry at a path a newer version
//     stores a file at: the newest mention wins;
//   - the merge over a view of each older part of the chain, as a prune
//     compacts it and a fleet writer's cache saves it, holds the entries
//     the merge of the chain holds, no more and no fewer.
//
// A version whose source ignores case stores no file under another of its
// files, however cased, nor spells a directory two ways, as its scan can't.
// No two places differ only in case, so no rename in case (#2703) takes
// part, and no root is under another (#2836).
func TestMergeChain_AViewHidesNoFileTheChainKeeps_Model(t *testing.T) {
	runs := 3000
	if testing.Short() {
		runs = 500
	}
	roots := []string{"/Data", "/data", `C:\Data`, `C:\data`}
	rels := []string{"dir", "Dir/x", "DIR/y", "a", "A/b"}
	keeps, ignores := false, true
	flags := []*bool{&keeps, &ignores, nil}
	under := func(f, d string) bool { // f is d's file, or under it, folded
		return foldASCII(f) == foldASCII(d) || strings.HasPrefix(foldASCII(f), foldASCII(d)+"/")
	}
	tried, hidden := 0, 0
	for run := range runs {
		r := rand.New(rand.NewPCG(2823, uint64(run)))
		n := 2 + r.IntN(4)
		chain := make([]*Manifest, n) // newest first
		for v := 1; v <= n; v++ {
			root, folds := roots[r.IntN(len(roots))], flags[r.IntN(len(flags))]
			sep := "/"
			if strings.HasPrefix(root, "C:") {
				sep = `\`
			}
			var paths, held []string
			for _, rel := range rels {
				if r.IntN(2) == 0 {
					continue
				}
				clash := slices.ContainsFunc(held, func(h string) bool {
					if folds != nil && *folds { // and spells each directory one way
						return under(rel, h) || under(h, rel) ||
							path.Dir(rel) != path.Dir(h) && foldASCII(path.Dir(rel)) == foldASCII(path.Dir(h))
					}
					return rel == h || strings.HasPrefix(rel, h+"/") || strings.HasPrefix(h, rel+"/")
				})
				if clash {
					continue
				}
				held = append(held, rel)
				paths = append(paths, root+sep+strings.ReplaceAll(rel, "/", sep))
			}
			chain[n-v] = rootedVersion2828(v, root, paths)
			chain[n-v].SourceFoldsCase = folds
		}
		head := MergeChain(chain)
		for _, f := range head.Files {
			var v int
			_, err := fmt.Sscanf(f.S3Key, "v%d/", &v)
			require.NoError(t, err)
			for _, m := range chain[:n-v] {
				if slices.ContainsFunc(m.Files, func(e FileEntry) bool { return e.Path == f.Path }) {
					t.Fatalf("run %d: the merge of the chain holds %s (%s), which %s stores too\n%s", run, f.Path, f.S3Key, m.UploadID,
						describe2828(chain))
				}
			}
		}
		want := slices.Sorted(keysOf2828(head))
		for d, m := range chain { // the entries a type hide took out
			for _, e := range m.Files {
				if !slices.Contains(want, e.S3Key) && !slices.ContainsFunc(chain[:d], func(o *Manifest) bool {
					return slices.ContainsFunc(o.Files, func(f FileEntry) bool { return foldASCII(f.Path) == foldASCII(e.Path) })
				}) {
					hidden++
				}
			}
		}
		for split := 1; split < n; split++ {
			view := MergeView(chain[split:])
			got := slices.Sorted(keysOf2828(MergeChain(append(slices.Clone(chain[:split]), view))))
			if !slices.Equal(want, got) {
				t.Fatalf("run %d, split %d: the merge over the view holds %v, and the chain %v\n%s", run, split, got, want, describe2828(chain))
			}
			tried++
		}
	}
	t.Logf("%d merges over a view; %d entries hidden by a newer file", tried, hidden)
	require.Positive(t, hidden)
}
