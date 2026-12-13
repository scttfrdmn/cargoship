//go:build integration

package cmd

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// restoredVersionTree restores version (0 for HEAD) of the dataset under prefix
// and returns every regular file written, by its slash path relative to the
// destination, with its content. A restore that fails fails the test.
func restoredVersionTree(t *testing.T, e *uploadEmulator, prefix string, version int) map[string]string {
	t.Helper()
	ms := e.manifestsUnder(t, prefix)
	require.NotEmpty(t, ms)
	ds, err := manifest.DatasetIDOf(context.Background(), ms[0], inMemoryFetch(ms))
	require.NoError(t, err)
	dest := t.TempDir()
	args := []string{"s3://" + e.bucket + "/" + prefix, dest, "--dataset-id", ds, "--all", "--region", testRegion}
	if version > 0 {
		args = append(args, "--version", strconv.Itoa(version))
	}
	out, err := runOut(t, NewRestoreCmd(), args...)
	require.NoError(t, err, "version %d must restore:\n%s", version, out)
	got := map[string]string{}
	require.NoError(t, filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dest, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = string(b)
		return nil
	}))
	return got
}

// TestSync_APathThatChangesTypeRestores pins #2195. A default sync (no
// --track-deletes, as ghostship's default) of a path that became a file
// where a directory was, or the reverse, records the new entry and no
// tombstones for the old ones, and MergeChain matched exact paths: the
// dataset held d beside d/x.dat, and a restore of HEAD failed with "file
// exists", losing the current d and bringing back the stale d/x.dat; the
// reverse restored the stale file as a directory. `verify --deep` passed.
// A newer version's file at a path now hides an older version's entries
// at the paths above and below it, so HEAD restores as the source is, and
// the older version, restored by --version, as it was.
func TestSync_APathThatChangesTypeRestores(t *testing.T) {
	for _, mode := range typeChangeModes2195 {
		for _, c := range []struct {
			name         string
			before, then map[string]string // the source at v1 and at v2, by file
			drop         string            // what is removed from the source before v2
		}{
			{name: "a directory becomes a file", drop: "d",
				before: map[string]string{"a.dat": "a", "d/x.dat": "x", "d/y.dat": "y"},
				then:   map[string]string{"a.dat": "a", "d": "d, a file now"}},
			{name: "a file becomes a directory", drop: "data",
				before: map[string]string{"a.dat": "a", "data": "data, a file"},
				then:   map[string]string{"a.dat": "a", "data/x.dat": "x, under data now"}},
		} {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := "type-change-2195"
				before, then := map[string]string{}, map[string]string{}
				for p, s := range c.before {
					before[p] = mode.body(t, s)
				}
				for p, s := range c.then {
					if b, ok := before[p]; ok {
						then[p] = b // unchanged
						continue
					}
					then[p] = mode.body(t, s)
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

				assert.Equal(t, then, restoredVersionTree(t, e, prefix, 0), "HEAD restores as the source is")
				assert.Equal(t, before, restoredVersionTree(t, e, prefix, 1), "v1 restores as it was")

				url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[1].UploadID
				out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deep verification PASS")
				assert.Contains(t, out, "Total Files:      "+strconv.Itoa(len(then))+" files",
					"the dataset holds no stale entry")

				out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
				require.NoError(t, err, out)
				assert.Contains(t, out, "No changes detected", "the next sync finds the dataset as the source is")
			})
		}
	}
}

// typeChangeModes2195 are the transfer modes the #2195 test stores its
// versions in: direct objects for small files, chunks for files too large
// to go direct.
var typeChangeModes2195 = []struct {
	name string
	body func(t *testing.T, s string) string
}{
	{"direct", func(_ *testing.T, s string) string { return "cargoship-test " + s + "\n" }},
	{"chunked", func(t *testing.T, _ string) string { return randomText(t, 5<<20+1<<19) }},
}

// TestVerify_AFileOtherFilesAreUnderFails: one version can hold a file at
// d and files under d/, as a `dataset prune` that compacted a chain merged
// before #2195 wrote one, and a merge can't tell which is the source's. A
// restore of it fails, and verify passed it, --deep too (#2195). It fails
// now, naming the file.
func TestVerify_AFileOtherFilesAreUnderFails(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := "type-collision-2195"
	src := writeSourceTree(t, map[string]string{"a.dat": "cargoship-test a\n", "d/x.dat": "cargoship-test x\n"})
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
	d.Path = filepath.Dir(x.Path) // the file d, holding x.dat's bytes
	m.Files = append(m.Files, d)
	m.TotalFiles++
	m.TotalBytes += d.Size
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[0]
	for _, deep := range []bool{false, true} {
		args := []string{url, "--region", testRegion}
		if deep {
			args = append(args, "--deep")
		}
		out, err := runOut(t, NewVerifyCmd(), args...)
		if assert.Error(t, err, "deep=%v: verify must fail:\n%s", deep, out) {
			assert.Contains(t, out, "Validation: FAIL")
			assert.Contains(t, out, "File "+d.Path+" is also the directory of 1 other file(s) ("+x.Path+" among them)")
		}
	}
}
