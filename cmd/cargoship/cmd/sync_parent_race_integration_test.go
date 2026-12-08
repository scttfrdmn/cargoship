//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// parentRace is a proxy in front of the emulator that runs act once, before
// it forwards the first request trigger matches, so a test can change a
// sync's parent while the sync runs, at a point of its choosing (#1506).
type parentRace struct {
	url    string
	once   sync.Once
	fired  bool
	actErr error
}

// newParentRace starts the proxy. trigger sees each request's object key
// (path-style, without the bucket), and its list prefix, if any.
func newParentRace(t *testing.T, e *uploadEmulator, trigger func(r *http.Request, key, listPrefix string) bool, act func() error) *parentRace {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	pr := &parentRace{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if trigger(r, key, r.URL.Query().Get("prefix")) {
			pr.once.Do(func() { pr.fired, pr.actErr = true, act() })
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	pr.url = srv.URL
	return pr
}

// newUploadIn returns the upload ID key names under prefix/uploads/, when it
// is none of known; "" otherwise.
func newUploadIn(prefix, key string, known ...string) string {
	id, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(prefix), key)
	if !ok {
		return ""
	}
	for _, k := range known {
		if id == k {
			return ""
		}
	}
	return id
}

// firstDataWrite matches the first object the new version stores: a PUT (or
// a multipart upload's first request) under a new upload's own prefix that
// isn't a manifest. It comes after the sync resolved its parent and scanned,
// and before it writes its manifest.
func firstDataWrite(prefix string, known ...string) func(*http.Request, string, string) bool {
	return func(r *http.Request, key, _ string) bool {
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			return false
		}
		if newUploadIn(prefix, key, known...) == "" {
			return false
		}
		return !isFinalManifestName(key[strings.LastIndex(key, "/")+1:])
	}
}

// parentChange is one way a sync's parent changes while the sync runs.
type parentChange struct {
	name string
	act  func(t *testing.T, e *uploadEmulator, prefix, parent string) func() error
}

// parentChanges are what a concurrent delete or dataset prune does to the
// version a sync builds on.
var parentChanges = []parentChange{
	{"the parent is deleted", func(t *testing.T, e *uploadEmulator, prefix, parent string) func() error {
		keys := e.keys(t, prefix+"/uploads/"+parent)
		return func() error { return deleteEmulatorKeys(e, keys...) }
	}},
	{"the parent is being deleted (its data goes first, its manifest last)", func(t *testing.T, e *uploadEmulator, prefix, parent string) func() error {
		data := dataKeysOf(e.keys(t, prefix+"/uploads/"+parent))
		require.NotEmpty(t, data)
		return func() error { return deleteEmulatorKeys(e, data[0]) }
	}},
	{"the parent's manifest is rewritten (a prune compacted it)", func(t *testing.T, e *uploadEmulator, prefix, parent string) func() error {
		return func() error {
			ctx := context.Background()
			fetch := func(ctx context.Context, id string) (*manifest.Manifest, error) {
				return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			}
			m, err := fetch(ctx, parent)
			if err != nil {
				return err
			}
			if m, err = manifest.ResolveEffective(ctx, m, fetch); err != nil {
				return err
			}
			m.PreviousManifestID = ""
			return m.UploadToS3(ctx, e.s3, true)
		}
	}},
}

// deleteEmulatorKeys deletes keys straight from the emulator.
func deleteEmulatorKeys(e *uploadEmulator, keys ...string) error {
	for _, k := range keys {
		if _, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)}); err != nil {
			return err
		}
	}
	return nil
}

// assertNoNewVersion checks that a refused sync left nothing of its own under
// prefix: no manifest, and none of the objects it uploaded (#1506).
func assertNoNewVersion(t *testing.T, e *uploadEmulator, prefix string, known ...string) {
	t.Helper()
	for _, k := range e.keys(t, prefix) {
		assert.Empty(t, newUploadIn(prefix, k, known...), "the refused sync left %s behind", k)
	}
}

// TestSync_RefusesWhenItsParentChangesMidSync pins #1506: nothing leases the
// version a sync builds on, and sync never looked at it again before writing
// its own manifest. A delete (or a prune) of it while the sync uploaded left a
// new version chained to a deleted manifest, and restore of HEAD failed.
func TestSync_RefusesWhenItsParentChangesMidSync(t *testing.T) {
	for _, c := range parentChanges {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "parent-race"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
			v1, v2 := twoVersionSync(t, e, src, prefix)

			race := newParentRace(t, e, firstDataWrite(prefix, v1, v2), c.act(t, e, prefix, v2))
			t.Setenv("AWS_ENDPOINT_URL", race.url)
			touchFile(t, src, "sub/b.txt", "cargoship-test b, version three\n", time.Now().Add(-30*time.Minute))
			err := runSyncCmd(t, e, src, prefix)
			require.True(t, race.fired, "the sync never stored a data object")
			require.NoError(t, race.actErr)

			require.Error(t, err, "a sync whose parent changed while it ran must not record a version on it")
			t.Log(err)
			assert.Contains(t, err.Error(), v2, "the error must name the parent")
			assertNoNewVersion(t, e, prefix, v1, v2)
		})
	}
}

// TestSync_DeletionOnlyVersionRefusedWhenItsParentGoes: a --track-deletes
// sync whose only change is a deletion writes its manifest itself, not
// through the pipeline. It must re-check the parent too (#1506).
func TestSync_DeletionOnlyVersionRefusedWhenItsParentGoes(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "parent-race-deletions"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n", "c.txt": "cargoship-test c\n"})
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	parent := ids[0]

	// The new version's upload-ID check lists its own prefix; that is after
	// the sync resolved its parent and before it writes the manifest.
	race := newParentRace(t, e, func(_ *http.Request, _, listPrefix string) bool {
		rest, ok := strings.CutPrefix(listPrefix, manifest.UploadsPrefix(prefix))
		id, name, _ := strings.Cut(rest, "/")
		return ok && id != "" && name == "" && strings.HasSuffix(rest, "/") && id != parent
	}, parentChanges[0].act(t, e, prefix, parent))
	t.Setenv("AWS_ENDPOINT_URL", race.url)
	require.NoError(t, os.Remove(filepath.Join(src, "c.txt")))
	err := runSyncCmd(t, e, src, prefix, "--track-deletes")
	require.True(t, race.fired, "the deletion-only version never checked its upload ID")
	require.NoError(t, race.actErr)

	require.Error(t, err, "a deletion-only version must not chain to a parent deleted while the sync ran")
	t.Log(err)
	assert.Contains(t, err.Error(), parent)
	assertNoNewVersion(t, e, prefix, parent)
}

// TestRunOneSync_RefusesWhenItsParentChangesMidSync: the ghostship cycle
// builds on its parent the same way. #2039: it records no version either,
// but deletes nothing, as the writer's role can't, and names what it stored.
func TestRunOneSync_RefusesWhenItsParentChangesMidSync(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin"}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	parent := first.Result.UploadID

	race := newParentRace(t, e, firstDataWrite(p.prefix, parent), parentChanges[0].act(t, e, p.prefix, parent))
	p.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(race.url) })
	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-30*time.Minute))
	_, err = runOneSync(ctx, p)
	require.True(t, race.fired, "the cycle never stored a data object")
	require.NoError(t, race.actErr)

	require.Error(t, err, "a cycle whose parent was deleted while it ran must not record a version on it")
	t.Log(err)
	assert.Contains(t, err.Error(), parent)
	e.assertRefusedCycleLeft(t, p.prefix, err, parent)
}
