//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// incrementalJSON1818 runs `upload --incremental --prev-manifest` of src on
// version prevID under prefix, with --json, and returns the result it printed
// on stdout and what it said on stderr.
func (e *uploadEmulator) incrementalJSON1818(t *testing.T, src, prefix, prevID string) (uploadResult, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget",
		"--json", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, prevID)})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	var res uploadResult
	if err == nil {
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res), "stdout: %s", stdout.String())
	}
	return res, stderr.String(), err
}

// TestUpload_IncrementalLeavesANonRegularFileOut pins #1818 review round 3's
// I1. An incremental run whose only change was a link or a FIFO at a path the
// previous version records put it in the change set, which the scan skipped,
// and the #1239 check, which assumes a walk of the whole tree, failed it:
// "nothing to upload: 1 symbolic link skipped, and <src> holds no regular
// files", though a.txt is one. A scheduled run failed every time until the
// link went. The planner now leaves the entry out and names it: the previous
// version's copy stands. With nothing else changed, the run is "No changes"
// (exit 0); with other changes, they are stored. With and without a hash
// recorded for the file.
func TestUpload_IncrementalLeavesANonRegularFileOut(t *testing.T) {
	const aContent, bContent = "cargoship-test 1818 a\n", "cargoship-test 1818 b\n"
	mtime := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	link := func(t *testing.T, b string) {
		t.Helper()
		outside := filepath.Join(t.TempDir(), "outside.txt")
		require.NoError(t, os.WriteFile(outside, []byte(bContent), 0o600))
		require.NoError(t, os.Chtimes(outside, mtime, mtime))
		require.NoError(t, os.Remove(b))
		require.NoError(t, os.Symlink(outside, b))
	}
	fifo := func(t *testing.T, b string) {
		t.Helper()
		require.NoError(t, os.Remove(b))
		require.NoError(t, unix.Mkfifo(b, 0o600))
		require.NoError(t, os.Chtimes(b, mtime, mtime))
	}
	type swap struct {
		name, kind string
		do         func(*testing.T, string)
		symlinks   int64
		special    int64
	}
	swaps := []swap{
		{"a link", "a symbolic link", link, 1, 0},
		{"a FIFO", "not a regular file (p---------)", fifo, 0, 1},
	}
	n := 0
	for _, sw := range swaps {
		for _, hashed := range []bool{false, true} {
			for _, alsoA := range []bool{false, true} {
				n++
				name := sw.name + map[bool]string{false: ", no hash recorded", true: ", a hash recorded"}[hashed] +
					map[bool]string{false: ", and nothing else changed", true: ", and a.txt changed"}[alsoA]
				t.Run(name, func(t *testing.T) {
					e := newUploadEmulator(t)
					prefix := "not-regular-" + string(rune('a'+n))
					src := t.TempDir()
					a, b := filepath.Join(src, "a.txt"), filepath.Join(src, "b.txt")
					require.NoError(t, os.WriteFile(a, []byte(aContent), 0o600))
					require.NoError(t, os.WriteFile(b, []byte(bContent), 0o600))
					require.NoError(t, os.Chtimes(b, mtime, mtime))
					var v1Args []string
					if !hashed {
						v1Args = append(v1Args, "--no-file-checksums")
					}
					_, err := e.upload(t, src, prefix, v1Args...)
					require.NoError(t, err)
					v1 := uploadIDFromKeys(t, prefix, e.keys(t, prefix))

					sw.do(t, b)
					if alsoA {
						require.NoError(t, os.WriteFile(a, []byte(aContent+"changed\n"), 0o600))
					}
					res, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
					require.NoError(t, err, "stderr: %s", stderr)
					assert.Contains(t, stderr, "\""+b+"\" is now "+sw.kind+": not stored; the previous version's copy stands")
					assert.NotContains(t, stderr, "nothing to upload")
					assert.Equal(t, sw.symlinks, res.Skipped.Symlinks, "the JSON result counts it as skipped")
					assert.Equal(t, sw.special, res.Skipped.Special)

					if !alsoA {
						assert.True(t, res.Unchanged, "no changes: no version is written")
						assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, prefix), prefix))
						return
					}
					assert.False(t, res.Unchanged)
					v2 := e.newUploadID(t, prefix, v1)
					m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
					require.NoError(t, err)
					require.Len(t, m.Files, 1, "v2 stores the changed a.txt only")
					assert.Equal(t, "a.txt", filepath.Base(m.Files[0].Path))
					// The dataset's b.txt is still v1's.
					eff, err := manifest.ResolveEffective(context.Background(), m, func(ctx context.Context, id string) (*manifest.Manifest, error) {
						return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
					})
					require.NoError(t, err)
					var bs []manifest.FileEntry
					for _, f := range eff.Files {
						if filepath.Base(f.Path) == "b.txt" {
							bs = append(bs, f)
						}
					}
					require.Len(t, bs, 1, "the previous version's b.txt stands")
					assert.Equal(t, int64(len(bContent)), bs[0].Size)
				})
			}
		}
	}
}

// TestUpload_IncrementalWithOnlyANewLinkIsNoChanges pins the rest of #1818
// review round 3's I1: a new link, at a path no version records, was in the
// change set too, so a run whose only change it was failed "nothing to
// upload". Without that refusal, which now applies to a full walk only, it
// would write a version of no files on every run. The planner leaves it out
// and says so, as the scan of a full upload skips it.
func TestUpload_IncrementalWithOnlyANewLinkIsNoChanges(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "new-link-only"
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1818 new link a\n"), 0o600))
	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("cargoship-test 1818 outside\n"), 0o600))
	c := filepath.Join(src, "c.lnk")
	require.NoError(t, os.Symlink(outside, c))
	res, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
	require.NoError(t, err, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Skipping \""+c+"\": symbolic link (not followed)")
	assert.NotContains(t, stderr, "nothing to upload")
	assert.True(t, res.Unchanged)
	assert.Equal(t, int64(1), res.Skipped.Symlinks)
	assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, prefix), prefix), "no version of no files")
}
