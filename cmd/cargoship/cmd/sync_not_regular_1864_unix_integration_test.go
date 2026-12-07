//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkNote1864 is the line a run prints about a tracked b.txt that is now a
// symbolic link, as `upload --incremental` words it (#1818), past the path.
const linkNote1864 = `b.txt" is now a symbolic link: not stored; the previous version's copy stands`

// syncStreams1864 runs `cargoship sync src s3://bucket/prefix args...` and
// returns what it wrote to the process's stderr, where sync names what its
// scan skipped, with its own stderr.
func syncStreams1864(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) (stderr string, err error) {
	t.Helper()
	var out bytes.Buffer
	stderr = captureStderr(t, func() {
		c := NewSyncCmd()
		c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}, args...))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		err = c.Execute()
	})
	return stderr + out.String(), err
}

// linkInPlace1864 replaces the file rel under src with a symbolic link to
// a.txt.
func linkInPlace1864(t *testing.T, src, rel string) {
	t.Helper()
	p := filepath.Join(src, rel)
	require.NoError(t, os.Remove(p))
	require.NoError(t, os.Symlink("a.txt", p))
}

// TestSync_ATrackedFileThatIsNowALink pins #1864. A file the previous
// version records that is replaced by a symbolic link (or a FIFO, a device)
// isn't stored, as an upload never follows a link. `upload --incremental`
// keeps it out of the change set and lets the previous version's copy stand,
// with a warning (#1818). `sync --track-deletes` recorded the path deleted in
// a version of its own, so the dataset no longer restored it, and a later
// prune deleted its data; an additive sync kept the copy, saying only
// "Skipping …". Both now keep the copy and print upload's warning: with
// nothing else changed the run is "No changes", and a run with other changes
// records no deletion at the path.
func TestSync_ATrackedFileThatIsNowALink(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name, prefix string
		args         []string
	}{
		{"--track-deletes", "link-1864-tracked", []string{"--track-deletes"}},
		{"additive", "link-1864-additive", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1864 a\n", "b.txt": "cargoship-test 1864 b\n"})
			stderr, err := syncStreams1864(t, e, src, tc.prefix, tc.args...)
			require.NoError(t, err, stderr)
			require.Len(t, deletionTestVersions(t, e, tc.prefix), 1)

			linkInPlace1864(t, src, "b.txt")
			stderr, err = syncStreams1864(t, e, src, tc.prefix, tc.args...)
			require.NoError(t, err, stderr)
			assert.Contains(t, stderr, linkNote1864)
			assert.NotContains(t, stderr, `Skipping "`, "the link is named once, by upload's warning")
			vs := deletionTestVersions(t, e, tc.prefix)
			require.Len(t, vs, 1, "a link in place of a tracked file is no change: no version records it deleted")

			touchFile(t, src, "a.txt", "cargoship-test 1864 a, v2\n", time.Now().Add(-time.Hour))
			stderr, err = syncStreams1864(t, e, src, tc.prefix, tc.args...)
			require.NoError(t, err, stderr)
			assert.Contains(t, stderr, linkNote1864, "a run with other changes still says so")
			vs = deletionTestVersions(t, e, tc.prefix)
			require.Len(t, vs, 2)
			assert.Empty(t, vs[1].DeletedPaths, "no deletion recorded at the link's path")
			assert.Equal(t, []string{"a.txt", "b.txt"}, effectivePaths(t, e, tc.prefix, vs[1]),
				"the latest version still restores b.txt, from the version before")
		})
	}
}

// TestRunOneSync_ATrackedFileThatIsNowALink is #1864 for a ghostship cycle
// with track_deletes, whether it reads its versions from S3 or diffs against
// its manifest cache. It recorded the path deleted. It keeps the copy now, and
// the heartbeat warning names the path, since the agent prints no warnings of
// its own.
func TestRunOneSync_ATrackedFileThatIsNowALink(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, source string
		client       func(*uploadEmulator) *s3.Client
	}{
		{"a cycle that reads S3", deltaSourceS3, func(e *uploadEmulator) *s3.Client { return e.s3 }},
		{"a cycle on its manifest cache", deltaSourceCache,
			func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1864 a\n", "b.txt": "cargoship-test 1864 b\n"})
			p := fleetCycleParams(t, e, src, tc.client(e))
			p.trackDeletes = true
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)

			linkInPlace1864(t, src, "b.txt")
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, tc.source, res.DeltaSource)
			assert.True(t, res.NoChanges, "a link in place of a tracked file is no change")
			assert.Empty(t, res.Delta.Deleted)
			assert.Contains(t, res.ParentWarning, `b.txt"`, "the heartbeat names the path")
			assert.Contains(t, res.ParentWarning, "the previous version's stored copies stand")
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1)

			touchFile(t, src, "a.txt", "cargoship-test 1864 a, v2\n", time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.NotNil(t, res.Result)
			vs := deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, 2)
			assert.Empty(t, vs[1].DeletedPaths, "no deletion recorded at the link's path")
			assert.Equal(t, []string{"a.txt", "b.txt"}, effectivePaths(t, e, p.prefix, vs[1]))
			assert.Contains(t, res.ParentWarning, `b.txt"`)
		})
	}
}

// dirInPlace1864 moves the directory rel under src out of the tree, and puts
// a symbolic link to it in its place.
func dirInPlace1864(t *testing.T, src, rel string) {
	t.Helper()
	moved := filepath.Join(t.TempDir(), "moved")
	require.NoError(t, os.Rename(filepath.Join(src, rel), moved))
	require.NoError(t, os.Symlink(moved, filepath.Join(src, rel)))
}

// TestSync_ATrackedDirectoryThatIsNowALink pins the #1864 review's I1. A
// directory the previous version holds files under that is replaced by a
// symbolic link (or, on Windows, a junction) isn't walked, so with
// --track-deletes sync recorded every file under it deleted, and the latest
// version no longer restored them: the scan records only the directory's
// path, and the delta matched the files' own. Their copies stand now, and the
// warning names the directory once, with how many files are under it.
func TestSync_ATrackedDirectoryThatIsNowALink(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "dir-link-1864"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1864 a\n", "z.txt": "cargoship-test 1864 z\n",
		"d/x.txt": "cargoship-test 1864 x\n", "d/y.txt": "cargoship-test 1864 y\n"})
	stderr, err := syncStreams1864(t, e, src, prefix, "--track-deletes")
	require.NoError(t, err, stderr)

	dirInPlace1864(t, src, "d")
	touchFile(t, src, "a.txt", "cargoship-test 1864 a, v2\n", time.Now().Add(-time.Hour))
	stderr, err = syncStreams1864(t, e, src, prefix, "--track-deletes")
	require.NoError(t, err, stderr)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	assert.Empty(t, vs[1].DeletedPaths, "nothing under the link is recorded deleted")
	assert.Equal(t, []string{"a.txt", "d/x.txt", "d/y.txt", "z.txt"}, syncedPaths(t, e, prefix, vs[1]),
		"the latest version still restores the files under d")
	assert.Equal(t, 1, strings.Count(stderr, `d" is now a symbolic link: nothing under it is stored; the previous `+
		`version's copies of the 2 files under it stand`), "the directory is named once: %s", stderr)
	assert.NotContains(t, stderr, "x.txt", "not once per file")
}

// TestRunOneSync_ATrackedDirectoryThatIsNowALink is the review's I1 for a
// ghostship cycle with track_deletes, whether it reads its versions from S3
// or diffs against its manifest cache. It recorded every file under the
// directory deleted, and its heartbeat warning was empty. It names the
// directory once now, with its files.
func TestRunOneSync_ATrackedDirectoryThatIsNowALink(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, source string
		client       func(*uploadEmulator) *s3.Client
	}{
		{"a cycle that reads S3", deltaSourceS3, func(e *uploadEmulator) *s3.Client { return e.s3 }},
		{"a cycle on its manifest cache", deltaSourceCache,
			func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1864 a\n",
				"z.txt": "cargoship-test 1864 z\n", "d/x.txt": "cargoship-test 1864 x\n", "d/y.txt": "cargoship-test 1864 y\n"})
			p := fleetCycleParams(t, e, src, tc.client(e))
			p.trackDeletes = true
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)

			dirInPlace1864(t, src, "d")
			touchFile(t, src, "a.txt", "cargoship-test 1864 a, v2\n", time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, tc.source, res.DeltaSource)
			require.NotNil(t, res.Result)
			assert.Empty(t, res.Delta.Deleted)
			vs := deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, 2)
			assert.Empty(t, vs[1].DeletedPaths)
			assert.Equal(t, []string{"a.txt", "d/x.txt", "d/y.txt", "z.txt"}, syncedPaths(t, e, p.prefix, vs[1]))
			assert.Contains(t, res.ParentWarning, `d" (2 files)`, "the heartbeat names the directory, with its files")
			assert.NotContains(t, res.ParentWarning, "x.txt")
		})
	}
}
