//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// foldsCaseHere reports whether the filesystem t.TempDir() is on opens a
// name under another case as the same file, by writing one and looking it
// up under the other case.
func foldsCaseHere(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Probe-Aa"), nil, 0o600))
	_, err := os.Lstat(filepath.Join(dir, "pROBE-aA"))
	return err == nil
}

// TestSync_ATypeChangeThatOnlyChangesCaseRestores pins #2297. #2195 hides
// an older version's entries when a newer version changes a path between a
// file and a directory, but compared the paths with their case. On a source
// that ignores case, as macOS's APFS and NTFS do by default, the directory
// Dir/ that became the file dir is one place, so Dir/x.dat is gone from it.
// HEAD kept both: a restore of it refused with an output path collision,
// `verify --deep` passed, and the next sync found no changes, so only `sync
// --force` brought the dataset back. Such a version's entries now hide the
// older ones by the names as its source compares them. On a source that
// keeps case, as Linux's do, Dir/x.dat and dir are two paths, and both stay.
func TestSync_ATypeChangeThatOnlyChangesCaseRestores(t *testing.T) {
	folds := foldsCaseHere(t)
	for _, c := range []struct {
		name         string
		before, then map[string]string // the source at v1 and at v2, by file
		drop         string            // what is removed from the source before v2
	}{
		{name: "a directory becomes a file", drop: "Dir",
			before: map[string]string{"a.dat": "a", "Dir/x.dat": "x"},
			then:   map[string]string{"a.dat": "a", "dir": "dir, a file now"}},
		{name: "a file becomes a directory", drop: "data",
			before: map[string]string{"a.dat": "a", "data": "data, a file"},
			then:   map[string]string{"a.dat": "a", "Data/x.dat": "x, under Data now"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "type-change-case-2297"
			body := func(s string) string { return "cargoship-test " + s + "\n" }
			before, then := map[string]string{}, map[string]string{}
			for p, s := range c.before {
				before[p] = body(s)
			}
			for p, s := range c.then {
				then[p] = body(s)
			}
			src := writeSourceTree(t, before)
			old := time.Now().Add(-3 * time.Hour)
			for p := range before {
				require.NoError(t, os.Chtimes(filepath.Join(src, filepath.FromSlash(p)), old, old))
			}
			require.NoError(t, runSyncCmd(t, e, src, prefix))

			require.NoError(t, os.RemoveAll(filepath.Join(src, c.drop)))
			for p, b := range then {
				if _, ok := before[p]; ok {
					continue
				}
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(src, filepath.FromSlash(p))), 0o750))
				touchFile(t, src, p, b, time.Now().Add(-time.Hour))
			}
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			require.Empty(t, vs[1].DeletedPaths, "a default sync records no tombstones")
			for _, v := range vs {
				if assert.NotNil(t, v.SourceFoldsCase, "each version records how its source compares names") {
					assert.Equal(t, folds, *v.SourceFoldsCase)
				}
			}

			// What HEAD holds: on a source that ignores case, the source as
			// it is; on one that keeps it, the older entries too, which
			// were never deleted from a dataset that doesn't track deletes,
			// and which a destination that keeps case restores beside it.
			want := then
			if !folds {
				want = map[string]string{}
				for _, files := range []map[string]string{before, then} {
					for p, b := range files {
						want[p] = b
					}
				}
			}
			assert.Equal(t, want, restoredVersionTree(t, e, prefix, 0), "HEAD restores as the source is (folds case: %v)", folds)
			assert.Equal(t, before, restoredVersionTree(t, e, prefix, 1), "v1 restores as it was")

			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			assert.Contains(t, out, "Total Files:      "+strconv.Itoa(len(want))+" files")

			out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "No changes detected", "the next sync finds the dataset as the source is")
		})
	}
}

// TestVerify_AFileOtherFilesAreUnderByCaseAgreesWithRestore: one version
// can hold dir beside Dir/x.dat, as a `dataset prune` that compacted a
// chain merged before #2297 wrote one. Of a source that ignores case no
// scan finds both, and a restore to a destination that ignores case
// refuses them, but verify compared their names with case and passed.
// It fails now, as the restore does; of a source that keeps case, both
// pass (#2297).
func TestVerify_AFileOtherFilesAreUnderByCaseAgreesWithRestore(t *testing.T) {
	folds := foldsCaseHere(t)
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := "type-collision-case-2297"
	src := writeSourceTree(t, map[string]string{"a.dat": "cargoship-test a\n", "Dir/x.dat": "cargoship-test x\n"})
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, ids[0])
	require.NoError(t, err)
	var x manifest.FileEntry
	for _, f := range m.Files {
		if filepath.Base(f.Path) == "x.dat" {
			x = f
		}
	}
	require.NotEmpty(t, x.S3Key)
	d := x
	d.Path = filepath.Join(filepath.Dir(filepath.Dir(x.Path)), "dir") // the file dir, holding x.dat's bytes
	m.Files = append(m.Files, d)
	m.TotalFiles++
	m.TotalBytes += d.Size
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[0]
	out, verr := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	dest := t.TempDir()
	rout, rerr := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	if !folds {
		require.NoError(t, verr, out)
		require.NoError(t, rerr, rout)
		return
	}
	if assert.Error(t, verr, "verify must fail:\n%s", out) {
		assert.Contains(t, out, "Validation: FAIL")
		assert.Contains(t, out, "File "+d.Path+" is also the directory of 1 other file(s) ("+x.Path+" among them)")
		assert.Contains(t, out, "its source ignores case")
	}
	if assert.Error(t, rerr, "the restore refuses them:\n%s", rout) {
		assert.Contains(t, rerr.Error(), "restore under it")
	}
}
