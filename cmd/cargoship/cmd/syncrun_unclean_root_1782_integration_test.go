//go:build integration

package cmd

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// files1782 is the source tree of #1782's tests, one file a level down.
var files1782 = map[string]string{"a.txt": "cargoship-test 1782 a\n", "sub/b.txt": "cargoship-test 1782 b\n"}

// uncleanRootTree writes files1782 under <parent>/src and makes parent the
// working directory, so "./src" and "src/" name it. parent has no link in it,
// so its cleaned form names the same directory.
func uncleanRootTree(t *testing.T) (parent string) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for rel, body := range files1782 {
		p := filepath.Join(parent, "src", filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
	t.Chdir(parent)
	return parent
}

// restoredTree restores upload id under prefix with --all, and returns every
// file the restore wrote, by its slash path under the destination.
func restoredTree(t *testing.T, e *uploadEmulator, prefix, id string) map[string]string {
	t.Helper()
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, dest, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	got := map[string]string{}
	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, path)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		got[filepath.ToSlash(rel)] = string(body)
		return err
	}))
	return got
}

// TestRunOneSync_AnUncleanRootIsUnchangedNextCycle pins #1782: a cycle of a
// root written "./src" or "/abs/./src" recorded it so, with the files under
// the cleaned path the walk gives ("src/a.txt"). The next cycle keyed the
// scan relative to the directory ("a.txt") and the previous version by
// stripping the recorded root's text, which "src/a.txt" doesn't start with,
// so the two never matched. Without track_deletes every cycle uploaded every
// file again; with it, every second cycle was refused as deleting them all.
func TestRunOneSync_AnUncleanRootIsUnchangedNextCycle(t *testing.T) {
	for _, tc := range []struct {
		name, root   string
		trackDeletes bool
		writeOnly    bool // diffs against the manifest cache
	}{
		{name: "./src", root: "./src"},
		{name: "./src, with track_deletes", root: "./src", trackDeletes: true},
		{name: "./src, a write-only writer", root: "./src", writeOnly: true},
		{name: "/abs/./src", root: "/./src"},
		{name: "/abs/./src, with track_deletes", root: "/./src", trackDeletes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			parent := uncleanRootTree(t)
			client := e.s3
			if tc.writeOnly {
				client = fleetRoleS3(e.s3, "writers/w1", nil)
			}
			p := fleetCycleParams(t, e, "src", client)
			p.sourcePath = tc.root
			if tc.root[0] == '/' {
				p.sourcePath = parent + tc.root
			}
			p.trackDeletes = tc.trackDeletes

			_, err := runOneSync(ctx, p)
			require.NoError(t, err)
			res, err := runOneSync(ctx, p)
			require.NoError(t, err, "nothing changed, so nothing is deleted")
			assert.True(t, res.NoChanges, "nothing changed: %+v", res.Delta)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no second version")
		})
	}
}

// TestRunOneSync_RootsThatNameOneDirectoryRestoreAlike pins #1782: a version
// of "./src", "src/" or "/abs/./src" restores as one of "/abs/src" does,
// each file at its path under the root. One recorded "./src" restored at
// <dest>/src/a.txt, and one recorded "/abs/./src" under the whole path. The
// manifest records the root cleaned, as the files under it are.
func TestRunOneSync_RootsThatNameOneDirectoryRestoreAlike(t *testing.T) {
	for _, root := range []string{"/src", "./src", "src/", "/./src"} {
		t.Run(root, func(t *testing.T) {
			e := newUploadEmulator(t)
			parent := uncleanRootTree(t)
			p := fleetCycleParams(t, e, "src", e.s3)
			p.sourcePath = root
			if root[0] == '/' {
				p.sourcePath = parent + root
			}
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)

			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, p.prefix, res.Result.UploadID)
			require.NoError(t, err)
			assert.Equal(t, filepath.ToSlash(filepath.Clean(p.sourcePath)), m.SourcePath, "the root is recorded cleaned")
			assert.Equal(t, files1782, restoredTree(t, e, p.prefix, res.Result.UploadID),
				"each file restores at its path under the root")
		})
	}
}

// TestRunOneSync_AVersionThatRecordedAnUncleanRootReadsAsItsDirectory pins
// #1782 for the versions already stored: a writer before this one recorded
// "./src" for `ghostship run ./src` (before #1642 item 3 made the agent's
// root absolute) and "/abs/./src" as written. The next cycle, of the root
// the agent now passes, finds nothing changed, and the version restores at
// the root.
func TestRunOneSync_AVersionThatRecordedAnUncleanRootReadsAsItsDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, recorded, root string // root is what this cycle backs up; both are under parent
	}{
		{"./src, now absolute", "./src", "/src"},
		{"/abs/./src", "/./src", "/./src"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			parent := uncleanRootTree(t)
			abs := func(p string) string {
				if p[0] == '/' {
					return parent + p
				}
				return p
			}
			p := fleetCycleParams(t, e, "src", e.s3)
			p.manifestCache = nil // the version is read from S3, as stored
			p.sourcePath = abs(tc.recorded)
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			id := res.Result.UploadID

			// The version as a writer before #1782 recorded it: the root as
			// written, the files under the cleaned path the walk gave.
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, id)
			require.NoError(t, err)
			m.SourcePath = filepath.ToSlash(abs(tc.recorded))
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))

			p.sourcePath = abs(tc.root)
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			assert.True(t, res.NoChanges, "nothing changed: %+v", res.Delta)
			assert.Equal(t, files1782, restoredTree(t, e, p.prefix, id), "each file restores at its path under the root")
		})
	}
}

// TestRunOneSync_AChangeOnAVersionOfAnotherRootIsAFullVersion pins #1803's
// review round 2. A version an agent before v0.52.0 recorded of "./src",
// "src/" or "../src" records a relative root, and the agent now backs up
// "/abs/src", so the two name different roots once cleaned. The no-changes
// cycle stayed so, but the next cycle with a change chained to that version,
// and the chain recorded two roots: restore refused it, and so did a prune
// that compacted it. That cycle now uploads a full version of the dataset,
// and says why. A version of "/abs/./src" names the cycle's own root, so the
// cycle chains to it.
func TestRunOneSync_AChangeOnAVersionOfAnotherRootIsAFullVersion(t *testing.T) {
	for _, tc := range []struct {
		name, recorded string
		cwd            string // under parent; parent when empty
		cached         bool   // a write-only writer, which diffs against its manifest cache
		full           bool
	}{
		{name: "./src, now absolute", recorded: "./src", full: true},
		{name: "src/, now absolute", recorded: "src/", full: true},
		{name: "../src, now absolute", recorded: "../src", cwd: "w", full: true},
		{name: "./src in the manifest cache, now absolute", recorded: "./src", cached: true, full: true},
		{name: "/abs/./src", recorded: "/./src"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			parent := uncleanRootTree(t)
			if tc.cwd != "" {
				require.NoError(t, os.Mkdir(filepath.Join(parent, tc.cwd), 0o750))
				t.Chdir(filepath.Join(parent, tc.cwd))
			}
			recorded := tc.recorded
			if recorded[0] == '/' {
				recorded = parent + recorded
			}
			root := filepath.Join(parent, "src")
			if !tc.full {
				root = recorded // the agent passes the path it always did
			}
			client := e.s3
			if tc.cached {
				client = fleetRoleS3(e.s3, "writers/w1", nil)
			}
			p := fleetCycleParams(t, e, "src", client)
			if !tc.cached {
				p.manifestCache = nil // the version is read from S3, as stored
			}
			p.sourcePath = recorded
			if tc.cached {
				p.sourcePath = root // the entry is the one this writer finds
			}
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := res.Result.UploadID

			// The version as a writer before #1782 recorded it: the root as
			// written, the files under the cleaned path the walk gave.
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
			require.NoError(t, err)
			m1.SourcePath = filepath.ToSlash(recorded)
			if tc.cached {
				for i := range m1.Files {
					rel, err := filepath.Rel(root, filepath.FromSlash(m1.Files[i].Path))
					require.NoError(t, err)
					m1.Files[i].Path = filepath.ToSlash(filepath.Join(filepath.Clean(recorded), rel))
				}
				cached, err := p.manifestCache.Load(cacheKeyFor(p), time.Hour)
				require.NoError(t, err)
				cached.SourcePath, cached.Files = m1.SourcePath, m1.Files
				require.NoError(t, p.manifestCache.Save(cacheKeyFor(p), cached, versionpkg.Version))
			}
			require.NoError(t, m1.UploadToS3(ctx, e.s3, true))

			p.sourcePath = root
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.True(t, res.NoChanges, "nothing changed: %+v", res.Delta)
			assert.Empty(t, res.ParentWarning, "a cycle with no changes writes nothing, so it has nothing to say")

			touchFile(t, filepath.Join(parent, "src"), "a.txt", "cargoship-test 1782 a, v2\n", time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
			require.NoError(t, err)
			assert.Equal(t, m1.DatasetID, m3.DatasetID, "the version stays in the dataset")
			assert.Equal(t, 2, m3.VersionOrdinal)
			if tc.full {
				assert.Equal(t, manifest.SyncTypeFull, m3.SyncType, "a version of two roots doesn't restore")
				assert.Empty(t, m3.PreviousManifestID)
				assert.Contains(t, res.ParentWarning, v1)
				assert.Contains(t, res.ParentWarning, m1.SourcePath, "the warning names the root the version records")
				assert.Contains(t, res.ParentWarning, "full version")
				assert.Equal(t, v1, m3.ReplacesManifestID, "#1890 review round 4: it records the version it replaced, "+
					"the writer's own, as its cache names it, or the dataset's only head")
				t.Log(res.ParentWarning)
			} else {
				assert.Equal(t, manifest.SyncTypeIncremental, m3.SyncType, "one root, so the cycle chains")
				assert.Equal(t, v1, m3.PreviousManifestID)
				assert.Empty(t, res.ParentWarning)
			}

			want := map[string]string{"a.txt": "cargoship-test 1782 a, v2\n", "sub/b.txt": files1782["sub/b.txt"]}
			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+p.prefix, "--dataset-id", m1.DatasetID,
				"--keep-last", "1", "--force", "--region", testRegion)
			assert.NoError(t, err, "a prune that keeps the newest version: %s", out)
			assert.Equal(t, want, restoredTree(t, e, p.prefix, m3.UploadID), "the newest version restores at the root")
		})
	}
}

// TestRunOneSync_AFullVersionInPlaceOfAnotherRootIsCheckedAgainstTheCount
// pins #1803's review round 2: the full version a changed cycle uploads in
// place of one built on a version of another root leaves out every file the
// scan doesn't find, with or without track_deletes, so it is checked against
// how many files this writer's cycles found, as any full version that
// continues the dataset is (#1639). A source that lost 3 of its 4 files,
// as a partial mount does, is refused; a version built on the old one would
// have kept them.
func TestRunOneSync_AFullVersionInPlaceOfAnotherRootIsCheckedAgainstTheCount(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	parent := uncleanRootTree(t)
	src := filepath.Join(parent, "src")
	for _, rel := range []string{"c.txt", "d.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), []byte("cargoship-test 1782 "+rel+"\n"), 0o600))
	}
	p := fleetCycleParams(t, e, "src", e.s3) // reads S3, and keeps the count beside its cache
	p.sourcePath = "./src"
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	m1.SourcePath = "./src" // as a writer before #1782 recorded it
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))

	p.sourcePath = src
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "nothing changed, and the cycle records the count, 4: %+v", res.Delta)

	for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		require.NoError(t, os.Remove(filepath.Join(src, filepath.FromSlash(rel))))
	}
	touchFile(t, src, "d.txt", "cargoship-test 1782 d, v2\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 3 of the 4 files this writer found")
	assert.True(t, capErr.Full)
	assert.Equal(t, 4, capErr.PreviousFiles)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no version is written")
}

// TestRunOneSync_AFullVersionInPlaceOfAnotherRootDoesntNeedIt pins #1803's
// review round 2: the full version a changed cycle uploads in place of one
// built on a version of another root holds every file, so it is written when
// that version is deleted while the cycle runs, which a version built on it
// is refused for (#1506).
func TestRunOneSync_AFullVersionInPlaceOfAnotherRootDoesntNeedIt(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	parent := uncleanRootTree(t)
	p := fleetCycleParams(t, e, "src", e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	p.sourcePath = "./src"
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	m1.SourcePath = "./src" // as a writer before #1782 recorded it
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))

	race := newParentRace(t, e, firstDataWrite(p.prefix, v1), parentChanges[0].act(t, e, p.prefix, v1))
	p.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) })
	p.sourcePath = filepath.Join(parent, "src")
	touchFile(t, p.sourcePath, "a.txt", "cargoship-test 1782 a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)
	require.NoError(t, err, "the full version doesn't build on the version deleted")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 1782 a, v2\n", "sub/b.txt": files1782["sub/b.txt"]},
		restoredTree(t, e, p.prefix, res.Result.UploadID))
}

// TestRunOneSync_AVersionOfDeletionsRecordsTheRootCleaned pins #1803's
// review round 2: a cycle that only deletes writes its manifest itself
// (writeDeletionOnlyVersion), and recorded the root as given, where a
// version the pipeline writes records it cleaned (#1782).
func TestRunOneSync_AVersionOfDeletionsRecordsTheRootCleaned(t *testing.T) {
	for _, root := range []string{"./src", "/./src"} {
		t.Run(root, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			parent := uncleanRootTree(t)
			p := fleetCycleParams(t, e, "src", e.s3)
			p.sourcePath, p.trackDeletes = root, true
			if root[0] == '/' {
				p.sourcePath = parent + root
			}
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.NoError(t, os.Remove(filepath.Join(parent, "src", "sub", "b.txt")))
			p.maxDeletePercent = 100
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
			require.NoError(t, err)
			require.Len(t, m.DeletedPaths, 1, "a version of only deletions")
			require.Empty(t, m.Files, "a version of only deletions")
			assert.Equal(t, filepath.ToSlash(filepath.Clean(p.sourcePath)), m.SourcePath, "the root is recorded cleaned")
		})
	}
}
