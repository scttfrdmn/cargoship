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
// The copies are chunked, and the original is deleted once copied, so a
// version built on the copy can read only the copy. A version built on a
// direct copy read from y doesn't restore on main either: its merged view
// resolves the copy's file keys, /x/uploads/<id>/files/…, under y, at
// y/x/uploads/<id>/files/… (#2151).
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
				// #2139 review of 374d890b: the original is gone, so the
				// version built on the copy can read only the copy's objects.
				e.deleteKeys(t, e.bucketState(t, "x")...)
				require.Empty(t, e.bucketState(t, "x"))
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
				// #2139 review: and says where its chunks are.
				assert.Contains(t, out, "a restore reads its chunks under s3://"+e.bucket+"/"+at+"/uploads/"+v1+
					"/, with its manifest")
				assert.NotContains(t, out, `"//" keys`)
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

// TestRestore_AMovedVersionOnAHeldRootedOne pins M1 of the #2139 review of
// 413e2134. Version 2 records the prefix "/x" with nothing under
// /x/uploads/<v2>/, and is built on version 1, which is held rooted. That is
// splitUpload's layout with no object of the newest version rooted, which a
// v0.44.0–v0.51.1 resume leaves when the stopped run stored nothing under
// the rooted root, and a partial `aws s3 mv` of the newest version's root
// gives. Every read marks a version it finds moved (markMoved), and the
// merged view took version 2's mark, so it was read unrooted, with no
// twins: version 1's keys resolved under x/uploads/<v1>/, where they
// aren't, and restore and `verify --deep` failed. 374d890b read the view
// rooted, with twins, and restored it. Main fails too.
func TestRestore_AMovedVersionOnAHeldRootedOne(t *testing.T) {
	for _, mode := range []string{"chunked", "direct"} {
		t.Run(mode, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			want := map[string]string{"old.txt": "cargoship-test 2132 old\n"}
			src := writeSourceTree(t, want)
			args := []string{"--direct-upload=" + strconv.FormatBool(mode == "direct")}
			_, err := e.upload(t, src, "x", args...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			prev := e.prevManifestFile(t, "x", v1)
			want["new.txt"] = "cargoship-test 2132 new\n"
			touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))
			out, err := e.upload(t, src, "x", append(args, "--incremental", "--prev-manifest", prev)...)
			require.NoError(t, err, out)
			v2 := e.newUploadID(t, "x", v1)
			e.rootUpload(t, "x", v1)   // version 1 held rooted
			e.unrootUpload(t, "x", v2) // version 2 records "/x", nothing under /x/uploads/<v2>/

			u := "s3://" + e.bucket + "/x/uploads/" + v2
			out, err = runOut(t, NewVerifyCmd(), u, "--region", testRegion, "--deep")
			assert.NoError(t, err, "verify --deep:\n%s", out)
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), u, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "restore:\n%s", out)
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
//
// #2139 review of 374d890b, prune nit: the refusal names every version held
// rooted, the one --keep-last keeps too, and the way forward, #2141.
func TestPrune_AVersionThatRecordsARootedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved bool
		both  bool // version 2, the one kept, is held rooted too
	}{
		{name: "moved", moved: true},
		{name: "held rooted"},
		{name: "both versions held rooted", both: true},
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
			if tc.both {
				// An object of version 2's own, for rootUpload to move.
				touchFile(t, src, "keep2.txt", "cargoship-test 2132 keep2, v2\n", time.Now().Add(-time.Hour))
			}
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
			if tc.both {
				e.rootUpload(t, prefix, v2)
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
				if tc.both {
					assert.Contains(t, err.Error(), "version "+v2+" ", "it names the kept version too")
					assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+v2+"/")
				}
				assert.Contains(t, err.Error(), "whichever versions --keep-last keeps")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				// #2594: the ways that work, not a wait for #2141.
				assert.Contains(t, err.Error(), "cargoship delete s3://"+e.bucket+"/x/uploads/<id> --dry-run",
					"it names the way forward")
				assert.NotContains(t, err.Error(), "issues/2141")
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

// TestCheckCachedParent_AHeldRootedEntryGetsAFullVersion: a cycle on its
// manifest cache whose entry is held rooted, with its objects under
// /writers/w1/uploads/<id>/, uploads a full version of the dataset. Before
// #2132 the check of the entry's data (#1638) found them missing under
// writers/w1/uploads/<id>/, and the cycle did the same. ae63307b refused it.
// Only an entry whose rooted root can't be listed is refused
// (TestCheckCachedParent_ARootedEntryIsRefused): one moved to the current
// layout was built on before #2132.
func TestCheckCachedParent_AHeldRootedEntryGetsAFullVersion(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "chunked"}[chunked], func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2132 old\n"})
			p := fleetCycleParams(t, e, src, e.s3)
			if chunked {
				p.chunkFlags = []string{"shard-count"} // a chunk-only flag packs the cycle into chunks (#1647)
			}
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			id := res.Result.UploadID
			e.rootUpload(t, p.prefix, id)
			cached, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, id)
			require.NoError(t, err)
			require.Equal(t, "/"+p.prefix, cached.Prefix)
			require.Equal(t, chunked, len(cached.Chunks) > 0)

			cp, err := checkCachedParent(ctx, p, cached, manifestcache.Recorded{}, nil)
			require.NoError(t, err, "the cycle uploads a full version, as before #2132")
			t.Log(cp.warning)
			assert.True(t, cp.gone, "the cycle doesn't build on it")
			assert.Nil(t, cp.parent)
			assert.Contains(t, cp.warning, "as a full version of the dataset instead of chaining to it")
		})
	}
}

// TestCheckCachedParent_ARootedEntryGetsAFullVersion pins L2 of the #2139
// review of 7f3f385a, as #2141's option (c) settles it. A cycle on its
// manifest cache didn't judge the entry as a cycle that reads S3 judges the
// chain. An entry records the writer's own prefix, so it is never rooted;
// one that were, and that the role can't list the rooted root of, was
// refused, naming #2141. A version built on it might not restore, so the
// cycle uploads a full version instead, and says why.
func TestCheckCachedParent_ARootedEntryGetsAFullVersion(t *testing.T) {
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

	cp, err := checkCachedParent(ctx, p, cached, manifestcache.Recorded{}, nil)
	require.NoError(t, err, "the cycle uploads a full version")
	t.Log(cp.warning)
	assert.True(t, cp.gone, "the cycle doesn't build on it")
	assert.Nil(t, cp.parent)
	assert.Contains(t, cp.warning, "upload "+id+",")
	assert.Contains(t, cp.warning, `records the prefix "/writers/w1"`)
	assert.Contains(t, cp.warning, "AccessDenied", "it names the listing that failed")
	assert.Contains(t, cp.warning, "#2141")
	assert.Contains(t, cp.warning, "as a full version of the dataset instead of chaining to it")
	assert.Contains(t, cp.warning, "later versions build on it")
}

// TestSync_AHeldRootedChunkedVersionGetsAFullVersion pins #1012's full
// version ahead of the rooted refusal (#2132). A chunked version whose
// manifest records the prefix "/x" is one a sync doesn't build on
// (manifest.HasUnreachableLegacyChunks): it stores a full version of the
// dataset instead, which builds on nothing and restores every file. Before
// #2132 it did so whether or not the version was held rooted
// (manifest.HeldRooted), and it still does. The rooted refusal is only for a
// chain a sync would build on. ae63307b refused this one.
func TestSync_AHeldRootedChunkedVersionGetsAFullVersion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		older bool // the held-rooted version is the one before the version synced on
		split bool // splitUpload: some of its chunks under /x/uploads/<id>/, the others under x/uploads/<id>/
	}{
		{name: "a held-rooted chunked version"},
		{name: "a version built on a held-rooted chunked one", older: true},
		{name: "a chunked version with some chunks under /x/", split: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			want := map[string]string{"old.txt": "cargoship-test 2132 old\n"}
			src := writeSourceTree(t, want)
			if tc.split {
				src = interruptedSource(t) // over several shards: several chunks
				touchFile(t, src, "old.txt", want["old.txt"], time.Now().Add(-2*time.Hour))
			}
			require.NoError(t, runSyncCmd(t, e, src, "x", "--shard-count", "4")) // a flag that shapes chunks packs it
			v1 := e.newUploadID(t, "x")
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x", v1)
			require.NoError(t, err)
			require.NotEmpty(t, m1.Chunks, "the test needs a chunked version 1")
			if tc.older {
				want["mid.txt"] = "cargoship-test 2132 mid\n"
				touchFile(t, src, "mid.txt", want["mid.txt"], time.Now().Add(-90*time.Minute))
				known := uploadIDs(e.keys(t, "x"), "x")
				require.NoError(t, runSyncCmd(t, e, src, "x"))
				m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x", e.newUploadID(t, "x", known...))
				require.NoError(t, err)
				require.Equal(t, v1, m2.PreviousManifestID, "version 2 builds on version 1")
			}
			if tc.split {
				e.splitUpload(t, "x", v1)
			} else {
				e.rootUpload(t, "x", v1)
			}
			want["new.txt"] = "cargoship-test 2132 new\n"
			touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

			known := uploadIDs(e.keys(t, "x"), "x")
			out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/x", "--region", testRegion)
			require.NoError(t, err, "it stores a full version, as before #2132:\n%s", out)
			assert.Contains(t, out, "uploads a full version")
			// #2139 review: and says where its chunks are, not at "//" keys.
			assert.Contains(t, out, "objects of it are under s3://"+e.bucket+"//x/uploads/"+v1+"/, where a restore "+
				"reads its chunks")
			assert.NotContains(t, out, `"//" keys`)
			full := e.newUploadID(t, "x", known...)
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x", full)
			require.NoError(t, err)
			assert.Empty(t, m.PreviousManifestID, "a full version builds on nothing:\n%s", out)
			assert.Equal(t, manifest.SyncTypeFull, m.SyncType)

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/x/uploads/"+full, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "restore of the full version:\n%s", out)
			for name, body := range want {
				got, err := os.ReadFile(findRestored(t, dest, name))
				require.NoError(t, err)
				assert.Equal(t, body, string(got), name)
			}
		})
	}
}

// TestRunOneSync_AHeldRootedChunkedVersionGetsAFullVersion is
// TestSync_AHeldRootedChunkedVersionGetsAFullVersion for a ghostship cycle,
// which reads the version it builds on from S3 as sync does: it stores a full
// version that continues the dataset (#1642), and restores every file.
func TestRunOneSync_AHeldRootedChunkedVersionGetsAFullVersion(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"old.txt": "cargoship-test 2132 old\n"}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, e.s3)
	p.chunkFlags = []string{"shard-count"} // a chunk-only flag packs the cycle into chunks (#1647)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.NotEmpty(t, m1.Chunks, "the test needs a chunked version 1")
	dataset := m1.DatasetID
	if dataset == "" {
		dataset = v1
	}
	e.rootUpload(t, p.prefix, v1)
	want["new.txt"] = "cargoship-test 2132 new\n"
	touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "it stores a full version, as before #2132")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	assert.Empty(t, m.PreviousManifestID, "a full version builds on nothing")
	assert.Equal(t, dataset, m.DatasetID, "it continues the dataset (#1642)")

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+res.Result.UploadID, dest,
		"--region", testRegion, "--all")
	require.NoError(t, err, "restore of the full version:\n%s", out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dest, name))
		require.NoError(t, err)
		assert.Equal(t, body, string(got), name)
	}
}

// TestUpload_IncrementalOnAMovedParentWithLostDataIsRefused pins H1 of the
// #2139 review of 374d890b. A version that records the prefix "/x", moved to
// the current layout, is built on as before #2132 (M1), so it is checked for
// lost data as before too (#1746). The check judges the manifest the
// destination holds, read afresh, and nothing marked that read moved. Its
// keys resolved under /x/uploads/<id>/, the check, which looks only under the
// version's own root, skipped every one, and the upload exited 0 with a
// version that didn't restore. 308b5daf refuses it.
func TestUpload_IncrementalOnAMovedParentWithLostDataIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string   // --direct-upload's value
		only []string // the data objects dropped; none drops them all
		what string
	}{
		{name: "one of a direct version's files gone", mode: "true", only: []string{"/files/b.txt"},
			what: "missing 1 of the 2 data objects"},
		{name: "a chunked version's chunk gone", mode: "false", what: "data objects its manifest names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2132 a\n", "b.txt": "cargoship-test 2132 b\n"})
			args := []string{"--direct-upload=" + tc.mode}
			_, err := e.upload(t, src, "x", args...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			e.unrootUpload(t, "x", v1)
			prev := e.prevManifestFile(t, "x", v1)
			t.Logf("dropped %v", dropUploadData(t, e, "x", v1, tc.only...))
			touchFile(t, src, "new.txt", "cargoship-test 2132 new\n", time.Now().Add(-time.Hour))

			out, err := e.upload(t, src, "x", append(args, "--incremental", "--prev-manifest", prev)...)
			require.Error(t, err, "an upload must not build on a version whose data is gone:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "upload "+v1+", the version this upload builds on (--prev-manifest), is missing")
			assert.Contains(t, err.Error(), tc.what, "it says what is missing")
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, "x"), "x"), "nothing is uploaded or recorded on it")
		})
	}
}
