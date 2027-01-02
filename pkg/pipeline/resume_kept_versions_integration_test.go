//go:build integration

package pipeline

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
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

// directManifest2381 is the manifest of direct upload id under prefix of one
// file per key of keys, recorded at that key.
func directManifest2381(t *testing.T, f *modeFixture, prefix, id string, keys ...string) *manifest.Builder {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", f.bucket, prefix, f.region)
	require.NoError(t, err)
	now := time.Now()
	for i, k := range keys {
		p := fmt.Sprintf("/src/f%d.txt", i)
		b.AddFile(manifest.FileEntry{Path: p, Size: 1, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: k, Size: 1, ModTime: now, Mode: 0o600, ETag: "e"})
	}
	return b
}

// getCounter2381 records the key of each GetObject of bucket it passes on,
// in either addressing style (requestObjectKey): taken as path-style alone,
// real S3's virtual-hosted keys lost their first segment (#2602).
type getCounter2381 struct {
	next   http.RoundTripper
	bucket string
	mu     sync.Mutex
	got    []string
}

func (g *getCounter2381) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "" {
		g.mu.Lock()
		g.got = append(g.got, requestObjectKey(r, g.bucket))
		g.mu.Unlock()
	}
	return g.next.RoundTrip(r)
}

func (g *getCounter2381) keys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.got)
}

// put2381 stores body at key in f's bucket.
func put2381(t *testing.T, f *modeFixture, key string, body []byte) {
	t.Helper()
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// TestReadDatasetNames pins what a resume reads of the other uploads of its
// dataset (#2381): the keys each final and partial manifest under the
// prefix names, by the uploads that name them, but those of the upload it
// resumes, as `cargoship delete` counts them (#1432). A manifest it can't
// read, or one stored under another upload's ID, is an error: what it names
// is unknown.
func TestReadDatasetNames(t *testing.T) {
	f := newModeFixture(t)
	prefix := fmt.Sprintf("dataset-names-2381-%d", time.Now().UnixNano())
	a, b, c := "20261214-00000000000000aa", "20261214-00000000000000bb", "20261214-00000000000000cc"
	aFile := manifest.UploadKey(prefix, a, "files/a.txt")
	aOther := manifest.UploadKey(prefix, a, "files/other.txt")
	bOwn := manifest.UploadKey(prefix, b, "files/b.txt")
	own := manifest.UploadKey(prefix, a, "files/own.txt")

	// B, a version prune compacted, names a file A stored, and its own.
	require.NoError(t, directManifest2381(t, f, prefix, b, aFile, bOwn).Finalize().UploadToS3(f.ctx, f.plain, true))
	// C, interrupted, names A's other file in its partial manifest.
	snap, err := directManifest2381(t, f, prefix, c, aOther).SnapshotJSON()
	require.NoError(t, err)
	partial, err := snap.Compressed()
	require.NoError(t, err)
	put2381(t, f, manifest.UploadKey(prefix, c, manifest.PartialManifestFileNameGZ), partial)
	// A's own manifest, which the resume just stored, is left out.
	require.NoError(t, directManifest2381(t, f, prefix, a, own).Finalize().UploadToS3(f.ctx, f.plain, true))

	named, err := readDatasetNames(f.ctx, f.plain, nil, f.bucket, prefix, a)
	require.NoError(t, err)
	assert.Equal(t, []string{b}, named[aFile])
	assert.Equal(t, []string{c}, named[aOther], "an interrupted upload's partial manifest names what it stored")
	assert.NotContains(t, named, own, "the resumed upload's own manifest isn't another's")
	// Review: only what is under the resumed upload's roots is kept.
	assert.NotContains(t, named, bOwn, "B's own object isn't under A's root")
	for k := range named {
		assert.True(t, underUpload(k, a), "%s is under a root of A's", k)
	}

	// Review: each manifest is read in the form its listing found it in, one
	// GET each, not after GETs of the four encrypted names.
	wantGets := []string{manifest.UploadKey(prefix, b, manifest.ManifestFileNameGZ),
		manifest.UploadKey(prefix, c, manifest.PartialManifestFileNameGZ)}
	gets := &getCounter2381{next: http.DefaultTransport, bucket: f.bucket}
	_, err = readDatasetNames(f.ctx, f.client(gets), nil, f.bucket, prefix, a)
	require.NoError(t, err)
	assert.ElementsMatch(t, wantGets, gets.keys())
	if substrateURL != "" {
		// #2602: and on the emulator in real S3's style, virtual-hosted,
		// whose keys the counter took the first segment off.
		endpoint, dial := virtualHostedEmulator(t)
		gets = &getCounter2381{next: dial, bucket: f.bucket}
		vh := s3.NewFromConfig(f.cfg, func(o *s3.Options) {
			o.BaseEndpoint, o.UsePathStyle = aws.String(endpoint), false
			o.HTTPClient = &http.Client{Transport: gets}
		})
		_, err = readDatasetNames(f.ctx, vh, nil, f.bucket, prefix, a)
		require.NoError(t, err)
		assert.ElementsMatch(t, wantGets, gets.keys(), "virtual-hosted")
	}

	t.Run("a manifest it can't read", func(t *testing.T) {
		bad := "20261214-00000000000000dd"
		put2381(t, f, manifest.UploadKey(prefix, bad, manifest.ManifestFileNameGZ), []byte("not a manifest"))
		t.Cleanup(func() {
			_, _ = f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket),
				Key: aws.String(manifest.UploadKey(prefix, bad, manifest.ManifestFileNameGZ))})
		})
		_, err := readDatasetNames(f.ctx, f.plain, nil, f.bucket, prefix, a)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read the manifest of upload "+bad+": ")
	})

	t.Run("a partial manifest of another upload's ID", func(t *testing.T) {
		moved := "20261214-00000000000000ee"
		put2381(t, f, manifest.UploadKey(prefix, moved, manifest.PartialManifestFileNameGZ), partial) // C's
		t.Cleanup(func() {
			_, _ = f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket),
				Key: aws.String(manifest.UploadKey(prefix, moved, manifest.PartialManifestFileNameGZ))})
		})
		_, err := readDatasetNames(f.ctx, f.plain, nil, f.bucket, prefix, a)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read the partial manifest of upload "+moved+": ")
	})
}

// failFirstGet2381 answers the first GetObject of key with AccessDenied,
// and passes on every other request, counting the GETs of key.
type failFirstGet2381 struct {
	next http.RoundTripper
	key  string
	mu   sync.Mutex
	gets int
}

func (f *failFirstGet2381) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+f.key) {
		return f.next.RoundTrip(r)
	}
	f.mu.Lock()
	f.gets++
	first := f.gets == 1
	f.mu.Unlock()
	if !first {
		return f.next.RoundTrip(r)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>denied once</Message></Error>`
	return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Request: r,
		Header:        http.Header{"Content-Type": []string{"application/xml"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body))}, nil
}

// TestDatasetNames_KeepsOnlyWhatAReadFound pins #2381 review round 2: what
// other uploads' manifests name is read once and kept, and a read that
// fails isn't kept. The read was made once (sync.Once), failure and all, so
// one that failed as the resume started, which it only warns of, left its
// sweep, hours later, keeping everything it would take, unasked again.
func TestDatasetNames_KeepsOnlyWhatAReadFound(t *testing.T) {
	f := newModeFixture(t)
	prefix := fmt.Sprintf("dataset-names-once-2381-%d", time.Now().UnixNano())
	a, b := "20261214-00000000000000aa", "20261214-00000000000000bb"
	aFile := manifest.UploadKey(prefix, a, "files/a.txt")
	require.NoError(t, directManifest2381(t, f, prefix, b, aFile).Finalize().UploadToS3(f.ctx, f.plain, true))
	rt := &failFirstGet2381{next: http.DefaultTransport, key: manifest.UploadKey(prefix, b, manifest.ManifestFileNameGZ)}
	names := datasetNames(f.client(rt), nil, f.bucket, prefix, a)

	_, err := names(f.ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AccessDenied")
	for range 2 {
		named, err := names(f.ctx)
		require.NoError(t, err, "a read that failed is made again")
		assert.Equal(t, []string{b}, named[aFile])
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	assert.Equal(t, 2, rt.gets, "one that succeeded is kept")
}
