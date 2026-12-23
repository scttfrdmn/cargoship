package manifest

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMergeView_ACacheUpdatedEachCycleMergesAsTheChain_Model is #2817's
// model. A view (MergeView) records each entry a type hide took out, and
// each entry with no S3Key the rule for a rename only in case still counts,
// in its UnstoredFiles (typeHiddenRecords, heldUnstored), and every view
// built over it carries them on. A fleet writer's manifest cache is such a
// view, updated each cycle: the view of the newest version over the cache
// before it. Over generated chains of up to 24 versions of one root, each
// recording that its source keeps case, ignores it, or nothing, storing
// files at places whose names differ only in case and change between a
// file and a directory, and deleting others:
//
//   - the merge over the cache of each older part of the chain holds the
//     entries the merge of the chain holds, no more and no fewer (#2809's
//     invariant), however many cycles built the cache;
//   - the cache records each path once, and no more paths than the model's
//     names: its records are bounded by the names the dataset used, not by
//     the versions or the cycles that built it.
//
// No record is dropped while a newer version can still count it, and one
// can always be counted until its path is stored again, deleted, or renamed
// only in case, which drop it (heldUnstored). A record of a view whose
// versions all ignore case still counts: given v1, ignoring case, storing
// A.txt, v2, ignoring case, A.txt/f, v3, keeping case, a.txt, and v4,
// ignoring case, A.TXT, the chain keeps a.txt beside A.TXT, and over the
// view of v1 and v2, which holds A.txt only as a record, so does the merge;
// without the record, v4 renamed a.txt (TestMergeView_ARecordStillCounts).
func TestMergeView_ACacheUpdatedEachCycleMergesAsTheChain_Model(t *testing.T) {
	runs := 2000
	if testing.Short() {
		runs = 300
	}
	merges, most, recorded, decided := 0, 0, 0, 0
	for run := range runs {
		chain := genChain2817(rand.New(rand.NewPCG(2817, uint64(run))))
		n := len(chain)
		want := slices.Sorted(keysOf2828(MergeChain(chain)))
		cache := MergeView(chain[n-1:])
		for k := n - 1; k >= 1; k-- { // the cache holds chain[k:]
			if k < n-1 {
				cache = MergeView([]*Manifest{chain[k], cache})
			}
			got := slices.Sorted(keysOf2828(MergeChain(append(slices.Clone(chain[:k]), cache))))
			if !slices.Equal(want, got) {
				t.Fatalf("run %d, the cache of %d versions: the merge over it holds %v, and the chain %v\n%s\nthe cache records %v",
					run, n-k, got, want, describe2828(chain), pathsOf2817(cache.UnstoredFiles))
			}
			merges++
			bare := *cache
			bare.UnstoredFiles = nil
			if !slices.Equal(want, slices.Sorted(keysOf2828(MergeChain(append(slices.Clone(chain[:k]), &bare))))) {
				decided++ // the records decided the merge
			}
			recs := pathsOf2817(cache.UnstoredFiles)
			if len(slices.Compact(slices.Sorted(slices.Values(recs)))) != len(recs) || len(recs) > len(rels2817) {
				t.Fatalf("run %d, the cache of %d versions records %v\n%s", run, n-k, recs, describe2828(chain))
			}
			most = max(most, len(recs))
			recorded += len(recs)
		}
	}
	t.Logf("%d merges over a cache; %d records in all, at most %d in one; %d merges the records decided", merges,
		recorded, most, decided)
	require.Positive(t, decided, "no merge of the model needs a record")
}

// rels2817 is the names the model's versions store files at, below their
// root: places whose names differ only in case, each a file in one version
// and a directory in another.
var rels2817 = []string{"a.txt", "A.txt", "a.TXT", "A.txt/f", "a.TXT/g"}

// genChain2817 is a chain of 2 to 24 versions at one root, newest first,
// from r: each recording that its source keeps case, ignores it, or
// nothing, storing some of rels2817 and deleting others. A version whose
// source ignores case stores no file under another of its files, however
// cased, as its scan can't.
func genChain2817(r *rand.Rand) []*Manifest {
	const root = "/data"
	keeps, ignores := false, true
	flags := []*bool{&keeps, &ignores, nil}
	under := func(f, d string) bool { // f is d's file, or under it, folded
		return foldASCII(f) == foldASCII(d) || strings.HasPrefix(foldASCII(f), foldASCII(d)+"/")
	}
	n := 2 + r.IntN(23)
	chain := make([]*Manifest, n) // newest first
	for v := 1; v <= n; v++ {
		folds := flags[r.IntN(len(flags))]
		var paths, deleted, held []string
		for _, rel := range rels2817 {
			switch c := r.IntN(6); {
			case c == 3:
				if v > 1 {
					deleted = append(deleted, root+"/"+rel)
				}
				continue
			case c > 3:
				continue
			}
			clash := slices.ContainsFunc(held, func(h string) bool {
				if folds != nil && *folds {
					return under(rel, h) || under(h, rel)
				}
				return rel == h || strings.HasPrefix(rel, h+"/") || strings.HasPrefix(h, rel+"/")
			})
			if clash {
				continue
			}
			held = append(held, rel)
			paths = append(paths, root+"/"+rel)
		}
		chain[n-v] = rootedVersion2828(v, root, paths, deleted...)
		chain[n-v].SourceFoldsCase = folds
	}
	return chain
}

// pathsOf2817 is the paths of files.
func pathsOf2817(files []FileEntry) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// TestMergeView_ARecordStillCounts pins why #2817 drops no record of a view
// (MergeView) that the ways it is dropped already don't: a newer version
// storing its path, or deleting it, or a rename only in case taking it. The
// rule for a rename only in case proves one when the place holds one file
// before it (recaseLedger), and a newer version can bring the files the
// place holds beside the record down to one, by storing another spelling
// there, deleting one, or both. So a record counts:
//
//   - of a view whose versions all ignore case, which no newer version can
//     tell apart from a rename: one that keeps case stores another spelling;
//   - beside another record at its place, which a newer version deletes;
//   - beside a stored file at its place, which a newer version deletes.
//
// In each, the merge of the chain keeps a file at the place beside the one
// the newest version, ignoring case, stores, and so does the merge over the
// view; without the record, that version renamed the file.
func TestMergeView_ARecordStillCounts(t *testing.T) {
	const root = "/data"
	keeps, ignores := false, true
	version := func(n int, folds *bool, paths []string, deleted ...string) *Manifest {
		for i := range paths {
			paths[i] = root + "/" + paths[i]
		}
		for i := range deleted {
			deleted[i] = root + "/" + deleted[i]
		}
		m := rootedVersion2828(n, root, paths, deleted...)
		m.SourceFoldsCase = folds
		return m
	}
	for _, tc := range []struct {
		name  string
		chain []*Manifest // newest first
		split int         // the view is of chain[split:]
		drop  string      // the record it counts
		want  []string    // the merge of the chain
	}{
		{name: "of a view whose versions all ignore case", chain: []*Manifest{
			version(4, &ignores, []string{"A.TXT"}),
			version(3, &keeps, []string{"a.txt"}),
			version(2, &ignores, []string{"A.txt/f"}),
			version(1, &ignores, []string{"A.txt"}),
		}, split: 2, drop: "A.txt", want: []string{"v3//data/a.txt", "v4//data/A.TXT"}},
		{name: "beside another record", chain: []*Manifest{
			version(5, &ignores, []string{"A.TXT"}),
			version(4, &keeps, nil, "A.txt"),
			version(3, &keeps, []string{"a.TXT"}),
			version(2, &keeps, []string{"a.txt/f", "A.txt/g"}),
			version(1, &keeps, []string{"a.txt", "A.txt"}),
		}, split: 3, drop: "a.txt", want: []string{"v3//data/a.TXT", "v5//data/A.TXT"}},
		{name: "beside a stored file", chain: []*Manifest{
			version(5, &ignores, []string{"A.TXT"}),
			version(4, &keeps, []string{"a.txt"}),
			version(3, &keeps, nil, "a.TXT"),
			version(2, &keeps, []string{"A.txt/f"}),
			version(1, &keeps, []string{"A.txt", "a.TXT"}),
		}, split: 3, drop: "A.txt", want: []string{"v4//data/a.txt", "v5//data/A.TXT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := slices.Sorted(keysOf2828(MergeChain(tc.chain)))
			require.Equal(t, tc.want, want, "the merge of the chain\n%s", describe2828(tc.chain))
			view := MergeView(tc.chain[tc.split:])
			require.Contains(t, pathsOf2817(view.UnstoredFiles), root+"/"+tc.drop, "the view records it")
			newer := slices.Clone(tc.chain[:tc.split])
			require.Equal(t, want, slices.Sorted(keysOf2828(MergeChain(append(newer, view)))), "the merge over the view")
			bare := *view
			bare.UnstoredFiles = slices.DeleteFunc(slices.Clone(view.UnstoredFiles), func(f FileEntry) bool {
				return f.Path == root+"/"+tc.drop
			})
			require.NotEqual(t, want, slices.Sorted(keysOf2828(MergeChain(append(newer, &bare)))),
				"without the record, %s renamed a file", tc.chain[0].UploadID)
		})
	}
}
