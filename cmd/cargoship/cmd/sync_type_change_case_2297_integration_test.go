//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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

// sourceIgnoresCase makes each sync of the test probe its source as one
// that ignores case (syncSourceCaseProbe), so the folding paths run on a
// filesystem that keeps case too (#2297 review).
func sourceIgnoresCase(t *testing.T) {
	t.Helper()
	prev := syncSourceCaseProbe
	t.Cleanup(func() { syncSourceCaseProbe = prev })
	syncSourceCaseProbe = func(string) *bool {
		folds := true
		return &folds
	}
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
// Each case runs on the source as this filesystem compares names, and as a
// source that ignores case, so CI, which keeps case, runs the folding path
// to the restore too (#2297 review).
func TestSync_ATypeChangeThatOnlyChangesCaseRestores(t *testing.T) {
	for _, forced := range []bool{false, true} {
		t.Run("ignores case "+map[bool]string{false: "as this filesystem does", true: "forced"}[forced], func(t *testing.T) {
			folds := foldsCaseHere(t)
			if forced {
				sourceIgnoresCase(t)
				folds = true
			}
			typeChangesOnlyInCase(t, folds)
		})
	}
}

// typeChangesOnlyInCase is TestSync_ATypeChangeThatOnlyChangesCaseRestores
// with each sync's source probed as folds says.
func typeChangesOnlyInCase(t *testing.T, folds bool) {
	t.Helper()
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

// TestSync_ARootThatIgnoresCaseOverADirectoryThatKeepsItLosesNoFile (#2297
// review): the probe answers for the root, and a merge applied its answer
// to every path of the version. A source can ignore case at its root and
// keep it below: a Samba share of ext4 over SMB, a directory WSL made case
// sensitive, a case-sensitive volume mounted inside the root. There sub/
// holds both the file dir and the directory Dir/. v2 stores sub/dir, and
// its merge hid v1's sub/Dir/x.dat, so HEAD silently lost a file the
// source holds, verify passed, and each sync after stored the one HEAD
// left out, which hid the other, forever. A directory that holds two names
// equal but for case keeps case, so a version whose scan finds one records
// that its source keeps case, and the merge keeps both.
func TestSync_ARootThatIgnoresCaseOverADirectoryThatKeepsItLosesNoFile(t *testing.T) {
	if foldsCaseHere(t) {
		t.Skip("this filesystem ignores case, so one directory can't hold both dir and Dir")
	}
	sourceIgnoresCase(t) // the root's answer, as a share's SMB client gets it
	e := newUploadEmulator(t)
	prefix := "case-kept-below-2297"
	body := func(s string) string { return "cargoship-test " + s + "\n" }
	v1 := map[string]string{"a.dat": body("a"), "sub/Dir/x.dat": body("x")}
	src := writeSourceTree(t, v1)
	old := time.Now().Add(-3 * time.Hour)
	for p := range v1 {
		require.NoError(t, os.Chtimes(filepath.Join(src, filepath.FromSlash(p)), old, old))
	}
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	touchFile(t, src, "sub/dir", body("dir, a file beside Dir/"), time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix))

	vs := deletionTestVersions(t, e, prefix) // oldest first
	require.Len(t, vs, 2)
	if assert.NotNil(t, vs[0].SourceFoldsCase) {
		assert.True(t, *vs[0].SourceFoldsCase, "v1's scan finds no two names equal but for case: the root's answer")
	}
	if assert.NotNil(t, vs[1].SourceFoldsCase) {
		assert.False(t, *vs[1].SourceFoldsCase, "sub/ holds dir and Dir/, so the source keeps case there")
	}
	want := map[string]string{"a.dat": body("a"), "sub/Dir/x.dat": body("x"), "sub/dir": body("dir, a file beside Dir/")}
	assert.Equal(t, want, restoredVersionTree(t, e, prefix, 0), "HEAD holds every file the source does")

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	assert.Contains(t, out, "Total Files:      3 files")

	out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "No changes detected", "the next sync stores neither again")
}

// TestSync_ADeletionOnlyVersionRecordsHowItsSourceComparesNames (#2297
// review): a version whose only change is deletions is written without
// the pipeline, and recorded nothing, so verify of a dataset at such a
// version compared names exactly. It records what the version it builds
// on does: the sync found nothing to store, so the source holds that
// version's names less the deleted ones.
func TestSync_ADeletionOnlyVersionRecordsHowItsSourceComparesNames(t *testing.T) {
	for _, folds := range []bool{false, true} {
		t.Run("ignores case "+strconv.FormatBool(folds), func(t *testing.T) {
			prev := syncSourceCaseProbe
			t.Cleanup(func() { syncSourceCaseProbe = prev })
			syncSourceCaseProbe = func(string) *bool {
				f := folds
				return &f
			}
			e := newUploadEmulator(t)
			prefix := "deletion-only-case-2297"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			require.Empty(t, vs[1].Files, "a deletion-only version")
			if assert.NotNil(t, vs[1].SourceFoldsCase) {
				assert.Equal(t, folds, *vs[1].SourceFoldsCase)
			}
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

// TestSync_NamesVerifyFoldsAsOneKeepVerifyPassing pins #2297's review,
// round 2, point 2. Verify of a version that records that its source
// ignores case folds its names fully, as a restore to APFS does, but the
// scan's pair check folded only ASCII letters. So a source that keeps apart
// two names APFS folds together recorded that it ignores case: on NTFS, the
// file straße beside the directory strasse/, or an NFD name beside its NFC
// form, and ä beside Ä/ in a directory that keeps case below a root that
// ignores it. The merge kept both, and a restore to NTFS or Linux restored
// both, but verify failed the version, saying its source ignores case, and
// failed each version `sync --force` wrote, for good. The scan now finds
// such a pair, so the version records that its source keeps case, and
// verify compares its names exactly. Each case runs where the filesystem
// keeps the two names apart, as CI's does, with the root's probe forced to
// answer that it ignores case.
func TestSync_NamesVerifyFoldsAsOneKeepVerifyPassing(t *testing.T) {
	nfd, nfc := string([]rune{0x65, 0x301}), string(rune(0xE9)) // é in NFD and in NFC
	for _, tc := range []struct{ name, file, dir string }{
		{name: "straße beside strasse/", file: "stra" + string(rune(0xDF)) + "e", dir: "strasse"},
		{name: "an NFD name beside its NFC form", file: nfd, dir: nfc},
		{name: "ä beside Ä/", file: string(rune(0xE4)), dir: string(rune(0xC4))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(probe, tc.file), nil, 0o600))
			if _, err := os.Lstat(filepath.Join(probe, tc.dir)); err == nil {
				t.Skip("this filesystem takes the two names for one")
			}
			sourceIgnoresCase(t)
			e := newUploadEmulator(t)
			prefix := "full-fold-pair-2297"
			body := func(s string) string { return "cargoship-test " + s + "\n" }
			files := map[string]string{"a.dat": body("a"), "sub/" + tc.file: body("file"), "sub/" + tc.dir + "/x.dat": body("x")}
			src := writeSourceTree(t, files)
			require.NoError(t, runSyncCmd(t, e, src, prefix))

			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			if assert.NotNil(t, vs[0].SourceFoldsCase) {
				assert.False(t, *vs[0].SourceFoldsCase, "sub/ holds two names verify folds alike, so the source keeps them apart")
			}
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID
			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			assert.Equal(t, files, restoredVersionTree(t, e, prefix, 0))
		})
	}
}

// TestSync_AnUnreadableExcludedDirectoryBesideItsPairLosesNoFile pins #2297's
// review, round 2, point 1, end to end. filepath.Walk calls back once for
// a directory it can't read, with its info and the error, and the scan gave
// the pair check only the callbacks without both. So below a root that
// ignores case, vol/Private/, made unreadable and excluded so the sync goes
// on (#705), beside the file vol/private, recorded that the source ignores
// case: vol/private hid the older version's vol/Private/x.dat in HEAD, and
// verify passed. Every callback now reaches the check.
func TestSync_AnUnreadableExcludedDirectoryBesideItsPairLosesNoFile(t *testing.T) {
	if foldsCaseHere(t) {
		t.Skip("this filesystem ignores case, so one directory can't hold both private and Private")
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("mode 000 doesn't make a directory unreadable here")
	}
	sourceIgnoresCase(t)
	e := newUploadEmulator(t)
	prefix := "case-kept-unreadable-2297"
	body := func(s string) string { return "cargoship-test " + s + "\n" }
	v1 := map[string]string{"a.dat": body("a"), "vol/Private/x.dat": body("x")}
	src := writeSourceTree(t, v1)
	old := time.Now().Add(-3 * time.Hour)
	for p := range v1 {
		require.NoError(t, os.Chtimes(filepath.Join(src, filepath.FromSlash(p)), old, old))
	}
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	touchFile(t, src, "vol/private", body("private, a file beside Private/"), time.Now().Add(-time.Hour))
	locked := filepath.Join(src, "vol", "Private")
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) }) //nolint:gosec // restored so TempDir cleanup can remove it
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--exclude", "vol/Private"))
	require.NoError(t, os.Chmod(locked, 0o750)) //nolint:gosec // the restore below reads nothing of it

	vs := deletionTestVersions(t, e, prefix) // oldest first
	require.Len(t, vs, 2)
	if assert.NotNil(t, vs[1].SourceFoldsCase) {
		assert.False(t, *vs[1].SourceFoldsCase, "vol/ holds private and Private/, so the source keeps case there")
	}
	want := map[string]string{"a.dat": body("a"), "vol/Private/x.dat": body("x"),
		"vol/private": body("private, a file beside Private/")}
	assert.Equal(t, want, restoredVersionTree(t, e, prefix, 0), "HEAD holds vol/Private/x.dat, which v2 left out")
}

// TestSync_AnExcludedDirectoryWhosePairAnOlderVersionHoldsKeepsVerifyPassing
// pins #2297's review, round 3, point 1. Below a root that ignores case,
// cs/, a directory that keeps it, holds the file cs/dir beside cs/Dir/x.dat,
// so v1 records that its source keeps case. v2, which excludes cs/, reads
// no name inside it, and records that its source ignores case, while HEAD
// keeps v1's cs/ entries. The merged view took v2's answer, and verify then
// failed path-types on cs/dir beside cs/Dir/x.dat, at v2 and at each
// version after it, until a `sync --force`. The view now compares names
// without case only when every version it holds entries of records that its
// source ignores case.
func TestSync_AnExcludedDirectoryWhosePairAnOlderVersionHoldsKeepsVerifyPassing(t *testing.T) {
	if foldsCaseHere(t) {
		t.Skip("this filesystem ignores case, so one directory can't hold both dir and Dir")
	}
	sourceIgnoresCase(t)
	e := newUploadEmulator(t)
	prefix := "case-kept-excluded-2297"
	body := func(s string) string { return "cargoship-test " + s + "\n" }
	v1 := map[string]string{"a.dat": body("a"), "cs/dir": body("dir, a file beside Dir/"), "cs/Dir/x.dat": body("x")}
	src := writeSourceTree(t, v1)
	old := time.Now().Add(-3 * time.Hour)
	for p := range v1 {
		require.NoError(t, os.Chtimes(filepath.Join(src, filepath.FromSlash(p)), old, old))
	}
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	touchFile(t, src, "b.dat", body("b"), time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--exclude", "cs"))

	vs := deletionTestVersions(t, e, prefix) // oldest first
	require.Len(t, vs, 2)
	if assert.NotNil(t, vs[0].SourceFoldsCase) {
		assert.False(t, *vs[0].SourceFoldsCase, "cs/ holds dir and Dir/, so v1's source keeps case there")
	}
	if assert.NotNil(t, vs[1].SourceFoldsCase) {
		assert.True(t, *vs[1].SourceFoldsCase, "v2 reads no name inside cs/, and its root ignores case")
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	want := map[string]string{"a.dat": body("a"), "b.dat": body("b"), "cs/dir": body("dir, a file beside Dir/"),
		"cs/Dir/x.dat": body("x")}
	assert.Equal(t, want, restoredVersionTree(t, e, prefix, 0), "HEAD keeps v1's cs/, which v2 left out")
}

// probeAnswers makes each sync of the test probe its source as answering
// folds (syncSourceCaseProbe), nil as a release before v0.54.0 recorded
// nothing, until it is called again.
func probeAnswers(t *testing.T, folds *bool) {
	t.Helper()
	prev := syncSourceCaseProbe
	t.Cleanup(func() { syncSourceCaseProbe = prev })
	syncSourceCaseProbe = func(string) *bool { return cloneFolds(folds) }
}

// cloneFolds is a copy of folds, or nil.
func cloneFolds(folds *bool) *bool {
	if folds == nil {
		return nil
	}
	f := *folds
	return &f
}

// viewFoldsCase is what the merged view of m's chain under prefix records
// of its source's names (SourceFoldsCase): "true", "false", or "".
func viewFoldsCase(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest) string {
	t.Helper()
	eff, err := manifest.ResolveEffective(context.Background(), m, func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	})
	require.NoError(t, err)
	if eff.SourceFoldsCase == nil {
		return ""
	}
	return strconv.FormatBool(*eff.SourceFoldsCase)
}

// TestSync_AnUpgradedDatasetsCaseResidueStillFailsVerify pins #2297's
// review, round 4, point 1, end to end. Before v0.54.0 a sync of the
// directory Dir/ that became the file dir kept Dir/x.dat beside dir, and
// recorded nothing of how its source compares names. Round 3 compared a
// view that holds a file of such a version exactly, so once a v0.54.0 sync
// recorded that the source ignores case, verify passed the pair, while a
// restore to a destination that ignores case refused it. A version that
// records nothing defers to the newest now, so verify fails the pair and
// names `sync --force`, as the restore refuses it.
func TestSync_AnUpgradedDatasetsCaseResidueStillFailsVerify(t *testing.T) {
	yes := true
	e := newUploadEmulator(t)
	prefix := "case-residue-upgraded-2297"
	body := func(s string) string { return "cargoship-test " + s + "\n" }
	src := writeSourceTree(t, map[string]string{"a.dat": body("a"), "Dir/x.dat": body("x")})
	old := time.Now().Add(-3 * time.Hour)
	for _, p := range []string{"a.dat", "Dir/x.dat"} {
		require.NoError(t, os.Chtimes(filepath.Join(src, filepath.FromSlash(p)), old, old))
	}
	probeAnswers(t, nil) // v1 and v2, as a release before v0.54.0 wrote them
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	require.NoError(t, os.RemoveAll(filepath.Join(src, "Dir")))
	touchFile(t, src, "dir", body("dir, a file where Dir/ was"), time.Now().Add(-2*time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	probeAnswers(t, &yes) // v3, by v0.54.0 on a source that ignores case
	touchFile(t, src, "b.dat", body("b"), time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, prefix))

	vs := deletionTestVersions(t, e, prefix) // oldest first
	require.Len(t, vs, 3)
	assert.Nil(t, vs[0].SourceFoldsCase)
	assert.Nil(t, vs[1].SourceFoldsCase)
	if assert.NotNil(t, vs[2].SourceFoldsCase) {
		assert.True(t, *vs[2].SourceFoldsCase)
	}
	assert.Equal(t, "true", viewFoldsCase(t, e, prefix, vs[2]), "v1 and v2 record nothing, so the view is v3's")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[2].UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	if assert.Error(t, err, "verify must fail the residue:\n%s", out) {
		assert.Contains(t, out, "Validation: FAIL")
		assert.Contains(t, out, filepath.Join(src, "dir")+" is also the directory of 1 other file(s) ("+
			filepath.Join(src, "Dir", "x.dat")+" among them)")
		assert.Contains(t, out, "its source ignores case")
		assert.Contains(t, out, "or before #2297 when their names differ only in case")
		assert.Contains(t, out, "sync --force")
	}
	if foldsCaseHere(t) {
		rout, rerr := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
		assert.Error(t, rerr, "a restore here refuses the pair, as verify does:\n%s", rout)
	}
}

// TestSync_ACompactionAndADeletionOnlyVersionRecordTheViewsAnswer pins
// #2297's review, round 4, nit 4. A view that holds a file of a version
// that records that its source keeps case records false, though the
// newest version records true. A version whose only change is deletions
// records the view it builds on, so it records false, and so does the view
// after it, though its tombstones leave no file of that version's, until a
// version that stores a file records true. A compaction a `dataset prune`
// writes is the view, so it records false, and a later view compares
// exactly while it holds any file of the compaction's, until `sync --force`.
func TestSync_ACompactionAndADeletionOnlyVersionRecordTheViewsAnswer(t *testing.T) {
	no, yes := false, true
	body := func(s string) string { return "cargoship-test " + s + "\n" }
	t.Run("a deletion-only version", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := "case-view-deletion-only-2297"
		src := writeSourceTree(t, map[string]string{"a.dat": body("a"), "b.dat": body("b")})
		probeAnswers(t, &no)
		require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
		probeAnswers(t, &yes)
		touchFile(t, src, "c.dat", body("c"), time.Now().Add(time.Minute))
		require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
		require.NoError(t, os.Remove(filepath.Join(src, "a.dat")))
		require.NoError(t, os.Remove(filepath.Join(src, "b.dat")))
		require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes", "--max-delete-percent", "100"))
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 3)
		assert.Equal(t, "false", viewFoldsCase(t, e, prefix, vs[1]), "v2's view holds v1's files")
		require.Empty(t, vs[2].Files, "v3 is a deletion-only version, of v1's last files")
		if assert.NotNil(t, vs[2].SourceFoldsCase) {
			assert.False(t, *vs[2].SourceFoldsCase, "v3 records the view it builds on")
		}
		assert.Equal(t, "false", viewFoldsCase(t, e, prefix, vs[2]))

		touchFile(t, src, "d.dat", body("d"), time.Now().Add(2*time.Minute))
		require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
		vs = deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 4)
		assert.Equal(t, "true", viewFoldsCase(t, e, prefix, vs[3]), "the view holds no file of v1's")
	})
	t.Run("a compaction", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := "case-view-compaction-2297"
		src := writeSourceTree(t, map[string]string{"a.dat": body("a")})
		probeAnswers(t, &no)
		require.NoError(t, runSyncCmd(t, e, src, prefix))
		probeAnswers(t, &yes)
		touchFile(t, src, "b.dat", body("b"), time.Now().Add(time.Minute))
		require.NoError(t, runSyncCmd(t, e, src, prefix))
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 2)
		out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", vs[0].DatasetID,
			"--keep-last", "1", "--force", "--region", testRegion)
		require.NoError(t, err, out)
		vs = deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 1, "the prune compacted v2")
		if assert.NotNil(t, vs[0].SourceFoldsCase) {
			assert.False(t, *vs[0].SourceFoldsCase, "the compaction holds v1's a.dat")
		}

		touchFile(t, src, "c.dat", body("c"), time.Now().Add(2*time.Minute))
		require.NoError(t, runSyncCmd(t, e, src, prefix))
		vs = deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 2)
		if assert.NotNil(t, vs[1].SourceFoldsCase) {
			assert.True(t, *vs[1].SourceFoldsCase)
		}
		assert.Equal(t, "false", viewFoldsCase(t, e, prefix, vs[1]), "the view holds the compaction's files")

		require.NoError(t, runSyncCmd(t, e, src, prefix, "--force"))
		vs = deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 3)
		assert.Equal(t, "true", viewFoldsCase(t, e, prefix, vs[2]), "a full version holds no older file")
	})
}
