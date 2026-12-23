package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
