//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// rootedListThrottlingEndpoint2483 is rootedListDenyingEndpoint with S3's
// 503 SlowDown in place of AccessDenied: a listing of a prefix that starts
// with "/" fails, as a throttle fails it, every time.
func rootedListThrottlingEndpoint2483(t *testing.T) {
	t.Helper()
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") && strings.HasPrefix(q.Get("prefix"), "/") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// rootedListThrottlingS3 is base with every listing of a prefix that starts
// with "/" failing with S3's SlowDown, for a cycle, which takes its client.
func rootedListThrottlingS3(base *s3.Client) *s3.Client {
	slow := middleware.InitializeMiddlewareFunc("rootedSlowDown", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if params, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && strings.HasPrefix(aws.ToString(params.Prefix), "/") {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(slow, middleware.After)
		})
	})
}

// TestBuildOn_ARootedChainsFullVersionIsGuardedAsAFullVersionIs pins #2483's
// review, I1. The full version `upload --incremental` stores in place of a
// chain with a version held rooted (#2141) builds on nothing, so the files
// it leaves out drop out of the dataset, where a version built on the chain
// keeps them. A sync's full version is refused when it leaves out more than
// --max-delete-percent of the dataset's files (#1639); upload's stored one
// with 1 of 4 files, exited 0, and said nothing of the 3. Both refuse now,
// store nothing, and --max-delete-percent 100 lets it through.
func TestBuildOn_ARootedChainsFullVersionIsGuardedAsAFullVersionIs(t *testing.T) {
	for _, sync := range []bool{true, false} {
		t.Run(map[bool]string{true: "sync", false: "upload --incremental"}[sync], func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2483 a\n", "b.txt": "cargoship-test 2483 b\n",
				"c.txt": "cargoship-test 2483 c\n", "d.txt": "cargoship-test 2483 d\n"})
			store := func(on string, args ...string) (string, error) {
				t.Helper()
				if sync {
					return runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix,
						"--region", testRegion}, args...)...)
				}
				if on != "" {
					args = append(args, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on))
				}
				return e.upload(t, src, prefix, args...)
			}
			out, err := store("")
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			e.rootUpload(t, prefix, v1)
			for _, name := range []string{"b.txt", "c.txt", "d.txt"} {
				require.NoError(t, os.Remove(filepath.Join(src, name)))
			}
			touchFile(t, src, "a.txt", "cargoship-test 2483 a, changed\n", time.Now().Add(-time.Hour))
			known := uploadIDs(e.keys(t, prefix), prefix)

			out, err = store(v1)
			require.Error(t, err, "a full version without 3 of the dataset's 4 files is refused:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "refusing to upload a full version of")
			assert.Contains(t, err.Error(), "without 3 of the 4 files")
			assert.Contains(t, err.Error(), "--max-delete-percent")
			assert.ElementsMatch(t, known, uploadIDs(e.keys(t, prefix), prefix), "nothing is stored")
			if !sync {
				assert.Contains(t, err.Error(), fmt.Sprintf("This upload stores a full version in place of one built on upload %q", v1))
				assert.NotContains(t, out, "So this upload stores a full version", "it says why once the guard passes")
			}

			out, err = store(v1, "--max-delete-percent", "100")
			require.NoError(t, err, "the cap can be turned off:\n%s", out)
			v2 := e.newUploadID(t, prefix, known...)
			m2 := e.requireStandalone2141(t, prefix, v2, v1)
			assert.Len(t, m2.Files, 1)
		})
	}
}

// TestBuildOn_AMovedVersionWhoseRootedListingFailsIsRefused pins #2483's
// review, I2. A version that records "/x" whose listing under
// /x/uploads/<id>/ fails can't be told held rooted or moved. When S3 refuses
// the listing, a full version is stored (the "denied" case of
// TestBuildOn_AChainWithARootedVersionGetsAFullVersion): a role whose policy
// covers only x/* would be refused forever. Any other failure, such as a
// throttle, is refused, as before #2141, so the run can be retried; it
// stored a full version, a whole re-upload, after one failed listing.
func TestBuildOn_AMovedVersionWhoseRootedListingFailsIsRefused(t *testing.T) {
	for _, sync := range []bool{true, false} {
		t.Run(map[bool]string{true: "sync", false: "upload --incremental"}[sync], func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
			var out string
			var err error
			if sync {
				out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			} else {
				out, err = e.upload(t, src, prefix)
			}
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			e.unrootUpload(t, prefix, v1)
			var prev string
			if !sync {
				prev = e.prevManifestFile(t, prefix, v1)
			}
			touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
			before := e.bucketState(t, prefix)
			rootedListThrottlingEndpoint2483(t)

			if sync {
				out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			} else {
				out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
			}
			require.Error(t, err, "a listing that failed otherwise than by S3's refusal is refused:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), map[bool]string{true: "sync refused: ", false: "upload refused: "}[sync])
			assert.Contains(t, err.Error(), "SlowDown", "it names the listing that failed")
			assert.Contains(t, err.Error(), "once that listing succeeds")
			assert.NotContains(t, out, "So this upload stores a full version")
			assert.NotContains(t, out, "So this uploads a full version")
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing is stored")
			// Round 2, nit 4: the way on now that it names stores a full
			// version of the dataset. An upload without --incremental starts
			// a dataset of its own, so it is no full version of this one.
			assert.NotContains(t, err.Error(), "upload without --incremental to store every file as a full version")
			assert.Contains(t, err.Error(), "--force")

			known := uploadIDs(e.keys(t, prefix), prefix)
			out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--force")
			require.NoError(t, err, "sync --force, with the listing still failing, is the way on it names:\n%s", out)
			m1, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			full, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, e.newUploadID(t, prefix, known...))
			require.NoError(t, err)
			assert.Empty(t, full.PreviousManifestID, "a full version")
			assert.Equal(t, v1, full.ReplacesManifestID, "of the dataset")
			id, err := manifest.DatasetIDOf(context.Background(), m1, nil)
			require.NoError(t, err)
			assert.Equal(t, id, full.DatasetID)
		})
	}
}

// TestRunOneSync_AMovedVersionWhoseRootedListingFailsIsRefused is
// TestBuildOn_AMovedVersionWhoseRootedListingFailsIsRefused for a ghostship
// cycle, which reads S3 (#2483 review, I2): it refuses, and the next cycle
// lists again.
func TestRunOneSync_AMovedVersionWhoseRootedListingFailsIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	e.unrootUpload(t, p.prefix, v1)
	touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
	before := e.bucketState(t, p.prefix)
	p.s3Client = rootedListThrottlingS3(e.s3)

	res, err = runOneSync(ctx, p)
	require.Error(t, err, "the cycle refuses")
	t.Log(err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "refusing to back up on top of the previous version")
	assert.Contains(t, err.Error(), "SlowDown")
	assert.Contains(t, err.Error(), "wait for the next cycle, which lists it again")
	assert.Equal(t, before, e.bucketState(t, p.prefix), "nothing is stored")
}

// TestCheckCachedParent_ARootedEntryWhoseListingFailsIsRefused is
// TestCheckCachedParent_ARootedEntryGetsAFullVersion for a listing that
// fails otherwise than by S3's refusal (#2483 review, I2): the cycle on its
// manifest cache refuses, as before #2141.
func TestCheckCachedParent_ARootedEntryWhoseListingFailsIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	id := res.Result.UploadID
	cached, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, id)
	require.NoError(t, err)
	cached.Prefix = "/" + p.prefix
	p.s3Client = rootedListThrottlingS3(e.s3)

	cp, err := checkCachedParent(ctx, p, cached, manifestcache.Recorded{}, nil)
	require.Error(t, err, "the cycle refuses")
	t.Log(err)
	assert.False(t, cp.gone)
	assert.Contains(t, err.Error(), "refusing to back up on top of the previous version")
	assert.Contains(t, err.Error(), "SlowDown")
	assert.Contains(t, err.Error(), "wait for the next cycle, which lists it again")
}

// TestUpload_ARootedPrevManifestNotInTheDestinationSaysNothingOfAFullVersion
// pins #2483's review, nit 1: a --prev-manifest whose manifest the
// destination doesn't hold, as v0.43.1's layout leaves it (under
// /x/uploads/<id>/ only), is a usage error (#1087). The #2141 warning that
// this upload stores a full version was printed before it.
//
// #2553 review, N5: so is one its sync stored for s3://b//x/, all under
// /x//uploads/<id>/, which records "/x/" (#2545).
func TestUpload_ARootedPrevManifestNotInTheDestinationSaysNothingOfAFullVersion(t *testing.T) {
	const prefix = "x"
	for _, tc := range []struct {
		name     string
		layout   func(e *uploadEmulator, t *testing.T, id string)
		recorded string
	}{
		{"v0.43.1's layout for s3://b//x", func(e *uploadEmulator, t *testing.T, id string) {
			e.rootUpload(t, prefix, id)
			e.rootObject(t, prefix+"/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
		}, "/x"},
		{"its sync's for s3://b//x/", func(e *uploadEmulator, t *testing.T, id string) {
			e.rootSlashUpload2545(t, prefix, id)
		}, "/x/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
			out, err := e.upload(t, src, prefix)
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			tc.layout(e, t, v1)
			m, _, err := manifest.DownloadFromS3WithOptions(context.Background(), e.s3, nil, e.bucket, prefix, v1,
				manifest.DownloadOptions{RootedLocation: true})
			require.NoError(t, err)
			require.Equal(t, tc.recorded, m.Prefix)
			data, err := m.ToJSON()
			require.NoError(t, err)
			prev := filepath.Join(t.TempDir(), v1+".json")
			require.NoError(t, os.WriteFile(prev, data, 0o600))
			touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))

			out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
			require.ErrorIs(t, err, ErrUsage, out)
			t.Log(err)
			assert.Contains(t, err.Error(), "holds no manifest for it")
			assert.NotContains(t, out, "So this upload stores a full version", "it says nothing of a full version it "+
				"doesn't store")
		})
	}
}

// TestRunOneSync_ABudgetRefusalOfARootedChainsFullVersionSaysWhy pins
// #2483's review, nit 3: a cycle whose full version, in place of a chain
// with a version held rooted (#2141), the budget gate refuses says why the
// cycle needed one. The refusal was the heartbeat's only text, and named
// only the budget.
func TestRunOneSync_ABudgetRefusalOfARootedChainsFullVersionSaysWhy(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	e.rootUpload(t, p.prefix, v1)
	touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w1", "--volume", "0.000000001")
	mgr, err := loadCostManager(ctx)
	require.NoError(t, err)
	p.costMgr, p.projectID = mgr, "w1"

	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the gate refuses the full version")
	t.Log(err)
	assert.Contains(t, err.Error(), "previous version "+v1+" ", "it names the version held rooted")
	assert.Contains(t, err.Error(), "#2141")
	assert.Contains(t, err.Error(), "full version")
}

// syncJSON2483 runs sync --json of src to s3://bucket/prefix, and returns
// what it printed on stdout.
func syncJSON2483(t *testing.T, e *uploadEmulator, src, prefix string) uploadResult {
	t.Helper()
	c := NewSyncCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--json"})
	var buf bytes.Buffer
	c.SetErr(&buf)
	c.SilenceUsage = true
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	require.NoError(t, err, "%s%s", stderr, buf.String())
	var res uploadResult
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &res), stdout)
	return res
}

// TestSync_JSONSaysAFullVersionAndWhy pins #2483's review, nit 4: `sync
// --json` says what kind of version it stored, and why a full one in place
// of a chain with a version held rooted (#2141). A script couldn't tell.
func TestSync_JSONSaysAFullVersionAndWhy(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
	first := syncJSON2483(t, e, src, prefix)
	assert.Equal(t, manifest.SyncTypeFull, first.SyncType, "a first sync is a full version")
	assert.Empty(t, first.FullVersionReason, "of no stored version")
	touchFile(t, src, "mid.txt", "cargoship-test 2483 mid\n", time.Now().Add(-2*time.Hour))
	mid := syncJSON2483(t, e, src, prefix)
	assert.Equal(t, manifest.SyncTypeIncremental, mid.SyncType)
	assert.Empty(t, mid.FullVersionReason)

	e.rootUpload(t, prefix, mid.UploadID)
	touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
	full := syncJSON2483(t, e, src, prefix)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Contains(t, full.FullVersionReason, "previous version "+mid.UploadID+" ")
	assert.Contains(t, full.FullVersionReason, "#2141")
	assert.Contains(t, full.FullVersionReason, "dataset prune", "it says what stays as it is")
}

// TestUpload_AFullVersionOfAnotherRootSaysNothingOfTwoRoots pins #2483's
// review, nit 7: `upload --incremental --allow-mixed-roots` of another
// directory than --prev-manifest's warned that the chain then has two source
// roots, and that a file the version replaced stays in the dataset. A full
// version in place of a chain with a version held rooted (#2141) builds on
// nothing: its chain has one root, and it holds only its own files.
func TestUpload_AFullVersionOfAnotherRootSaysNothingOfTwoRoots(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	files := map[string]string{"old.txt": "cargoship-test 2483 old\n"}
	src := writeSourceTree(t, files)
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	e.rootUpload(t, prefix, v1)
	other := writeSourceTree(t, files) // the same files, in another directory
	touchFile(t, other, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
	known := uploadIDs(e.keys(t, prefix), prefix)

	out, err = e.upload(t, other, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--allow-mixed-roots")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "So this upload stores a full version")
	assert.NotContains(t, out, "two source roots", "a version that builds on nothing has one")
	assert.NotContains(t, out, "stays in the dataset")
	e.requireStandalone2141(t, prefix, e.newUploadID(t, prefix, known...), v1)
}
