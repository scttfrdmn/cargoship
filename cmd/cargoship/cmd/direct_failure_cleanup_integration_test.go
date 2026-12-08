//go:build integration

package cmd

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putDenyingEndpoint points the CLI at a proxy in front of the emulator that
// answers every PUT of an object whose path ends in suffix with the 403
// AccessDenied S3 returns, and counts them.
func putDenyingEndpoint(t *testing.T, suffix string) *atomic.Int64 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, suffix) {
			denied.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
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
	return &denied
}

// TestUpload_FailedDirectUploadLeavesNothing pins #1338. A failed (not
// interrupted) direct upload deleted nothing: the direct uploader never
// tracked its keys, so cleanup found none and returned before it added the
// partial manifest. Every stored file object and the partial manifest stayed
// in S3, billed, with no final manifest for `delete` to find, while the local
// resume state was deleted.
func TestUpload_FailedDirectUploadLeavesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{}
	for i := 1; i <= 6; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = fmt.Sprintf("cargoship-test direct cleanup %d\n", i)
	}
	src := writeSourceTree(t, files)
	const prefix = "direct-failed-cleanup"
	denied := putDenyingEndpoint(t, "/files/f6.txt")

	_, err := e.upload(t, src, prefix, "--force-direct-upload")
	require.Error(t, err, "a direct upload with a refused PUT must fail")
	require.Positive(t, denied.Load(), "f6.txt's PUT must have been refused")
	assert.Empty(t, e.keys(t, prefix), "a failed direct upload must leave nothing under uploads/<id>/")
}

// partialDeleteEndpoint is a proxy in front of the emulator for cleanup tests
// (#1359). It refuses every PUT of an object whose path ends in putSuffix (403
// AccessDenied), and answers DeleteObjects the way S3 does when it can't
// delete some keys: 200, with an <Error> for each key that ends in one of
// fail's suffixes (the value is the error code), and those objects left in
// place; a key whose code is keptQuietly is left in place and not listed at
// all (#2035 review). It deletes every other key with a plain DeleteObject on
// the emulator.
// It matches DeleteObjects by method and query and keys by suffix, so it
// works for path-style and virtual-hosted requests alike.
type partialDeleteEndpoint struct {
	mu        sync.Mutex
	requested []string // every key a DeleteObjects asked for
	deleted   []string // the keys it deleted
	refused   []string // the keys it answered with an error
}

// keptQuietly is the code by which partialDeleteEndpoint keeps a key and
// lists it neither deleted nor refused.
const keptQuietly = "(kept quietly)"

// refusedRaw and goneRefusedRaw are the codes by which partialDeleteEndpoint
// refuses a key with AccessDenied, writing its key raw, as S3 may: XML reads
// a raw CR as an LF, so the refusal of "Icon\r" reads as one of "Icon\n"
// (#2035 review round 3). By refusedRaw it keeps the key; by goneRefusedRaw
// it deletes it all the same.
const (
	refusedRaw     = "(refused raw)"
	goneRefusedRaw = "(deleted, refused raw)"
)

// newPartialDeleteEndpoint starts the proxy and points the CLI at it.
func newPartialDeleteEndpoint(t *testing.T, e *uploadEmulator, putSuffix string, fail map[string]string) *partialDeleteEndpoint {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	pd := &partialDeleteEndpoint{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, putSuffix):
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>Access Denied</Message></Error>`))
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			pd.deleteObjects(w, r, e, fail)
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return pd
}

func (pd *partialDeleteEndpoint) deleteObjects(w http.ResponseWriter, r *http.Request, e *uploadEmulator, fail map[string]string) {
	var req struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "the test proxy can't read this DeleteObjects body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	pd.mu.Lock()
	defer pd.mu.Unlock()
	for _, o := range req.Objects {
		pd.requested = append(pd.requested, o.Key)
		code := ""
		for suffix, c := range fail {
			if strings.HasSuffix(o.Key, suffix) {
				code = c
			}
		}
		if code == refusedRaw || code == goneRefusedRaw {
			if code == goneRefusedRaw {
				if _, err := e.s3.DeleteObject(r.Context(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(o.Key)}); err != nil {
					http.Error(w, "the test proxy couldn't delete "+o.Key+": "+err.Error(), http.StatusInternalServerError)
					return
				}
				pd.deleted = append(pd.deleted, o.Key)
			}
			pd.refused = append(pd.refused, o.Key)
			body.WriteString("<Error><Key>" + o.Key + "</Key><Code>AccessDenied</Code><Message>refused by the test proxy</Message></Error>")
			continue
		}
		if code == "" {
			_, err := e.s3.DeleteObject(r.Context(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(o.Key)})
			if err == nil {
				pd.deleted = append(pd.deleted, o.Key)
				if !req.Quiet { // as S3 does, each deleted key is listed unless the request is quiet
					body.WriteString("<Deleted><Key>")
					_ = xml.EscapeText(&body, []byte(o.Key))
					body.WriteString("</Key></Deleted>")
				}
				continue
			}
			code = "InternalError"
		}
		if code == keptQuietly {
			continue
		}
		pd.refused = append(pd.refused, o.Key)
		body.WriteString("<Error><Key>")
		_ = xml.EscapeText(&body, []byte(o.Key))
		body.WriteString("</Key><Code>" + code + "</Code><Message>refused by the test proxy</Message></Error>")
	}
	body.WriteString("</DeleteResult>")
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(body.String()))
}

// TestUpload_CleanupReportsObjectsItCouldNotDelete pins the cleanup half of
// #1359. A failed upload's cleanup ignored the per-object errors in a
// DeleteObjects response (S3 answers 200 and lists the keys it couldn't
// delete). So it counted every key it asked for as deleted, said "Cleanup
// complete", and the upload's error didn't say anything was left behind. It
// now counts only the real deletions, names each object it couldn't delete
// with S3's error code, and the upload's error says the cleanup is incomplete.
func TestUpload_CleanupReportsObjectsItCouldNotDelete(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{}
	for i := 1; i <= 6; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = fmt.Sprintf("cargoship-test cleanup delete errors %d\n", i)
	}
	src := writeSourceTree(t, files)
	const prefix = "cleanup-delete-errors"
	pd := newPartialDeleteEndpoint(t, e, "/files/f6.txt", map[string]string{
		"/files/f2.txt": "AccessDenied",
		"/files/f3.txt": "InternalError",
	})

	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--ignore-budget", "--force-direct-upload")
	require.Error(t, err, "a direct upload with a refused PUT must fail")
	require.Len(t, pd.refused, 2, "cleanup must have asked to delete f2.txt and f3.txt: %v", pd.requested)
	require.NotEmpty(t, pd.deleted)

	left := e.keys(t, prefix)
	sort.Strings(left)
	refused := append([]string(nil), pd.refused...)
	sort.Strings(refused)
	assert.Equal(t, refused, left, "only the objects S3 refused to delete are left")

	// The upload's error says the cleanup is incomplete, and names them.
	msg := err.Error()
	assert.Contains(t, msg, "cleanup incomplete", "the upload's error must say objects were left behind")
	for _, k := range pd.refused {
		assert.Contains(t, msg, k)
	}
	assert.Contains(t, msg, "AccessDenied")
	assert.Contains(t, msg, "InternalError")

	// The output counts the real deletions and names each refused object.
	// f6.txt, whose PUT was refused, was never stored: its delete is a no-op,
	// and isn't counted (#2004).
	assert.NotContains(t, out, "Cleanup complete", "objects were left behind")
	never := 0
	for _, k := range pd.deleted {
		if strings.HasSuffix(k, "/files/f6.txt") {
			never++
		}
	}
	require.Equal(t, 1, never, "cleanup still deletes the key it never stored: %v", pd.deleted)
	assert.Contains(t, out, fmt.Sprintf("deleted %d of %d objects", len(pd.deleted)-never, len(pd.requested)-never))
	for _, k := range pd.refused {
		assert.Contains(t, out, k, "each object cleanup couldn't delete is named")
	}
}
