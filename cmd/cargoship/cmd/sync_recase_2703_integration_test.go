//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sourceKeepsCase makes each sync of the test probe its source as one that
// keeps case (syncSourceCaseProbe), as Linux's do, so a filesystem that
// ignores case runs that path too.
func sourceKeepsCase(t *testing.T) {
	t.Helper()
	prev := syncSourceCaseProbe
	t.Cleanup(func() { syncSourceCaseProbe = prev })
	syncSourceCaseProbe = func(string) *bool {
		folds := false
		return &folds
	}
}

// TestSync_ARenameOnlyInCaseLeavesHEADOneName pins #2703. On a source that
// ignores case, a.txt and A.txt are one place, but a sync without
// --track-deletes that found a.txt renamed to A.txt stored the new name and
// recorded no tombstone of the old one, so HEAD held both, a state the
// source was never in, and a restore of it to a destination that ignores
// case refused without --newest-name-wins. When the newer version records
// that its source ignores case, HEAD now holds the new name only, and a prune
// that removes the version holding the old name drops no file. On a source
// that keeps case the two names can be two files, so HEAD holds both, as
// before. Each runs with the probe forced, so CI, which keeps case, runs
// the folding path too.
func TestSync_ARenameOnlyInCaseLeavesHEADOneName(t *testing.T) {
	for _, folds := range []bool{true, false} {
		t.Run("source ignores case "+strconv.FormatBool(folds), func(t *testing.T) {
			if folds {
				sourceIgnoresCase(t)
			} else {
				sourceKeepsCase(t)
			}
			e := newUploadEmulator(t)
			const prefix = "recase-2703"
			body := func(s string) string { return "cargoship-test 2703 " + s + "\n" }
			v1 := map[string]string{"a.txt": body("a, v1"), "keep.txt": body("keep")}
			src := writeSourceTree(t, v1)
			old := time.Now().Add(-3 * time.Hour)
			for p := range v1 {
				require.NoError(t, os.Chtimes(filepath.Join(src, p), old, old))
			}
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			require.NoError(t, os.Rename(filepath.Join(src, "a.txt"), filepath.Join(src, "A.txt")))
			touchFile(t, src, "A.txt", body("A, renamed"), time.Now().Add(-time.Hour))
			require.NoError(t, runSyncCmd(t, e, src, prefix))

			vs := deletionTestVersions(t, e, prefix) // oldest first
			require.Len(t, vs, 2)
			require.Empty(t, vs[1].DeletedPaths, "a default sync records no tombstones")
			for _, v := range vs {
				if assert.NotNil(t, v.SourceFoldsCase, "version %d records how its source compares names", v.VersionOrdinal) {
					assert.Equal(t, folds, *v.SourceFoldsCase, "version %d", v.VersionOrdinal)
				}
			}
			names := map[string]bool{}
			for _, f := range manifest.MergeChain([]*manifest.Manifest{vs[1], vs[0]}).Files {
				rel, err := filepath.Rel(src, f.Path)
				require.NoError(t, err)
				names[filepath.ToSlash(rel)] = true
			}
			want := map[string]bool{"A.txt": true, "keep.txt": true}
			if !folds {
				want["a.txt"] = true // two files, as a source that keeps case can hold them
			}
			assert.Equal(t, want, names, "HEAD's names")
			v1Want := map[string]string{"a.txt": body("a, v1"), "keep.txt": body("keep")}
			assert.Equal(t, v1Want, restoredVersionTree(t, e, prefix, 1), "v1 restores as it was")
			if !folds {
				return // its HEAD restores both only to a destination that keeps case (#1433)
			}

			headWant := map[string]string{"A.txt": body("A, renamed"), "keep.txt": body("keep")}
			assert.Equal(t, headWant, restoredVersionTree(t, e, prefix, 0),
				"HEAD restores as the source is, with no --newest-name-wins")
			url := "s3://" + e.bucket + "/" + prefix
			out, err := runOut(t, NewVerifyCmd(), url+"/uploads/"+vs[1].UploadID, "--region", testRegion, "--deep")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			assert.Contains(t, out, "Total Files:      2 files")

			// The prune of v1 drops no file: A.txt is a.txt renamed. It was
			// refused once the merge hid a.txt, as a file no kept version
			// held and no version recorded deleted.
			id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
			require.NoError(t, err)
			out, err = runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", id, "--keep-last", "1", "--force",
				"--region", testRegion)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "Drop:")
			assert.Contains(t, out, "Pruned 1 version(s)")
			require.Len(t, deletionTestVersions(t, e, prefix), 1)
			assert.Equal(t, headWant, restoredVersionTree(t, e, prefix, 0), "the compacted HEAD holds the new name only")

			out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "No changes detected", "the next sync finds the dataset as the source is")
		})
	}
}

// TestSync_ARenameOnlyInCaseOverAnUpgradedDatasetLeavesOneName pins #2728's
// review. v1 records nothing of its source, as each version before v0.54.0,
// and v2 and v3 that it ignores case; v3 finds v1's a.txt renamed to A.txt.
// The newer version's answer decides, so HEAD holds A.txt only, whether the
// chain is read as it is or over the compaction a prune wrote of v2, whose
// one answer, v2's, the hide took for v1's entries too: the two HEADs
// disagreed. Without the prune, v1 still restores a.txt by --version.
func TestSync_ARenameOnlyInCaseOverAnUpgradedDatasetLeavesOneName(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		t.Run("pruned "+strconv.FormatBool(pruned), func(t *testing.T) {
			var answer *bool // the probe's: nothing, then that the source ignores case
			prev := syncSourceCaseProbe
			t.Cleanup(func() { syncSourceCaseProbe = prev })
			syncSourceCaseProbe = func(string) *bool { return answer }
			e := newUploadEmulator(t)
			const prefix = "recase-upgraded-2728"
			url := "s3://" + e.bucket + "/" + prefix
			body := func(s string) string { return "cargoship-test 2728 " + s + "\n" }
			v1 := map[string]string{"a.txt": body("a, v1"), "keep.txt": body("keep")}
			src := writeSourceTree(t, v1)
			old := time.Now().Add(-3 * time.Hour)
			for p := range v1 {
				require.NoError(t, os.Chtimes(filepath.Join(src, p), old, old))
			}
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			require.Nil(t, vs[0].SourceFoldsCase, "v1 records nothing, as before v0.54.0")

			folds := true
			answer = &folds
			touchFile(t, src, "b.txt", body("b, v2"), time.Now().Add(-2*time.Hour))
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			if pruned {
				id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
				require.NoError(t, err)
				out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", id, "--keep-last", "1", "--force",
					"--region", testRegion)
				require.NoError(t, err, out)
				assert.Contains(t, out, "Pruned 1 version(s)")
				assert.NotContains(t, out, "Drop:")
			}

			require.NoError(t, os.Rename(filepath.Join(src, "a.txt"), filepath.Join(src, "A.txt")))
			touchFile(t, src, "A.txt", body("A, renamed"), time.Now().Add(-time.Hour))
			require.NoError(t, runSyncCmd(t, e, src, prefix))

			head := map[string]string{"A.txt": body("A, renamed"), "b.txt": body("b, v2"), "keep.txt": body("keep")}
			assert.Equal(t, head, restoredVersionTree(t, e, prefix, 0), "HEAD holds the new name only")
			if !pruned {
				assert.Equal(t, v1, restoredVersionTree(t, e, prefix, 1), "v1 still restores the old name")
			}
		})
	}
}
