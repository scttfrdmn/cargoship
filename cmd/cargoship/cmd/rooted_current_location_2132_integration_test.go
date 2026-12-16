//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// strayPrefixGuide is the guide section a refusal of a rooted upload names
// for removing its objects by hand (#2132, #2134).
const strayPrefixGuide = "https://cargoship.app/guides/resuming#removing-what-a-stopped-run-stored-under-a-stray-prefix"

// newVersionedUploadEmulator is newUploadEmulator with S3 Versioning on. The
// emulator stores "/k" and "k" as one body in an unversioned bucket (#2142),
// so a test that needs "k" absent while "/k" is stored runs in a versioned one.
func newVersionedUploadEmulator(t *testing.T) *uploadEmulator {
	t.Helper()
	e := newUploadEmulator(t)
	_, err := e.s3.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{Bucket: aws.String(e.bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
	require.NoError(t, err)
	return e
}

// dataObjectsOf returns the keys of upload id's data objects, which this
// build stored under prefix/uploads/<id>/: every object there but its final
// manifest.
func (e *uploadEmulator) dataObjectsOf(t *testing.T, prefix, id string) []string {
	t.Helper()
	own := prefix + "/uploads/" + id + "/"
	var keys []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, own) && !isFinalManifestName(path.Base(k)) {
			keys = append(keys, k)
		}
	}
	return keys
}

// rootObject moves key, an object of an upload this build stored, to "/"+key:
// it is read, deleted, and then stored there, so the bucket never holds both
// spellings of it (#2142). The emulator must then find no object at key.
func (e *uploadEmulator) rootObject(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	body := e.objectBody(t, key)
	e.deleteKeys(t, key)
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String("/" + key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
	_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.True(t, manifest.IsNotFound(err), "the emulator serves %s from /%s (#2142), so this test can't tell them "+
		"apart: %v", key, key, err)
}

// recordRooted rewrites the manifest of upload id, which this build stored
// under prefix, as a release before v0.44.0 recorded it for s3://b//prefix:
// with the prefix "/"+prefix, and each key under prefix/uploads/<id>/ with a
// leading slash. It stays at prefix/uploads/<id>/, and no object moves.
func (e *uploadEmulator) recordRooted(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	own := prefix + "/uploads/" + id + "/"
	root := func(k string) string {
		if strings.HasPrefix(k, own) {
			return "/" + k
		}
		return k
	}
	for i := range m.Files {
		m.Files[i].S3Key = root(m.Files[i].S3Key)
	}
	for i := range m.Chunks {
		m.Chunks[i].S3Key = root(m.Chunks[i].S3Key)
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = root(m.Shards[i].ChunkKeys[j])
		}
	}
	m.Prefix = "/" + prefix
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	stored, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Equal(t, "/"+prefix, stored.Prefix)
}

// rootUpload makes upload id, which this build stored under prefix, one whose
// manifest at prefix/uploads/<id>/ records the prefix "/"+prefix, with its
// data objects under /prefix/uploads/<id>/ (#2132). That is what a
// v0.44.0–v0.51.1 `cargoship resume` of a state a release before v0.44.0
// saved for s3://b//prefix leaves, and a v0.44.x `create upload --prefix
// /prefix`. It returns the rooted keys.
func (e *uploadEmulator) rootUpload(t *testing.T, prefix, id string) []string {
	t.Helper()
	var rooted []string
	for _, k := range e.dataObjectsOf(t, prefix, id) {
		e.rootObject(t, k)
		rooted = append(rooted, "/"+k)
	}
	require.NotEmpty(t, rooted, "upload %s stored no data objects", id)
	e.recordRooted(t, prefix, id)
	require.Empty(t, e.dataObjectsOf(t, prefix, id), "only the manifest is at the current location")
	return rooted
}

// splitUpload is rootUpload for the first of upload id's data objects only,
// which must be one of several: some of its objects are under
// /prefix/uploads/<id>/ and the others under prefix/uploads/<id>/. That is
// what a v0.44.0–v0.51.1 resume of a rooted state leaves: it stored the
// chunks it made at the keys without the slash.
func (e *uploadEmulator) splitUpload(t *testing.T, prefix, id string) {
	t.Helper()
	keys := e.dataObjectsOf(t, prefix, id)
	require.Greater(t, len(keys), 1, "upload %s must store several data objects", id)
	e.rootObject(t, keys[0])
	e.recordRooted(t, prefix, id)
}

// unrootUpload is rootUpload's layout moved back to the current one, as `aws
// s3 mv --recursive s3://b//prefix/ s3://b/prefix/` moves it: the manifest
// records the prefix "/"+prefix and its keys as a release before v0.44.0
// recorded them, and every object is at its key without the leading slash.
// Nothing is under /prefix/uploads/<id>/.
func (e *uploadEmulator) unrootUpload(t *testing.T, prefix, id string) {
	t.Helper()
	e.recordRooted(t, prefix, id)
	require.NotEmpty(t, e.dataObjectsOf(t, prefix, id))
	require.Empty(t, e.keys(t, "/"+prefix+"/uploads/"+id))
}

// copyUpload copies upload id, as rootUpload left it under from, to
// to/uploads/<id>/, as `aws s3 cp --recursive` copies the manifest and the
// data objects of one: the copy's manifest records the prefix "/"+from, and
// is read from to.
func (e *uploadEmulator) copyUpload(t *testing.T, from, to, id string) {
	t.Helper()
	ctx := context.Background()
	put := func(key string, body []byte) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	rooted := "/" + from + "/uploads/" + id + "/"
	keys := e.keys(t, "/"+from+"/uploads/"+id)
	require.NotEmpty(t, keys)
	for _, k := range keys {
		put(to+"/uploads/"+id+"/"+strings.TrimPrefix(k, rooted), e.objectBody(t, k))
	}
	name := from + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ
	put(to+"/uploads/"+id+"/"+manifest.ManifestFileNameGZ, e.objectBody(t, name))
}

// bucketState is every key under prefix and under "/"+prefix, sorted by the
// listing, for a check that a refused command wrote and deleted nothing.
func (e *uploadEmulator) bucketState(t *testing.T, prefix string) []string {
	t.Helper()
	return append(e.keys(t, prefix), e.keys(t, "/"+prefix)...)
}

// rootedListDenyingEndpoint points the CLI at a proxy in front of the
// emulator that answers a ListObjectsV2 of a prefix that starts with "/" with
// AccessDenied, as S3 answers a role whose policy covers only p/*. upload
// keeps its S3 clients (cargoconfig.GetOrCreateS3Client), so the cache is
// cleared, and cleared again once the proxy is gone.
func rootedListDenyingEndpoint(t *testing.T) {
	t.Helper()
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") && strings.HasPrefix(q.Get("prefix"), "/") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestRestore_AnUploadWhoseManifestRecordsARootedPrefix pins the reads of
// #2132 for a manifest at the current location that records "/x", as a
// v0.44.0–v0.51.1 resume of a state saved for s3://b//x left it, or a v0.44.x
// `create upload --prefix /x`: its chunks and files are under
// /x/uploads/<id>/. restore and verify --deep read them there, by either
// spelling of the URL, and write nothing.
func TestRestore_AnUploadWhoseManifestRecordsARootedPrefix(t *testing.T) {
	for _, mode := range []string{"chunked", "direct"} {
		t.Run(mode, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			want := map[string]string{"a.txt": "cargoship-test 2132 a\n", "b/c.txt": "cargoship-test 2132 c\n"}
			src := writeSourceTree(t, want)
			_, err := e.upload(t, src, prefix, "--direct-upload="+map[string]string{"chunked": "false", "direct": "true"}[mode])
			require.NoError(t, err)
			id := e.newUploadID(t, prefix)
			t.Logf("rooted %v", e.rootUpload(t, prefix, id))
			before := e.bucketState(t, prefix)

			for _, url := range []string{"s3://" + e.bucket + "/x/uploads/" + id, "s3://" + e.bucket + "//x/uploads/" + id} {
				out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
				require.NoError(t, err, "verify --deep %s:\n%s", url, out)
				dest := t.TempDir()
				out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
				require.NoError(t, err, "restore %s:\n%s", url, out)
				for rel, body := range want {
					got, err := os.ReadFile(findRestored(t, dest, path.Base(rel)))
					require.NoError(t, err, url)
					assert.Equal(t, body, string(got), "%s: %s", url, rel)
				}
			}
			assert.Equal(t, before, e.bucketState(t, prefix), "the readers wrote nothing")
		})
	}
}

// TestDelete_AManifestThatRecordsARootedPrefixIsRefused pins M1 and L1 of the
// #2139 review. Once the readers resolved the keys of a manifest that records
// "/x" under /x/uploads/<id>/ (#2132), a delete of one at the current location
// deleted the objects it names there, but left the rest of
// /x/uploads/<id>/ (a partial manifest, chunks no manifest recorded) unseen,
// and exited 0. A delete of a same-ID copy at x/uploads/<id>/ deleted the
// original's data. delete now refuses such a manifest, naming both roots,
// #2141, and the guide to removing the objects by hand, and deletes nothing.
//
// Review of 7f3f385a, M1: it refuses one held rooted, with an object under
// /x/uploads/<id>/, as some are of the split layout a v0.44.0–v0.51.1 resume
// left, or whose listing there fails.
func TestDelete_AManifestThatRecordsARootedPrefixIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, layout string
		args         []string
	}{
		{name: "chunked", args: []string{"--direct-upload=false"}},
		{name: "direct", args: []string{"--direct-upload=true"}},
		{name: "chunked, with some chunks under /x/", layout: "split", args: []string{"--direct-upload=false", "--shard-count", "4"}},
		{name: "moved, whose rooted root can't be listed", layout: "denied", args: []string{"--direct-upload=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2132 a\n", "b.txt": "cargoship-test 2132 b\n"})
			if tc.layout == "split" {
				src = interruptedSource(t) // over several shards: several chunks
			}
			_, err := e.upload(t, src, prefix, tc.args...)
			require.NoError(t, err)
			id := e.newUploadID(t, prefix)
			switch tc.layout {
			case "split":
				e.splitUpload(t, prefix, id)
			case "denied":
				e.unrootUpload(t, prefix, id)
				rootedListDenyingEndpoint(t)
			default:
				e.rootUpload(t, prefix, id)
			}
			before := e.bucketState(t, prefix)

			for _, url := range []string{"s3://" + e.bucket + "/x/uploads/" + id, "s3://" + e.bucket + "//x/uploads/" + id} {
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				require.Error(t, err, "delete %s:\n%s", url, out)
				t.Log(err)
				assert.Equal(t, ExitError, ExitCode(err), url)
				assert.Contains(t, err.Error(), "refusing to delete upload "+id, url)
				assert.Contains(t, err.Error(), `records the prefix "/x"`, url)
				assert.Contains(t, err.Error(), "an upload to s3://"+e.bucket+"//x,", "it names the bucket")
				assert.NotContains(t, err.Error(), "BUCKET")
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+id+"/", url)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"/x/uploads/"+id+"/", url)
				if tc.layout == "denied" {
					assert.Contains(t, err.Error(), "AccessDenied", "it names the listing that failed")
				}
				assert.Contains(t, err.Error(), "#2141", url)
				assert.Contains(t, err.Error(), "Nothing was deleted", url)
				assert.Contains(t, err.Error(), strayPrefixGuide, url)
				assert.Equal(t, before, e.bucketState(t, prefix), "delete %s deleted nothing", url)
			}
		})
	}
}
