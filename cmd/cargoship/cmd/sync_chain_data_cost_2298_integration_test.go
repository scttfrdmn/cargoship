//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// takeAll returns how many LISTs that ask for more than one key were made
// through the proxy since the last take, of any prefix.
func (l *listings2126) takeAll() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for p, c := range l.full {
		n += c
		delete(l.full, p)
	}
	return n
}

// proxiedS3 is an S3 client of the endpoint the commands use, as
// listingProxy2126 sets it, so a fleet cycle's LISTs are counted too.
func proxiedS3(t *testing.T) *s3.Client {
	t.Helper()
	u := os.Getenv("AWS_ENDPOINT_URL")
	require.NotEmpty(t, u)
	cfg := aws.Config{Region: testRegion, BaseEndpoint: aws.String(u),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	return s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
}

// chainPaths2298 are the ways a dataset is synced in the #2298 test: `cargoship
// sync`, and a ghostship cycle that reads its manifests from S3, and one
// that diffs against its manifest cache (#2233).
var chainPaths2298 = []string{"sync", "cycle from S3", "cycle from the cache"}

// noChangeListings2298 builds a dataset of n versions under a fresh bucket,
// each adding one file, by way, and returns how many LISTs the next run,
// which finds nothing changed, makes.
func noChangeListings2298(t *testing.T, way string, n int) int {
	t.Helper()
	e := newUploadEmulator(t)
	l := listingProxy2126(t, "")
	src := writeSourceTree(t, map[string]string{"f00.dat": "cargoship-test 0\n"})
	ctx := context.Background()
	var run func() (noChanges bool)
	switch way {
	case "sync":
		prefix := fmt.Sprintf("chain-cost-2298-%d", n)
		run = func() bool {
			out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			require.NoError(t, err, out)
			return strings.Contains(out, "No changes detected")
		}
	default:
		// A write-only writer can't read its manifests, so it diffs
		// against its cache (#1561).
		p := fleetCycleParams(t, e, src, fleetRoleS3(proxiedS3(t), "writers/w1", nil))
		if way == "cycle from S3" {
			p = fleetCycleParams(t, e, src, proxiedS3(t))
			p.manifestCache = nil
		}
		run = func() bool {
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			want := deltaSourceS3
			if p.manifestCache != nil {
				want = deltaSourceCache
			}
			if res.NoChanges {
				assert.Equal(t, want, res.DeltaSource, "the run that changes nothing reads its chain as the test asks")
			}
			return res.NoChanges
		}
	}
	run()
	for i := 1; i < n; i++ {
		touchFile(t, src, fmt.Sprintf("f%02d.dat", i), fmt.Sprintf("cargoship-test %d\n", i), time.Now().Add(-time.Hour))
		run()
	}
	l.takeAll()
	require.True(t, run(), "the last run finds nothing changed")
	return l.takeAll()
}

// TestSync_TheChainDataCheckCostsNoMoreForALongerChain pins #2298. The
// #2196 check of the data objects the dataset reads from the versions
// before the parent listed each of their upload roots, and the legacy
// //uploads/ root beside each, on every sync and ghostship cycle, with
// nothing changed too: 2 LISTs a version, 57,600 a day for a fleet writer
// at 288 cycles a day on 100 versions. It now lists the uploads/ tree the
// roots are in once, from the first root it needs to the last, and the
// legacy tree once, which no release since #1012 writes: a run that
// changes nothing costs as many LISTs on a chain of 30 versions as on one
// of 2.
//
// #2378: so does a cycle that diffs against its manifest cache. It also
// looks for the versions whose manifest a `dataset prune` removed
// (recordPruned, #1984), which listed each version's root, one LIST a
// version: 37 LISTs a cycle on a chain of 30 versions, against 9 on one of
// 2. It now lists the uploads/ tree once, from the manifests of the first
// version it asks about.
func TestSync_TheChainDataCheckCostsNoMoreForALongerChain(t *testing.T) {
	for _, way := range chainPaths2298 {
		t.Run(way, func(t *testing.T) {
			counts := map[int]int{}
			for _, n := range []int{2, 10, 30} {
				counts[n] = noChangeListings2298(t, way, n)
			}
			t.Logf("%s: LISTs of a run that changes nothing, by versions: %v", way, counts)
			assert.Equal(t, counts[2], counts[10], "%s: %v", way, counts)
			assert.Equal(t, counts[2], counts[30], "%s: %v", way, counts)
		})
	}
}

// chainOf2298 syncs src to prefix as n versions, each adding one file, and
// returns their manifests, oldest first.
func chainOf2298(t *testing.T, e *uploadEmulator, src, prefix string, n int) []*manifest.Manifest {
	t.Helper()
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	for i := 1; i < n; i++ {
		touchFile(t, src, fmt.Sprintf("f%02d.dat", i), fmt.Sprintf("cargoship-test %d\n", i), time.Now().Add(-time.Hour))
		require.NoError(t, runSyncCmd(t, e, src, prefix))
	}
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, n)
	return vs
}

// ownObjectOf2298 returns the key of the data object v stores the file
// named name in.
func ownObjectOf2298(t *testing.T, v *manifest.Manifest, prefix, name string) string {
	t.Helper()
	at := manifest.NewObjectKeys(v, prefix)
	for _, f := range v.Files {
		if filepath.Base(f.Path) == name {
			return at.Key(f.S3Key)
		}
	}
	t.Fatalf("%s stores no %s", v.UploadID, name)
	return ""
}

// TestSync_AnObjectLostAfterACheckIsCaughtByTheNext: the check lists what
// is stored on every run, so an object of a version in the middle of the
// chain that is removed after a run found it stored, as a lifecycle rule or
// a `cargoship delete --allow-dependents` interrupted before it removed the
// manifest leaves it, is caught by the next run that changes nothing, as
// #2196 promises (#2298). A record of what an earlier listing found can't
// promise that: nothing about the version's manifest changes.
func TestSync_AnObjectLostAfterACheckIsCaughtByTheNext(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "chain-lost-2298"
	src := writeSourceTree(t, map[string]string{"f00.dat": "cargoship-test 0\n"})
	vs := chainOf2298(t, e, src, prefix, 6)
	url := "s3://" + e.bucket + "/" + prefix
	out, err := runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "No changes detected")

	key := ownObjectOf2298(t, vs[2], prefix, "f02.dat")
	_, err = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	out, err = runOut(t, NewSyncCmd(), src, url, "--region", testRegion)
	if assert.Error(t, err, "the next run must catch it:\n%s", out) {
		assert.Contains(t, err.Error(), vs[5].UploadID, "it names the version it builds on")
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+key, "it names the object that isn't stored")
		assert.Contains(t, err.Error(), `f02.dat"`, "it names the file that does not restore")
	}
}

// TestSync_AnAncestorsObjectAtItsLegacyTwinIsStored: an object a release
// before #1012 stored at the //uploads/ twin of its key is stored, so the
// check, which lists the legacy tree once now, finds it there, as the
// listing of each twin root did, and the sync goes on (#2298).
func TestSync_AnAncestorsObjectAtItsLegacyTwinIsStored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix := "chain-twin-2298"
	src := writeSourceTree(t, map[string]string{"f00.dat": "cargoship-test 0\n"})
	vs := chainOf2298(t, e, src, prefix, 4)
	key := ownObjectOf2298(t, vs[1], prefix, "f01.dat")
	twin, ok := manifest.LegacySlashedKey(prefix, key)
	require.True(t, ok)
	_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(twin),
		CopySource: aws.String(e.bucket + "/" + key)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, "the object is stored, at its twin:\n%s", out)
	assert.Contains(t, out, "No changes detected")
}
