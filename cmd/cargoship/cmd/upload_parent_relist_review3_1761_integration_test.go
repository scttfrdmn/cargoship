//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// staleRootList is a proxy in front of the emulator that answers each LIST
// of upload id's uploads/<id>/ with objects, the upload's objects as they were
// listed before a `cargoship balance --execute`, until the upload's manifest
// is first read: the version was listed before the rebalance, and its
// manifest read after it (#1761 review round 3). Everything else, and every
// request after that read, goes to the emulator, but for a LIST of
// uploads/<id>/ after the read, which failAfter, unless 0, is the status
// of (503 SlowDown). afterRead, when set, runs once, after the first read of
// the manifest is answered (#1796), and rewrites counts it. readETag, when
// set, is the ETag header each read of the manifest is answered with, given
// the one stored: "" sends none, as a proxy or an S3-compatible store may
// (#1796 review).
type staleRootList struct {
	url                             string
	stale, passed, failed, rewrites atomic.Int32
	afterRead                       func()
	readETag                        func(stored string) string
	once                            sync.Once
}

func newStaleRootList(t *testing.T, e *uploadEmulator, prefix, id string, objects []types.Object,
	failAfter int) *staleRootList {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	root := manifest.UploadsPrefix(prefix) + id + "/"
	body := listBucketResult(t, e.bucket, root, objects)
	var mu sync.Mutex
	read := false
	sl := &staleRootList{}
	proxy.ModifyResponse = func(resp *http.Response) error {
		r := resp.Request
		if sl.readETag != nil && r.Method == http.MethodGet &&
			strings.TrimPrefix(r.URL.Path, "/"+e.bucket) == "/"+root+manifest.ManifestFileNameGZ {
			etag := sl.readETag(resp.Header.Get("ETag"))
			resp.Header.Del("ETag")
			if etag != "" {
				resp.Header.Set("ETag", etag)
			}
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/"+e.bucket)
		mu.Lock()
		manifestRead := r.Method == http.MethodGet && key == "/"+root+manifest.ManifestFileNameGZ
		if manifestRead {
			read = true
		}
		stale := !read && r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" &&
			r.URL.Query().Get("prefix") == root
		mu.Unlock()
		if stale {
			sl.stale.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(body)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("prefix") == root {
			if failAfter != 0 {
				sl.failed.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(failAfter)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code>`+
					`<Message>cargoship-test 1761 r3</Message></Error>`)
				return
			}
			sl.passed.Add(1)
		}
		proxy.ServeHTTP(w, r)
		if manifestRead && sl.afterRead != nil {
			sl.once.Do(func() {
				sl.afterRead()
				sl.rewrites.Add(1)
			})
		}
	}))
	t.Cleanup(srv.Close)
	sl.url = srv.URL
	return sl
}

// listBucketResult is S3's ListObjectsV2 answer for objects under prefix.
func listBucketResult(t *testing.T, bucket, prefix string, objects []types.Object) []byte {
	t.Helper()
	esc := func(s string) string {
		var b bytes.Buffer
		require.NoError(t, xml.EscapeText(&b, []byte(s)))
		return b.String()
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
		`<Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>`,
		esc(bucket), esc(prefix), len(objects))
	for _, o := range objects {
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><ETag>%s</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Contents>`,
			esc(aws.ToString(o.Key)), esc(aws.ToString(o.ETag)), aws.ToInt64(o.Size))
	}
	b.WriteString(`</ListBucketResult>`)
	return b.Bytes()
}

// listRoot returns the objects under upload id's uploads/<id>/, as stored now.
func listRoot(t *testing.T, e *uploadEmulator, prefix, id string) []types.Object {
	t.Helper()
	out, err := e.s3.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(manifest.UploadsPrefix(prefix) + id + "/")})
	require.NoError(t, err)
	require.False(t, aws.ToBool(out.IsTruncated))
	return out.Contents
}

// rootKeys returns the keys of objects, with their ETags.
func rootKeys(objects []types.Object) map[string]string {
	keys := map[string]string{}
	for _, o := range objects {
		keys[aws.ToString(o.Key)] = aws.ToString(o.ETag)
	}
	return keys
}

// TestUpload_IncrementalListedBeforeARebalanceRecordsTheVersion pins #1761's
// review round 3, item 1, end to end. The version an `upload --incremental`
// builds on is listed (its snapshot, #1562), then its manifest is read, to
// check its data objects (#1746). A `cargoship balance --execute` between
// the two leaves a manifest naming chunks the listing doesn't hold. The
// version was listed again then, and the second listing accepted it, but the
// snapshot kept the first: just before the manifest was written, the chunk
// the rebalance vacated was missing from the version, and the upload was
// refused as one whose version had "lost 1 of its 2 objects". The second
// listing is the snapshot now, so the upload records the version, and it
// restores.
func TestUpload_IncrementalListedBeforeARebalanceRecordsTheVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "incr-listed-before-rebalance-r3-1761"
	var before []types.Object
	src, want, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
	sl := newStaleRootList(t, e, prefix, v1, before, 0)
	endpointFor1625(t, sl.url)

	body := "cargoship-test 1761 r3 f000, version two\n"
	touchFile(t, src, "f000.dat", body, time.Now().Add(-time.Hour))
	want["f000.dat"] = body
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
	require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
	require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
	require.NoError(t, err, "the version was rebalanced, not deleted:\n%s", out)
	v2 := e.newUploadID(t, prefix, v1)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
	require.NoError(t, err, "the version is recorded")
	assert.Equal(t, v1, m.PreviousManifestID, "on the rebalanced version")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, want)
}

// TestResumedParent_ListedBeforeARebalanceKeepsTheSecondListing is item 1 for
// a resume with no snapshot of the version it builds on (#1761 review round
// 2): the check takes one, and saves it for a resume after this one
// (TakenByResume). It is the listing that accepted the version, so the check
// at the manifest's write passes, and a later resume compares with it.
func TestResumedParent_ListedBeforeARebalanceKeepsTheSecondListing(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	const prefix = "resume-listed-before-rebalance-r3-1761"
	var before []types.Object
	_, _, v1, _ := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
	after := rootKeys(listRoot(t, e, prefix, v1))
	require.NotEqual(t, rootKeys(before), after, "the rebalance changed the version's objects")
	sl := newStaleRootList(t, e, prefix, v1, before, 0)
	client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(sl.url),
		Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })

	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	state := &resume.UploadState{UploadID: id, Bucket: e.bucket, Prefix: prefix, StartTime: time.Now(),
		Settings: &resume.UploadSettings{PreviousUploadID: v1}}
	require.NoError(t, resume.SaveState(state))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	p, err := resumedParent(ctx, io.Discard, client, nil, state, nil)
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read")
	assert.Equal(t, after, p.objects, "the snapshot is the listing that accepted the version")
	assert.NoError(t, p.verify(ctx), "the check at the manifest's write passes")
	snap, err := resume.LoadParentSnapshot(id)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.True(t, snap.TakenByResume)
	assert.Equal(t, after, snap.Objects, "and is what a later resume compares with")
}

// TestCheckIncrementalParentData_ARelistThatFailsRefuses pins #1761's review
// round 3, nit 6(a): when the version's stored manifest names objects its
// listing doesn't hold, it is listed again before it is judged, and a second
// listing that fails refuses the upload: the version can't be shown to hold
// its data. No test failed the second listing, so returning nil there passed.
func TestCheckIncrementalParentData_ARelistThatFailsRefuses(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	const prefix = "incr-relist-fails-r3-1761"
	var before []types.Object
	_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
	local, err := manifest.LoadManifestFromFile(prev)
	require.NoError(t, err)
	sl := newStaleRootList(t, e, prefix, v1, before, http.StatusServiceUnavailable)
	client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(sl.url),
		Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true; o.RetryMaxAttempts = 1 })
	listed, err := incrementalParent(ctx, io.Discard, client, e.bucket, prefix, v1, parentRole{})
	require.NoError(t, err)
	require.NotNil(t, listed)

	store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
	err = checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local, storedVersion(store, v1, false))
	require.Positive(t, sl.failed.Load(), "the version was never listed again")
	require.Error(t, err, "a version that can't be listed again can't be shown to hold its data")
	t.Log(err)
	assert.ErrorContains(t, err, "list the version this upload builds on (upload "+v1+", --prev-manifest) again")
}
