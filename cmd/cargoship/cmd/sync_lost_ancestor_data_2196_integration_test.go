//go:build integration

package cmd

import (
	"context"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// lostAncestorMode is a transfer mode the #2196 tests store their versions
// in: direct objects for small files, chunks for files too large to go
// direct.
type lostAncestorMode struct {
	name string
	body func(t *testing.T, name string) string
}

var lostAncestorModes = []lostAncestorMode{
	{"direct", func(_ *testing.T, name string) string { return "cargoship-test " + name + "\n" }},
	{"chunked", func(t *testing.T, _ string) string { return randomText(t, 5<<20+1<<19) }},
}

// dropAncestorObject deletes the data object that v1, the first version
// under prefix, stores b.dat in, keeping v1's manifest, as a `cargoship
// delete --allow-dependents` interrupted between its data and its manifest
// leaves it, or a lifecycle rule (#2196). It returns that object's key, and
// checks that v1 stored it in the mode the test asked for.
func dropAncestorObject(t *testing.T, e *uploadEmulator, prefix, v1 string, direct bool) string {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	require.Equal(t, direct, m.IsDirectUpload(), "v1 is stored as the test asks")
	at := manifest.NewObjectKeys(m, prefix)
	var key string
	for _, f := range m.Files {
		if path.Base(filepath.ToSlash(f.Path)) == "b.dat" {
			key = at.Key(f.S3Key)
		}
	}
	require.NotEmpty(t, key, "v1 stores b.dat")
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return key
}

// TestSync_AncestorWithLostDataIsRefused pins #2196. checkData (#1638)
// judged only the data objects the version a sync builds on stores under its
// own uploads/<id>/, so with v1's b.dat gone and its manifest kept, a sync
// on v2 reported no changes and exited 0, and a sync with a change recorded
// b.dat as unchanged, at the object that is gone: a restore of HEAD failed
// with a 404. The sync now lists the roots of the versions before it, as
// `upload --incremental` does (#1805), and refuses, naming the object, the
// file and the way to a full version.
func TestSync_AncestorWithLostDataIsRefused(t *testing.T) {
	for _, mode := range lostAncestorModes {
		t.Run(mode.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "lost-ancestor-data-2196"
			want := map[string]string{"a.dat": mode.body(t, "a"), "b.dat": mode.body(t, "b")}
			src := writeSourceTree(t, want)
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			v1 := ids[0]
			want["a.dat"] = mode.body(t, "a, version two")
			touchFile(t, src, "a.dat", want["a.dat"], time.Now().Add(-2*time.Hour))
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			v2 := vs[1].UploadID
			require.Equal(t, v1, vs[1].PreviousManifestID)
			key := dropAncestorObject(t, e, prefix, v1, mode.name == "direct")

			url := "s3://" + e.bucket + "/" + prefix
			for _, change := range []bool{false, true} {
				if change {
					want["a.dat"] = mode.body(t, "a, version three")
					touchFile(t, src, "a.dat", want["a.dat"], time.Now().Add(-time.Hour))
				}
				out, err := runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
				if assert.Error(t, err, "changed=%v: a sync must not build on a chain whose data is gone:\n%s", change, out) {
					t.Log(err)
					assert.Contains(t, err.Error(), v2, "it names the version it builds on")
					assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "it names the object that isn't stored")
					assert.Contains(t, err.Error(), `b.dat"`, "it names the file that does not restore")
					assert.Contains(t, err.Error(), "--allow-dependents", "it names the cause")
					assert.Contains(t, err.Error(), "Run `cargoship sync --force` to upload every file as a full version of the dataset")
					assert.NotContains(t, err.Error(), composeExec, "a plain sync isn't an agent's cycle")
					assert.Equal(t, ExitError, ExitCode(err))
				}
				assert.Len(t, syncUploadIDs(t, e, prefix), 2, "changed=%v: nothing is recorded on it", change)
			}
			if t.Failed() {
				t.FailNow()
			}

			// The way it names: a full version of every file, which restores.
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--force"))
			assertDatasetRestores(t, e, prefix, want)
			out, err := runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
			require.NoError(t, err, "the next sync builds on the full version:\n%s", out)
			assert.Contains(t, out, "No changes detected")
		})
	}
}

// TestRunOneSync_AncestorWithLostDataIsRefused: an agent cycle that reads
// its manifests from S3 refuses the same chain, every cycle, with or
// without a change (#2196). It wrote a version that recorded b.dat as
// unchanged, and gave no warning. The refusal names the sync that keeps the
// watch path's settings, as the cycle's #1638 refusal does (#1828 review).
func TestRunOneSync_AncestorWithLostDataIsRefused(t *testing.T) {
	for _, mode := range lostAncestorModes {
		t.Run(mode.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.dat": mode.body(t, "a"), "b.dat": mode.body(t, "b")})
			p := fleetCycleParams(t, e, src, e.s3)
			p.manifestCache = nil
			p.excludePatterns = []string{"*.tmp"}
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			v1 := first.Result.UploadID
			touchFile(t, src, "a.dat", mode.body(t, "a, v2"), time.Now().Add(-2*time.Hour))
			second, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceS3, second.DeltaSource)
			v2 := second.Result.UploadID
			key := dropAncestorObject(t, e, p.prefix, v1, mode.name == "direct")

			for _, change := range []bool{false, true} {
				if change {
					touchFile(t, src, "a.dat", mode.body(t, "a, v3"), time.Now().Add(-time.Hour))
				}
				res, err := runOneSync(ctx, p)
				if assert.Error(t, err, "changed=%v: a cycle must not build on a chain whose data is gone", change) {
					t.Log(err)
					assert.Contains(t, err.Error(), v2)
					assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key)
					assert.Contains(t, err.Error(), `b.dat"`)
					assert.Contains(t, err.Error(), "`"+composeExec+" "+fleetForceSyncCommand(p)+"`",
						"it names the sync that keeps the watch path's settings")
					assert.Contains(t, err.Error(), "--exclude '*.tmp'")
				} else {
					t.Logf("changed=%v: NoChanges=%v ParentWarning=%q", change, res.NoChanges, res.ParentWarning)
				}
				assert.Len(t, syncUploadIDs(t, e, p.prefix), 2, "changed=%v: nothing is recorded on it", change)
			}
		})
	}
}
