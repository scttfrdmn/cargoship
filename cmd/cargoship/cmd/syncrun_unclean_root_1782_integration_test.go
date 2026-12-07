//go:build integration

package cmd

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
