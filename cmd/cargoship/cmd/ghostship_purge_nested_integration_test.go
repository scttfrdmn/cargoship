//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
)

// TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheControlPrefix pins a
// review finding on #1610. `scuttle w1 --purge-data s3://B/nas` deleted all of
// nas/fleet/w1/, writer w1's control prefix. A fleet whose base is
// nas/fleet/w1, which ValidateBase refuses since #1610 but which an older
// layout can hold, keeps its chunks and manifests there, and they went too.
// The control prefix holds only the writer's config and its signature, so the
// purge deletes those two keys from it, and names what it left.
func TestGhostshipScuttle_PurgeKeepsAFleetNestedUnderTheControlPrefix(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: scuttle calls IAM too
	ctx := context.Background()
	purged := []string{
		"nas/writers/w1/uploads/u1/manifest.json",
		"nas/writers/w1/status.json",
		"nas/fleet/w1/config.yaml",
		"nas/fleet/w1/config.yaml.sig",
	}
	kept := []string{
		"nas/fleet/w1/writers/inner/uploads/u2/shard-00/chunk-0000.tar.zst", // the nested fleet's data
		"nas/fleet/w1/writers/inner/status.json",
		"nas/fleet/w1/fleet/inner/config.yaml", // and its config
		"nas/writers/w10/status.json",          // another writer of the fleet
		"nas/fleet/w10/config.yaml",
	}
	for _, key := range append(append([]string{}, purged...), kept...) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader("x")})
		require.NoError(t, err)
	}

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)

	exists := func(key string) bool {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		return err == nil
	}
	for _, key := range purged {
		if exists(key) {
			t.Errorf("the purge left writer w1's %s", key)
		}
	}
	for _, key := range kept {
		if !exists(key) {
			t.Errorf("the purge deleted %s, which isn't writer w1's", key)
		}
	}
	if !strings.Contains(out, "nas/fleet/w1/writers/inner/status.json") {
		t.Errorf("the purge doesn't name what it left under w1's control prefix:\n%s", out)
	}
}

// putPurgeTestKeys puts a one-byte object at each of keys.
func putPurgeTestKeys(t *testing.T, e *uploadEmulator, keys ...string) {
	t.Helper()
	for _, key := range keys {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader("x")})
		require.NoError(t, err)
	}
}

// purgeTestKeyExists reports whether key is in the emulator's bucket.
func purgeTestKeyExists(e *uploadEmulator, key string) bool {
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	return err == nil
}

// TestGhostshipScuttle_PurgeRefusesAFleetNestedUnderTheDataPrefix pins #1699,
// after a review finding on #1662, the data-prefix twin of the one above.
// `scuttle w1 --purge-data s3://B/nas` deleted all of nas/writers/w1/. A
// fleet at a base under it, which ValidateBase refuses since #1424 but which
// an older layout can hold, keeps its writers' data under BASE/writers/ and
// their configs under BASE/fleet/, and they went too. #1662 spared only the
// two directly under the data prefix, so a fleet at nas/writers/w1/x still
// lost everything. The purge now refuses when any key under the data prefix
// has a writers or fleet directory, before it changes anything (the IAM
// identity included), and names the keys.
func TestGhostshipScuttle_PurgeRefusesAFleetNestedUnderTheDataPrefix(t *testing.T) {
	own := []string{
		"nas/writers/w1/uploads/u1/manifest.json",
		"nas/writers/w1/uploads/u1/shard-00/chunk-0000.tar.zst",
		"nas/writers/w1/status.json",
		"nas/fleet/w1/config.yaml",
	}
	for _, tc := range []struct {
		name   string
		nested []string
	}{
		{"at the data prefix", []string{
			"nas/writers/w1/writers/inner/uploads/u2/shard-00/chunk-0000.tar.zst", // the nested fleet's data
			"nas/writers/w1/writers/inner/status.json",
			"nas/writers/w1/fleet/inner/config.yaml", // and its config
		}},
		{"below it", []string{
			"nas/writers/w1/x/writers/inner/uploads/u2/shard-00/chunk-0000.tar.zst",
			"nas/writers/w1/x/writers/inner/status.json",
			"nas/writers/w1/x/fleet/inner/config.yaml",
		}},
		{"only a config", []string{"nas/writers/w1/a/b/fleet/inner/config.yaml.sig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // skips without the emulator: scuttle calls IAM too
			putPurgeTestKeys(t, e, own...)
			putPurgeTestKeys(t, e, tc.nested...)
			putPurgeTestKeys(t, e, "nas/writers/w10/status.json") // another writer of the fleet

			out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
			require.Error(t, err, "a purge with a fleet nested under the data prefix:\n%s", out)
			require.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out)
			for _, key := range append(append([]string{"nas/writers/w10/status.json"}, own...), tc.nested...) {
				if !purgeTestKeyExists(e, key) {
					t.Errorf("the refused purge deleted %s", key)
				}
			}
			for _, key := range tc.nested {
				if !strings.Contains(err.Error(), key) {
					t.Errorf("the refusal doesn't name %s: %v", key, err)
				}
			}
			if strings.Contains(out, "Revoked IAM identity") {
				t.Errorf("the refused purge revoked the IAM identity first:\n%s", out)
			}
		})
	}
}

// TestGhostshipScuttle_PurgeWithoutANestedFleet pins #1699's other side: a
// key under the data prefix whose name, not a directory, is writers or fleet
// isn't a nested fleet, and the purge deletes the writer's data and config
// and counts them.
func TestGhostshipScuttle_PurgeWithoutANestedFleet(t *testing.T) {
	e := newUploadEmulator(t)
	purged := []string{
		"nas/writers/w1/uploads/u1/manifest.json",
		"nas/writers/w1/uploads/u1/files/fleet", // a backed-up file named fleet
		"nas/writers/w1/status.json",
		"nas/fleet/w1/config.yaml",
	}
	putPurgeTestKeys(t, e, purged...)
	putPurgeTestKeys(t, e, "nas/writers/w10/status.json")

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	for _, key := range purged {
		if purgeTestKeyExists(e, key) {
			t.Errorf("the purge left writer w1's %s", key)
		}
	}
	if !purgeTestKeyExists(e, "nas/writers/w10/status.json") {
		t.Error("the purge deleted writer w10's heartbeat")
	}
	if !strings.Contains(out, "Purged 4 object(s)") {
		t.Errorf("the purge doesn't count what it deleted:\n%s", out)
	}
}

// TestGhostshipScuttle_PurgeRechecksAfterTheRevoke pins #1699: the purge is
// checked before the IAM identity is revoked, and listed again after, since
// the writer can write until then. A nested fleet's key that appears between
// the two is refused too, and the refusal says the identity was revoked.
func TestGhostshipScuttle_PurgeRechecksAfterTheRevoke(t *testing.T) {
	e := newUploadEmulator(t)
	putPurgeTestKeys(t, e, "nas/writers/w1/status.json", "nas/fleet/w1/config.yaml")
	const late = "nas/writers/w1/x/writers/inner/status.json"
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var once sync.Once
	var put bool
	var putErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/" { // an IAM call: the revoke has started
			once.Do(func() {
				_, putErr = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(late), Body: strings.NewReader("x")})
				put = true
			})
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.True(t, put, "no IAM call went through the proxy, so nothing was put during the revoke:\n%s", out)
	require.NoError(t, putErr)
	require.Error(t, err, out)
	require.Contains(t, err.Error(), late)
	require.Contains(t, err.Error(), "was revoked")
	for _, key := range []string{"nas/writers/w1/status.json", "nas/fleet/w1/config.yaml", late} {
		if !purgeTestKeyExists(e, key) {
			t.Errorf("the refused purge deleted %s", key)
		}
	}
}

// TestGhostshipScuttle_PurgeCountsWhatItDeletedBeforeAFailure pins #1699: a
// purge that failed after deleting the writer's data returned the error
// alone, so nothing said the data was gone. It now says how many objects it
// deleted first.
func TestGhostshipScuttle_PurgeCountsWhatItDeletedBeforeAFailure(t *testing.T) {
	e := newUploadEmulator(t)
	putPurgeTestKeys(t, e, "nas/writers/w1/uploads/u1/manifest.json", "nas/writers/w1/status.json", "nas/fleet/w1/config.yaml")
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The control prefix's listing, after the data is deleted, is refused.
		if r.Method == http.MethodGet && r.URL.Query().Get("prefix") == "nas/fleet/w1/config.yaml" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>Access Denied</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.Error(t, err, out)
	if purgeTestKeyExists(e, "nas/writers/w1/status.json") {
		t.Fatalf("the data wasn't deleted before the failure, so this test checks nothing:\n%s", out)
	}
	if !strings.Contains(out, "Purged 2 object(s)") {
		t.Errorf("the failed purge doesn't say it deleted 2 objects first: %v\n%s", err, out)
	}
}

// TestPurgeS3Keys_DoesNotListTheControlPrefix pins a review finding on #1662:
// purgeS3Keys listed every object under the control prefix to delete two
// keys, so a fleet nested there, with all its chunks, was listed in full. It
// now finds and deletes the two keys, then lists a few objects to name what
// is left.
func TestPurgeS3Keys_DoesNotListTheControlPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	const sample = 11 // the most it lists to name what is left: 10, and one to tell there are more
	_, control, keys := fleetPurgeTargets("nas", "w1")
	putPurgeTestKeys(t, e, keys...)
	var nested []string
	for i := range 30 {
		nested = append(nested, fmt.Sprintf("nas/fleet/w1/writers/inner/uploads/u%02d/manifest.json", i))
	}
	putPurgeTestKeys(t, e, nested...)

	var mu sync.Mutex
	var lists []s3.ListObjectsV2Input
	client := s3.New(e.s3.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(middleware.InitializeMiddlewareFunc("recordList",
				func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (
					middleware.InitializeOutput, middleware.Metadata, error) {
					if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok {
						mu.Lock()
						lists = append(lists, *l)
						mu.Unlock()
					}
					return next.HandleInitialize(ctx, in)
				}), middleware.Before)
		})
	})

	n, left, err := purgeS3Keys(context.Background(), client, e.bucket, control, keys)
	require.NoError(t, err)
	if n != 2 {
		t.Errorf("deleted %d object(s), want the config and its signature", n)
	}
	for _, key := range keys {
		if purgeTestKeyExists(e, key) {
			t.Errorf("the purge left %s", key)
		}
	}
	for _, key := range nested {
		if !purgeTestKeyExists(e, key) {
			t.Errorf("the purge deleted %s", key)
		}
	}
	if len(left) == 0 || len(left) > sample {
		t.Errorf("left = %d key(s), want a sample of at most %d", len(left), sample)
	}
	for _, l := range lists {
		if l.MaxKeys == nil || *l.MaxKeys > sample {
			t.Errorf("listed %s with MaxKeys %v, which reads the whole control prefix", aws.ToString(l.Prefix), l.MaxKeys)
		}
	}
}
