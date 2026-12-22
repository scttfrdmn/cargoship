//go:build integration

package cmd

import (
	"context"
	"maps"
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

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headProxy2638 fronts the emulator for the commands the test runs, and
// counts each HEAD of each key in e's bucket. fail, when not nil, is asked
// of each with its count (1 for the first): true answers it 500, which never
// reaches the emulator. edit, when not nil, may change the headers of the
// emulator's answer. It returns the count of key's HEADs so far.
func (e *uploadEmulator) headProxy2638(t *testing.T, fail func(key string, n int) bool,
	edit func(key string, n int, h http.Header)) func(key string) int {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	heads := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/"+e.bucket+"/")
		if r.Method != http.MethodHead || !ok {
			rp.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		heads[key]++
		n := heads[key]
		mu.Unlock()
		if fail != nil && fail(key, n) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rec := httptest.NewRecorder()
		rp.ServeHTTP(rec, r)
		maps.Copy(w.Header(), rec.Header())
		if edit != nil {
			edit(key, n, w.Header())
		}
		w.WriteHeader(rec.Code)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	return func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return heads[key]
	}
}

// storedOver2638 stores v2's one data object, c.txt's, again outside KMS,
// after its manifest, as TestPrune_RefusesUpFrontAKeyItCantShow does: a read
// refuses the chain, and --trust-plaintext-manifest lets v2 through. It
// returns the object's key.
func (e *uploadEmulator) storedOver2638(t *testing.T, prefix string, v2 *manifest.Manifest) string {
	t.Helper()
	own := namedDataKeys2614(v2, prefix)
	require.Len(t, own, 1, "v2 holds c.txt alone")
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	time.Sleep(time.Until(aws.ToTime(head.LastModified).Add(1100 * time.Millisecond)))
	e.putObject(t, own[0], "cargoship-test 2638 stored over")
	return own[0]
}

// TestPrune_ATrustedCompactionRefusesAKeyItFailedToFind pins the #2638
// review, round 6, 2: of a chain --trust-plaintext-manifest let a version of
// through, whose manifest is under a KMS key, prune stored the compaction
// with SSE-S3 on any failure to find the key of its data, as it does when
// that key can't be shown. A HEAD S3 answered 500 (or throttled, or a run
// cancelled) shows nothing, and the compaction was stored, exit 0. Prune
// refuses now, exit 1, with nothing changed, and names the failure.
func TestPrune_ATrustedCompactionRefusesAKeyItFailedToFind(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "trusted-key-failed-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	over := e.storedOver2638(t, prefix, v2)
	before := e.keys(t, prefix)
	// The chain's judgment HEADs the object first; each HEAD after it fails.
	heads := e.headProxy2638(t, func(k string, n int) bool { return k == over && n > 1 }, nil)

	out, err := e.prune2614(t, prefix, v1.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	t.Logf("HEADs of %s: %d", over, heads(over))
	require.Error(t, err, "a failed HEAD shows nothing of the key, and the compaction was stored:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "refusing to prune dataset "+v1.DatasetID+", so nothing was changed")
	assert.ErrorContains(t, err, "can't be told")
	assert.ErrorContains(t, err, "HEAD s3://"+e.bucket+"/"+over)
	assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, v2.UploadID), "v2's manifest as it was")
}

// TestPrune_StoresTheCompactionOfAnSSES3ManifestWithSSES3 pins the #2638
// review, round 6, 3: the compaction of a chain with no data under a KMS key
// is stored as its manifest is, and prune asked S3 for no encryption when
// that is SSE-S3 (StoredSSEOf), so it was stored as the bucket stores
// objects by default, under that default's KMS key when it has one. It asks
// for SSE-S3 now, as the backup and an undo do.
func TestPrune_StoresTheCompactionOfAnSSES3ManifestWithSSES3(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "compaction-sse-s3-2638"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2638 sse-s3 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2638 sse-s3 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head := vs[0]
	if head.PreviousManifestID == "" {
		head = vs[1]
	}
	current := manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ)
	h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(current)})
	require.NoError(t, err)
	require.Equal(t, types.ServerSideEncryptionAes256, h.ServerSideEncryption, "S3 reports the manifest under SSE-S3")

	var asked atomic.Value
	compactionHook(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") == "" &&
			strings.HasSuffix(r.URL.Path, "/"+current)
	}, true, func(r *http.Request) {
		asked.Store(r.Header.Get("X-Amz-Server-Side-Encryption"))
	})
	out, err := e.prune2614(t, prefix, head.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.Equal(t, string(types.ServerSideEncryptionAes256), asked.Load(),
		"the compaction asks for SSE-S3, as its manifest was stored, not for the bucket's default")
}

// TestPrune_TakesAKeyIDAndItsARNAsOneKey pins the #2638 review, round 6, 4:
// storedSSE compared the key the compaction's data was found under with the
// key its HEAD reports by string, where the guard compares keys by
// encryption.SameKey. A store that reports a key by its ARN once and by its
// bare ID once had prune refuse a dataset stored under one key, as stored
// again since. It is one key now, and the compaction is stored under it.
func TestPrune_TakesAKeyIDAndItsARNAsOneKey(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "compaction-key-id-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	own := namedDataKeys2614(v2, prefix)
	require.Len(t, own, 1, "v2 holds c.txt alone")
	const header = "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"
	var on atomic.Bool
	var bare atomic.Int32
	on.Store(true)
	e.headProxy2638(t, nil, func(k string, n int, h http.Header) {
		// Every other HEAD of v2's object reports the key by its bare ID.
		if arn := h.Get(header); on.Load() && k == own[0] && n%2 == 0 && strings.Contains(arn, ":key/") {
			h.Set(header, arn[strings.LastIndex(arn, "/")+1:])
			bare.Add(1)
		}
	})

	out, err := e.prune2614(t, prefix, v1.DatasetID)
	on.Store(false)
	t.Log(out)
	require.Positive(t, bare.Load(), "a HEAD of v2's object reported the bare key ID")
	require.NoError(t, err, "an ARN and its key ID are one key:\n%s", out)
	require.Contains(t, out, "Compacted upload")
	got := e.manifestSSEKey(t, prefix, v2.UploadID)
	assert.True(t, encryption.SameKey(key, got), "under the key of its data, %s, not %s", key, got)
}

// TestPrune_JudgesEachChainOnceARun pins the #2638 review, round 6, 5: prune
// judged the chain of a version it compacts with a fresh guard as it judged
// the kept versions, again as it found how to store the compaction, and a
// third time as the compaction read the chain again, and each HEADed what
// the one before had: a version cost three times the HEAD or two the help
// says. The compaction reuses the judgment of a chain it reads again as the
// same manifest objects, by ETag.
func TestPrune_JudgesEachChainOnceARun(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "judged-once-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	own := namedDataKeys2614(v2, prefix)
	require.Len(t, own, 1, "v2 holds c.txt alone")
	heads := e.headProxy2638(t, nil, nil)

	out, err := e.prune2614(t, prefix, v1.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	t.Logf("HEADs of %s: %d", own[0], heads(own[0]))
	// The #2638 review, round 7, 1: the search for the compaction's key is
	// made again before it stores, HEADing what it names again.
	assert.LessOrEqual(t, heads(own[0]), 5, "v2's object is HEADed by one judgment of the chain, a search for "+
		"the compaction's key before it plans and again before it stores, and as the compaction's key is read "+
		"before it plans and before it stores")
}
