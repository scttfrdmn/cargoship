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

// TestMergeChain_ATypeHideFoldsAnOlderRootOnlyWhenItsSourceIgnoresCase pins
// #2796. #2297's type hide folded a newer version's whole merge key, root
// included, when its source ignores case, so under --allow-mixed-roots v2,
// uploaded from macOS at /data, storing the file /data/dir, hid v1's
// /Data/dir/x, uploaded from Linux at /Data, a file in a real directory of
// another root: a restore of HEAD left it out and said nothing. The root
// part is compared exactly now only for an older version that records that
// its source keeps case, on macOS or Linux; below the root the newer
// version's answer decides, as before.
//
// #2823 review round 1: everything else is folded whole, as in v0.54.0. A
// version that records nothing, as each before v0.54.0, defers to the newer
// one (#2297 review round 4), and a Windows or UNC version's roots are one
// root however they are cased (chainRootsOf): v1 at C:\Data\Sub and v2
// storing the file C:\data\sub collide on NTFS. A newer version that
// records no root, or a file outside it, is compared whole, and a root that
// ends in a separator, / or C:\, is a root all the same.
func TestMergeChain_ATypeHideFoldsAnOlderRootOnlyWhenItsSourceIgnoresCase(t *testing.T) {
	keeps, ignores := false, true
	for _, tc := range []struct {
		name           string
		oldRoot, older string
		newRoot, newer string
		oldFolds       *bool
		hidden         bool
	}{
		{"a root that keeps case beside one that ignores it", "/Data", "/Data/dir/x", "/data", "/data/dir", &keeps, false},
		{"a root that records nothing", "/Data", "/Data/dir/x", "/data", "/data/dir", nil, true},
		{"APFS roots /Data and /data", "/Data", "/Data/dir/x", "/data", "/data/dir", &ignores, true},
		{"Windows nested roots", `C:\Data\Sub`, `C:\Data\Sub\x`, `C:\data`, `C:\data\sub`, &ignores, true},
		{"one root: Dir/ became the file dir", "/data", "/data/Dir/x", "/data", "/data/dir", &keeps, true},
		{"one root: the file DIR became dir/", "/data", "/data/DIR", "/data", "/data/dir/y", &keeps, true},
		// #2823 review round 1.
		{"a newer version that records no root", "/data", "/data/Dir/x", "", "/data/dir", &keeps, true},
		{"a newer file outside its root", "/data", "/data/Dir/x", "/other", "/data/dir", &keeps, true},
		{"the root /", "/", "/data/Dir/x", "/", "/data/dir", &keeps, true},
		{"the root C:\\", `C:\`, `C:\Dir\x`, `C:\`, `C:\dir`, &keeps, true},
		{"Windows nested roots, recording nothing", `C:\Data\Sub`, `C:\Data\Sub\x`, `C:\data`, `C:\data\sub`, nil, true},
		{"Windows nested roots, one keeping case", `C:\Data\Sub`, `C:\Data\Sub\x`, `C:\data`, `C:\data\sub`, &keeps, true},
		{"UNC roots, one keeping case", "//SRV/share/Data", "//SRV/share/Data/dir/x", "//srv/share/data", "//srv/share/data/dir", &keeps, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry(tc.older, "d1x", 1)})
			v1.SourcePath, v1.SourceFoldsCase = tc.oldRoot, tc.oldFolds
			v2 := recaseVersion(2, "u1", tc.newRoot, true, []FileEntry{fileEntry(tc.newer, "d2d", 2)})
			want := []string{tc.newer}
			if !tc.hidden {
				want = []string{tc.older, tc.newer}
			}
			assert.ElementsMatch(t, want, filePaths2741(MergeChain([]*Manifest{v2, v1})))
		})
	}
}

// TestMergeChain_ATypeHideHidesTheOlderEntriesOfItsPath pins a gap the
// model test below found in #2823 review round 2: the newest mention of a
// path wins (#2195), and a type hide decided none. A type hide read each
// older version alike before #2796, so an entry it took out had no older
// entry at its path left to take. It reads them by their own records now,
// so v3's /data/dir, recording nothing and folded whole, was hidden by v5's
// /Data/Dir/x, while v1's older /data/dir, which records that its source
// keeps case and is compared in two parts, wasn't: HEAD held v1's bytes at
// /data/dir in place of v3's, and a restore wrote them.
func TestMergeChain_ATypeHideHidesTheOlderEntriesOfItsPath(t *testing.T) {
	keeps, ignores := false, true
	for _, tc := range []struct {
		name  string
		folds *bool // v3's record
	}{
		{"a newer version that records nothing", nil},
		{"a newer version whose source ignores case", &ignores},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/data/dir", "d1", 1)})
			v1.SourcePath, v1.SourceFoldsCase = "/data", &keeps
			v3 := datasetVersion(3, "u1", tracked(true), []FileEntry{fileEntry("/data/dir", "d3", 3)})
			v3.SourcePath, v3.SourceFoldsCase = "/data", tc.folds
			v5 := datasetVersion(5, "u3", tracked(true), []FileEntry{fileEntry("/Data/Dir/x", "d5", 5)})
			v5.SourcePath, v5.SourceFoldsCase = "/Data", &ignores
			head := MergeChain([]*Manifest{v5, v3, v1})
			assert.NotContains(t, storedKeys(head), "d1", "v1's /data/dir, older than v3's: %v", filePaths2741(head))
		})
	}
}

// BenchmarkMergeChain_TypeHideOverAnOlderRootThatKeepsCase is MergeChain of
// a 100,000-file version whose source keeps case and a newer one of the same
// files whose source ignores case (#2796): each newer file's place is kept
// exactly and folded below its root, for the older version's entries.
func BenchmarkMergeChain_TypeHideOverAnOlderRootThatKeepsCase(b *testing.B) {
	chain := benchChain1982("/data/src")[98:]
	keeps, ignores := false, true
	older, newer := *chain[1], *chain[1]
	older.SourceFoldsCase = &keeps
	newer.UploadID, newer.PreviousManifestID, newer.VersionOrdinal, newer.SourceFoldsCase = "u3", older.UploadID, 3, &ignores
	pair := []*Manifest{&newer, &older}
	b.ReportAllocs()
	for b.Loop() {
		MergeChain(pair)
	}
}

// TestMergeChain_AViewHidesNoTypeHiddenFileTheChainKeeps pins #2823 review
// round 2. A view (MergeView), as a prune compacts it and a fleet writer's
// cache saves it, records one SourceFoldsCase for every entry it holds: false
// once it holds a file of a version that records keeping case. So the merge
// over it compares each of its entries in two parts (#2796), those of a
// version whose source ignores case too, which the merge of the chain folds
// whole. That residual keeps a file the chain hides, a collision a restore
// names, and never hides one the chain keeps: two-part hides only what the
// whole fold hides. Under --allow-mixed-roots, v1, Linux at /Data, keeping
// case, stores /Data/a; v2, macOS at /Data, ignoring case, /Data/dir/x; v3,
// macOS at /data, ignoring case, the file /data/dir. The chain hides
// /Data/dir/x, and the merge over a view of v1 and v2 keeps it.
//
// The view's Windows-ness was its newest version's root, or any of its
// files: a view holding a Linux version's entries beside a Windows
// version's folded the Linux ones whole, so it hid /Data/dir/x, which the
// chain, comparing it in two parts, keeps. Each entry is judged by its own
// place now.
func TestMergeChain_AViewHidesNoTypeHiddenFileTheChainKeeps(t *testing.T) {
	keeps, ignores := false, true
	version := func(n int, root string, folds *bool, path string) *Manifest {
		prev := ""
		if n > 1 {
			prev = fmt.Sprintf("u%d", n-1)
		}
		m := datasetVersion(n, prev, tracked(true), []FileEntry{fileEntry(path, fmt.Sprintf("d%d", n), int64(n))})
		m.SourcePath, m.SourceFoldsCase = root, folds
		return m
	}
	for _, tc := range []struct {
		name       string
		v1, v2, v3 *Manifest
		chainHides bool // the chain hides /Data/dir/x
	}{
		{"the review's case",
			version(1, "/Data", &keeps, "/Data/a"), version(2, "/Data", &ignores, "/Data/dir/x"),
			version(3, "/data", &ignores, "/data/dir"), true},
		{"a Linux entry beside a Windows version's",
			version(1, "/Data", &keeps, "/Data/dir/x"), version(2, `C:\w`, &keeps, `C:\w\f`),
			version(3, "/data", &ignores, "/data/dir"), false},
		{"a view whose newest records nothing",
			version(1, "/Data", &keeps, "/Data/dir/x"), version(2, "/Data", nil, "/Data/f"),
			version(3, "/data", &ignores, "/data/dir"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := filePaths2741(MergeChain([]*Manifest{tc.v3, tc.v2, tc.v1}))
			require.Equal(t, tc.chainHides, !slices.Contains(chain, "/Data/dir/x"), "the chain: %v", chain)
			for _, over := range []struct {
				name string
				view *Manifest
			}{
				{"a cache's view", MergeView([]*Manifest{tc.v2, tc.v1})},
				{"a prune's compaction", func() *Manifest {
					plan, _ := planOf(t, []*Manifest{tc.v1, tc.v2, tc.v3}, 2)
					require.Equal(t, []string{"u2"}, plan.CompactIDs)
					comp := MergeView([]*Manifest{tc.v2, tc.v1})
					comp.PreviousManifestID = ""
					return comp
				}()},
			} {
				head := filePaths2741(MergeChain([]*Manifest{tc.v3, over.view}))
				assert.Subset(t, head, chain, "%s: the merge over it hides nothing the chain keeps", over.name)
				assert.Contains(t, head, "/Data/dir/x", "%s: it keeps /Data/dir/x", over.name)
			}
		})
	}
}

// TestMergeView_AViewOfAViewRecordsWhatTheViewOfTheChainRecords pins the
// record #2823 review round 2's fix makes: a view whose newest version
// records nothing, as each before v0.54.0, recorded nothing even when it
// held an entry of a version that records that its source keeps case. So
// the merge of a version whose source ignores case over it read that entry
// whole, where the merge of the chain reads it in two parts, and hid it; and
// a view over it, counting no version that keeps case, recorded true where
// the view of the chain records false (#2297 review round 3), and verify
// compared it without case.
func TestMergeView_AViewOfAViewRecordsWhatTheViewOfTheChainRecords(t *testing.T) {
	keeps, ignores := false, true
	v1 := datasetVersion(1, "", tracked(true), []FileEntry{fileEntry("/d/cs/dir", "d1", 1), fileEntry("/d/cs/Dir/x", "d1x", 1)})
	v1.SourcePath, v1.SourceFoldsCase = "/d", &keeps
	v2 := datasetVersion(2, "u1", tracked(true), []FileEntry{fileEntry("/d/b", "d2", 2)})
	v2.SourcePath = "/d"
	v3 := datasetVersion(3, "u2", tracked(true), []FileEntry{fileEntry("/d/c", "d3", 3)})
	v3.SourcePath, v3.SourceFoldsCase = "/d", &ignores
	inner := MergeView([]*Manifest{v2, v1})
	assert.Equal(t, &keeps, inner.SourceFoldsCase, "a view holding v1's entries records v1's answer")
	of, over := MergeView([]*Manifest{v3, v2, v1}), MergeView([]*Manifest{v3, inner})
	assert.Equal(t, &keeps, of.SourceFoldsCase)
	assert.Equal(t, of.SourceFoldsCase, over.SourceFoldsCase)
	res := &ValidationResult{}
	CheckPathTypes(res, over)
	assert.True(t, res.Checks["path-types"], "verify of the view over the view: %v", res.Errors)
}

// TestMergeChain_AViewHidesNoTypeHiddenFileTheChainKeeps_Model is #2823
// review round 2's property over generated chains: under --allow-mixed-roots,
// of versions at /Data, /data, C:\Data or C:\data, each recording that its
// source keeps case, ignores it, or nothing, and each storing files at
// places whose type changes only in case (dir, Dir/x, DIR/y, a, A/b), the
// merge over a view of each older part of the chain, as a prune compacts
// it and a fleet writer's cache saves it, holds every entry the merge of
// the chain holds. A version whose source ignores case stores no file under
// another of its files, however cased, nor spells a directory two ways, as
// its scan can't. No two places
// differ only in case, so no rename in case (#2703) takes part. An entry of
// a Windows root that the merge over the view holds another copy of, under
// another spelling of that root, is one file: which of a chain's Windows
// roots that differ only in case are one root follows its newest version's
// root (mergeKeys, #1826), and a view's newest is another version than the
// chain's. A merge over a view holding a Windows writer's entry, under a
// macOS or Linux root that differs from the view's only in case, is #2828's,
// not a type hide's: the view reads as a Windows writer's version, so its
// root's case is folded (chainRootsOf), and the merge drops a file of the
// view's other spelling. The model skips it.
func TestMergeChain_AViewHidesNoTypeHiddenFileTheChainKeeps_Model(t *testing.T) {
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
	tried, respelled := 0, 0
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
			var files []FileEntry
			var held []string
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
				files = append(files, fileEntry(root+sep+strings.ReplaceAll(rel, "/", sep), fmt.Sprintf("v%d/%s", v, rel), int64(v)))
			}
			prev := ""
			if v > 1 {
				prev = fmt.Sprintf("u%d", v-1)
			}
			m := datasetVersion(v, prev, tracked(true), files)
			m.SourcePath, m.SourceFoldsCase = root, folds
			chain[n-v] = m
		}
		want := MergeChain(chain)
		for split := 1; split < n; split++ {
			view := MergeView(chain[split:])
			over := append(slices.Clone(chain[:split]), view)
			if !windowsRoot(chain[0].SourcePath) && chainRootsOf(over)[0].win {
				respelled++ // #2828
				continue
			}
			got := MergeChain(over)
			keys, places := storedKeys(got), map[string]bool{}
			for _, f := range got.Files {
				places[place2823(f.Path)] = true
			}
			for _, f := range want.Files {
				if !keys[f.S3Key] && !places[place2823(f.Path)] {
					t.Fatalf("run %d, split %d: the merge over the view hides %s (%s), which the chain keeps\n%s", run, split,
						f.Path, f.S3Key, describeChain2823(chain))
				}
			}
			tried++
		}
	}
	t.Logf("%d merges over a view, and %d skipped as #2828's", tried, respelled)
	require.Greater(t, tried, 5*respelled)
}

// storedKeys is the S3Keys of m's files.
func storedKeys(m *Manifest) map[string]bool {
	out := map[string]bool{}
	for _, f := range m.Files {
		out[f.S3Key] = true
	}
	return out
}

// place2823 is path's place as the model test compares it: a Windows
// path's without case, with slashes, and any other as it is.
func place2823(path string) string {
	if strings.HasPrefix(path, "C:") {
		return foldASCII(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

// describeChain2823 is chain, newest first, as the model test reports it.
func describeChain2823(chain []*Manifest) string {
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
		b.WriteString("\n")
	}
	return b.String()
}
