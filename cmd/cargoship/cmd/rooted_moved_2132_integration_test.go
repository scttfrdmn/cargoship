//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestBuildOn_AMovedOrRelocatedRootedVersion pins M1 of the #2139 review of
// 7f3f385a. A version that records the prefix "/x" with nothing under
// /x/uploads/<id>/ was moved to the current layout (`aws s3 mv --recursive
// s3://b//x/ s3://b/x/`), or is a copy read from another prefix, y. Before
// #2132, `upload --incremental` built on both, and sync built on a direct one
// and stored a full version for a chunked one (#1012); the version each
// stored restores every file. 7f3f385a refused all of them, on the prefix
// alone.
//
// The copies are chunked. A version built on a direct copy read from y
// doesn't restore on main either: its merged view resolves the copy's file
// keys, /x/uploads/<id>/files/…, under y, at y/x/uploads/<id>/files/….
func TestBuildOn_AMovedOrRelocatedRootedVersion(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		sync, relocated, chunked bool
	}{
		{name: "sync on a moved direct version", sync: true},
		{name: "sync on a moved chunked version", sync: true, chunked: true},
		{name: "sync on a relocated chunked copy", sync: true, relocated: true, chunked: true},
		{name: "upload --incremental on a moved direct version"},
		{name: "upload --incremental on a moved chunked version", chunked: true},
		{name: "upload --incremental on a relocated chunked copy", relocated: true, chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"old.txt": "cargoship-test 2132 old\n"}
			src := writeSourceTree(t, want)
			if tc.sync {
				var args []string
				if tc.chunked {
					args = []string{"--shard-count", "4"} // a flag that shapes chunks packs it
				}
				require.NoError(t, runSyncCmd(t, e, src, "x", args...))
			} else {
				_, err := e.upload(t, src, "x", "--direct-upload="+strconv.FormatBool(!tc.chunked))
				require.NoError(t, err)
			}
			v1 := e.newUploadID(t, "x")
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x", v1)
			require.NoError(t, err)
			require.Equal(t, tc.chunked, len(m1.Chunks) > 0, "the test needs a chunked version 1: %v", tc.chunked)
			at := "x"
			if tc.relocated {
				e.rootUpload(t, "x", v1)
				e.copyUpload(t, "x", "y", v1)
				at = "y"
			} else {
				e.unrootUpload(t, "x", v1)
			}
			want["new.txt"] = "cargoship-test 2132 new\n"
			touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

			known := uploadIDs(e.keys(t, at), at)
			var out string
			if tc.sync {
				out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+at, "--region", testRegion)
			} else {
				out, err = e.upload(t, src, at, "--incremental", "--prev-manifest", e.prevManifestFile(t, at, v1))
			}
			require.NoError(t, err, "it is stored as before #2132:\n%s", out)
			v2 := e.newUploadID(t, at, known...)
			m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, at, v2)
			require.NoError(t, err)
			parent := v1
			if tc.sync && tc.chunked {
				// #1012: sync takes a chunked version that records "/x" for
				// one a sync before #1012 stored, at "//" keys, and stores a
				// full version of the dataset instead, as main does.
				parent = ""
				assert.Contains(t, out, "uploads a full version")
			}
			assert.Equal(t, parent, m2.PreviousManifestID, "the version it builds on:\n%s", out)

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+at+"/uploads/"+v2, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "restore of the version built on it:\n%s", out)
			for name, body := range want {
				got, err := os.ReadFile(findRestored(t, dest, name))
				require.NoError(t, err)
				assert.Equal(t, body, string(got), name)
			}
		})
	}
}

// TestDelete_AMovedOrRelocatedRootedUpload pins M1 of the #2139 review of
// 7f3f385a for delete. An upload that records the prefix "/x", moved to the
// current layout, is deleted whole; a copy of one read from y is deleted with
// --allow-relocated, and the original is left as it was. Both were deleted so
// before #2132; 7f3f385a refused both, on the prefix alone.
func TestDelete_AMovedOrRelocatedRootedUpload(t *testing.T) {
	for _, tc := range []struct {
		name      string
		relocated bool
		args      []string
	}{
		{name: "moved, chunked", args: []string{"--direct-upload=false"}},
		{name: "moved, direct", args: []string{"--direct-upload=true"}},
		{name: "relocated copy, chunked", relocated: true, args: []string{"--direct-upload=false"}},
		{name: "relocated copy, direct", relocated: true, args: []string{"--direct-upload=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2132 a\n", "b.txt": "cargoship-test 2132 b\n"})
			_, err := e.upload(t, src, "x", tc.args...)
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			at := "x"
			args := []string{"--region", testRegion, "--yes"}
			var original []string
			if tc.relocated {
				e.rootUpload(t, "x", id)
				e.copyUpload(t, "x", "y", id)
				at = "y"
				args = append(args, "--allow-relocated")
				original = e.bucketState(t, "x")
			} else {
				e.unrootUpload(t, "x", id)
			}

			out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/" + at + "/uploads/" + id}, args...)...)
			require.NoError(t, err, "it is deleted, as before #2132:\n%s", out)
			assert.Empty(t, e.keys(t, at+"/uploads/"+id), "every object of it is deleted")
			assert.NotContains(t, out, "Already gone", "each object it names is where a read finds it")
			if tc.relocated {
				assert.Equal(t, original, e.bucketState(t, "x"), "the original is left as it was")
			} else {
				assert.Empty(t, e.keys(t, "/x/uploads/"+id))
			}
		})
	}
}

// TestPrune_AVersionThatRecordsARootedPrefix pins M2 of the #2139 review of
// 7f3f385a. Since b0aef003, prune resolved the keys of a version that
// records the prefix "/x" under /x/uploads/<id>/ only, and its kept
// versions' under x/uploads/<id>/. For such a version moved to the current
// layout, it planned to delete the objects of the files the kept version
// still holds, at keys where none is, deleted only the manifest, exited 0,
// and left the object of the file only it held billed. A moved version is
// pruned as before #2132 now, and one held rooted, with its objects under
// /x/uploads/<id>/, refuses the prune before anything is deleted (#2141).
func TestPrune_AVersionThatRecordsARootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved bool
	}{
		{name: "moved", moved: true},
		{name: "held rooted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"keep1.txt": "cargoship-test 2132 keep1\n",
				"keep2.txt": "cargoship-test 2132 keep2\n", "old.txt": "cargoship-test 2132 old\n"})
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			v1 := e.newUploadID(t, prefix)
			var old string
			for _, k := range e.dataObjectsOf(t, prefix, v1) {
				if strings.HasSuffix(k, "/old.txt") {
					old = k
				}
			}
			require.NotEmpty(t, old, "the test needs a direct version 1, with an object of old.txt")
			require.NoError(t, os.Remove(filepath.Join(src, "old.txt")))
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			v2 := e.newUploadID(t, prefix, v1)
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			id, err := manifest.DatasetIDOf(ctx, m1, nil)
			require.NoError(t, err)
			if tc.moved {
				e.unrootUpload(t, prefix, v1)
			} else {
				e.rootUpload(t, prefix, v1)
			}
			before := e.bucketState(t, prefix)

			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", id,
				"--keep-last", "1", "--force", "--region", testRegion)
			if !tc.moved {
				require.Error(t, err, "a prune of a version held rooted:\n%s", out)
				t.Log(err)
				assert.Contains(t, err.Error(), "refusing to prune dataset "+id)
				assert.Contains(t, err.Error(), "version "+v1+" ")
				assert.Contains(t, err.Error(), `records the prefix "/x"`)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+v1+"/")
				assert.Contains(t, err.Error(), "#2141")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.Equal(t, before, e.bucketState(t, prefix), "nothing was deleted")
				return
			}
			require.NoError(t, err, out)
			assert.Contains(t, out, "Delete: 1 data object(s)", "the object of old.txt, which only version 1 holds")
			assert.NotContains(t, e.bucketState(t, prefix), old, "old.txt's object is deleted with the version")
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "restore of the kept version:\n%s", out)
			for _, name := range []string{"keep1.txt", "keep2.txt"} {
				got, err := os.ReadFile(findRestored(t, dest, name))
				require.NoError(t, err)
				assert.Equal(t, "cargoship-test 2132 "+strings.TrimSuffix(name, ".txt")+"\n", string(got))
			}
		})
	}
}

// TestCheckCachedParent_ARootedEntryIsRefused pins L2 of the #2139 review of
// 7f3f385a. A cycle on its manifest cache didn't judge the entry as a cycle
// that reads S3 judges the chain. An entry records the writer's own prefix,
// so it is never rooted; one that were, and that the role can't list the
// rooted root of, is refused, naming #2141.
func TestCheckCachedParent_ARootedEntryIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2132 old\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	id := res.Result.UploadID
	cached, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, id)
	require.NoError(t, err)
	cached.Prefix = "/" + p.prefix
	p.s3Client = fleetRoleS3(e.s3, p.prefix, nil) // write-only: it lists its own prefix only

	_, err = checkCachedParent(ctx, p, cached, manifestcache.Recorded{}, nil)
	require.Error(t, err, "a cycle must not build on an entry that is held rooted")
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to back up on top of the previous version")
	assert.Contains(t, err.Error(), "upload "+id+",")
	assert.Contains(t, err.Error(), `records the prefix "/writers/w1"`)
	assert.Contains(t, err.Error(), "AccessDenied", "it names the listing that failed")
	assert.Contains(t, err.Error(), "#2141")
}
