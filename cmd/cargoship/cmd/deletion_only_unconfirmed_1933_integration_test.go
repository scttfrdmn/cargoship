//go:build integration

package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// droppedManifestProxy is a proxy in front of the emulator that stores none
// of a new version's final manifest PUTs (#1933): with status 0 it closes
// each one's connection without forwarding it, as a network that drops the
// request does, and otherwise it answers each with status, as S3 refusing
// the write does. With readsFail, it closes the connection of every GET and
// HEAD of that key too, so the write can't be read back.
type droppedManifestProxy struct {
	url string

	mu    sync.Mutex
	key   string
	puts  int
	reads int
}

func newDroppedManifestProxy(t *testing.T, e *uploadEmulator, prefix string, status int, readsFail bool,
	known ...string) *droppedManifestProxy {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	dp := &droppedManifestProxy{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		dp.mu.Lock()
		if name := key[strings.LastIndex(key, "/")+1:]; r.Method == http.MethodPut && dp.key == "" &&
			newUploadIn(prefix, key, known...) != "" &&
			(name == manifest.ManifestFileNameGZ || name == manifest.EncryptedManifestFileNameGZ) {
			dp.key = key
		}
		broken := dp.key != "" && key == dp.key
		dp.mu.Unlock()
		switch {
		case !broken:
			proxy.ServeHTTP(w, r)
		case r.Method == http.MethodPut:
			dp.mu.Lock()
			dp.puts++
			dp.mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			if status == 0 {
				closeConn(t, w)
				return
			}
			code := "AccessDenied"
			if status == http.StatusNotImplemented {
				code = "NotImplemented" // #3138: a store without conditional writes
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code>` +
				`<Message>cargoship-test 1933: refused</Message></Error>`))
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
			// #3136: every read of the key is counted, one sent on too.
			dp.mu.Lock()
			dp.reads++
			dp.mu.Unlock()
			if readsFail {
				closeConn(t, w)
				return
			}
			proxy.ServeHTTP(w, r)
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	dp.url = srv.URL
	return dp
}

func (dp *droppedManifestProxy) counts() (key string, puts, reads int) {
	dp.mu.Lock()
	defer dp.mu.Unlock()
	return dp.key, dp.puts, dp.reads
}

// deletionTree1933 is a tree of two files, synced once; then b.txt is
// deleted, so the next sync records only that deletion.
func deletionTree1933(t *testing.T) (src string, want map[string]string) {
	t.Helper()
	src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	return src, map[string]string{"a.txt": "cargoship-test a\n"}
}

// TestSync_ADeletionOnlyVersionWhoseWriteFailedSaysWhatIsStored pins #1933
// for sync. A version that records only deletions writes its manifest
// itself, not through the pipeline, and a failed write returned "record
// deletions: <err>" whatever S3 had stored. When S3 stored it and only the
// responses were lost, the sync failed though the version was recorded, and
// when that couldn't be read back it didn't say the version may exist. It
// is settled now as the pipeline's final manifest is (#1622): a stored
// manifest is the version recorded, one that can't be read back may or may
// not be stored, and one that isn't stored says no manifest was written. The
// next sync, on a working network, builds on what is stored.
//
// #3136: nothing at the key says no manifest was written only when S3
// refused each attempt. A write whose connection closed may have reached S3,
// which can still store it, so it may or may not be stored too; the next
// sync, finding only the version before, records the deletions again.
func TestSync_ADeletionOnlyVersionWhoseWriteFailedSaysWhatIsStored(t *testing.T) {
	const (
		recorded = "recorded"
		unknown  = "may be stored"
		pending  = "nothing there yet"
		none     = "not stored"
	)
	for _, c := range []struct {
		name string
		// proxy breaks the deletion-only version's manifest write, and
		// reports whether it stored the manifest and how often the sync
		// read the key back.
		proxy func(t *testing.T, e *uploadEmulator, prefix, v1 string) (endpoint string, counts func() (bool, int))
		want  string
	}{
		{"the stored manifest is read back", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			lp := newLostManifestProxy(t, e, prefix, false, v1)
			return lp.url, func() (bool, int) { _, _, stored, reads := lp.counts(); return stored, reads }
		}, recorded},
		{"the stored manifest can't be read back", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			lp := newLostManifestProxy(t, e, prefix, true, v1)
			return lp.url, func() (bool, int) { _, _, stored, reads := lp.counts(); return stored, reads }
		}, unknown},
		{"the connection closes, nothing is stored", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			dp := newDroppedManifestProxy(t, e, prefix, 0, false, v1)
			return dp.url, func() (bool, int) { _, _, reads := dp.counts(); return false, reads }
		}, pending},
		// S3 refused the write, so it isn't read back: a writer that may
		// not read its manifests would otherwise say it may be stored.
		{"S3 refuses the write", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			dp := newDroppedManifestProxy(t, e, prefix, http.StatusForbidden, true, v1)
			return dp.url, func() (bool, int) { _, _, reads := dp.counts(); return false, reads }
		}, none},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "deletion-only-1933"
			src, want := deletionTree1933(t)
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			v1 := ids[0]

			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			endpoint, counts := c.proxy(t, e, prefix, v1)
			t.Setenv("AWS_ENDPOINT_URL", endpoint)
			err := runSyncCmd(t, e, src, prefix, "--track-deletes")
			stored, reads := counts()
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			after := syncUploadIDs(t, e, prefix)
			switch c.want {
			case recorded:
				require.True(t, stored, "the proxy must have stored the version's manifest")
				assert.NoError(t, err, "the version is recorded: its manifest is stored, and it is this sync's")
				require.Len(t, after, 2)
			case unknown:
				require.True(t, stored, "the proxy must have stored the version's manifest")
				require.Error(t, err, "a sync that can't tell whether its version is recorded must fail")
				t.Log(err)
				assert.Positive(t, reads, "the sync must have tried to read its manifest back")
				require.Len(t, after, 2)
				v2 := after[0]
				if v2 == v1 {
					v2 = after[1]
				}
				assert.Contains(t, err.Error(), "may or may not be stored")
				assert.Contains(t, err.Error(), "Run sync again: if the manifest is stored, it finds upload "+
					v2+" as the newest version; if not, it records the deletions again")
				assert.NotContains(t, err.Error(), "no manifest was written", "the manifest may be stored")
				assert.Equal(t, ExitError, ExitCode(err))
			case pending:
				require.Error(t, err, "a sync whose version may yet be stored must fail")
				t.Log(err)
				assert.Positive(t, reads, "the sync must have read its manifest's key back")
				assert.Contains(t, err.Error(), "may or may not be stored")
				assert.Contains(t, err.Error(), "may yet appear")
				assert.Contains(t, err.Error(), "Run sync again: if the manifest is stored, it finds upload ")
				assert.NotContains(t, err.Error(), "no manifest was written", "the manifest may yet be stored")
				assert.Equal(t, ExitError, ExitCode(err))
				assert.Equal(t, []string{v1}, after, "the proxy stored nothing")
			case none:
				require.Error(t, err)
				t.Log(err)
				assert.Contains(t, err.Error(), "no manifest was written, so the deletions aren't recorded")
				assert.NotContains(t, err.Error(), "may or may not be stored")
				assert.Equal(t, ExitError, ExitCode(err))
				assert.Equal(t, []string{v1}, after, "nothing may be recorded")
				if strings.Contains(c.name, "refuses") {
					assert.Zero(t, reads, "a write S3 refused stored nothing, so it isn't read back")
				}
			}

			// The next sync, on a working network, builds on what is stored:
			// it records the deletion once, and the dataset restores without
			// b.txt.
			require.NoError(t, runSyncCmd(t, e, src, prefix, "--track-deletes"))
			final := syncUploadIDs(t, e, prefix)
			assert.Len(t, final, 2, "the deletion must be recorded once")
			if c.want == recorded || c.want == unknown {
				assert.Equal(t, after, final, "the next sync has nothing new to record")
			}
			versions := deletionTestVersions(t, e, prefix)
			require.Len(t, versions, 2)
			assert.Equal(t, v1, versions[1].PreviousManifestID)
			assert.Equal(t, []string{"a.txt"}, effectivePaths(t, e, prefix, versions[1]), "latest must not bring b.txt back")
			assertDatasetRestores(t, e, prefix, want)
		})
	}
}

// TestSyncJSON_ADeletionOnlyVersionThatMayBeStoredNamesIt pins #1933 review
// (N1): sync --json names the upload of a deletion-only version whose
// manifest may be stored, as it names a failed pipeline version's (#1279),
// so a caller can find it. Its upload_id was empty.
func TestSyncJSON_ADeletionOnlyVersionThatMayBeStoredNamesIt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "deletion-only-json-1933"
	dest := "s3://" + e.bucket + "/" + prefix
	src, _ := deletionTree1933(t)
	v1, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--track-deletes")
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))

	lp := newLostManifestProxy(t, e, prefix, true, v1.UploadID)
	t.Setenv("AWS_ENDPOINT_URL", lp.url)
	r, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--track-deletes")
	key, _, stored, reads := lp.counts()
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	require.True(t, stored, "the proxy must have stored the version's manifest")
	require.Positive(t, reads, "the sync must have tried to read its manifest back")
	require.Error(t, err)
	require.Contains(t, err.Error(), "may or may not be stored")
	v2 := newUploadIn(prefix, key, v1.UploadID)
	require.NotEmpty(t, v2)
	assert.Equal(t, v2, r.UploadID, "--json must name the version that may be stored")
}

// TestRunOneSync_ADeletionOnlyVersionThatMayBeStoredIsReported pins #1933
// for an agent cycle. A deletion-only cycle whose manifest write failed
// returned no result, only "record deletions: <err>", so nothing told that
// its version may exist. It returns the result a pipeline cycle whose final
// manifest may be stored returns (#1622): the upload, failed, with the
// error that says so. The cache isn't moved onto it, nor is the writer's
// last scan recorded (#1639), and the next cycle, which reads S3, builds on
// it.
func TestRunOneSync_ADeletionOnlyVersionThatMayBeStoredIsReported(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src, _ := deletionTree1933(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		trackDeletes: true, manifestCache: store}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	scanned, ok, err := store.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok, "the first cycle records its scan")

	lp := newLostManifestProxy(t, e, p.prefix, true, v1)
	broken := p
	broken.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(lp.url) })
	res, err := runOneSync(ctx, broken)
	key, _, stored, reads := lp.counts()
	require.True(t, stored, "the proxy must have stored the version's manifest")
	require.Positive(t, reads, "the cycle must have tried to read its manifest back")
	v2 := newUploadIn(p.prefix, key, v1)
	require.NotEmpty(t, v2)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "may or may not be stored")
	require.NotNil(t, res, "a cycle whose version may exist must say which")
	require.NotNil(t, res.Result)
	assert.Equal(t, v2, res.Result.UploadID)
	assert.False(t, res.Result.Success)
	if u := unconfirmedManifest(res.Result); assert.NotNil(t, u, "its result must carry the unconfirmed manifest") {
		assert.Equal(t, key, u.Key)
	}
	assert.Equal(t, v1, res.PrevUploadID)
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	cached, err := store.Load(cacheKeyFor(p), 0)
	require.NoError(t, err)
	assert.Equal(t, v1, cached.UploadID, "the cache must not move onto a version that may not exist")
	last, ok, err := store.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, scanned, last, "a cycle whose version may not exist records no scan (#1639)")

	next, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, next.NoChanges, "the next cycle builds on the stored version, which recorded the deletion")
	assert.Equal(t, v2, next.PrevUploadID)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2)
}

// TestGhostshipRun_ADeletionOnlyVersionThatMayBeStoredIsInTheHeartbeat pins
// #1933 for the agent's heartbeat: the cycle's last_error says its version
// may or may not be stored, as a pipeline cycle's does (#1622), not only
// "record deletions: <err>".
func TestGhostshipRun_ADeletionOnlyVersionThatMayBeStoredIsInTheHeartbeat(t *testing.T) {
	e := newUploadEmulator(t)
	const name = "deletion-only-heartbeat-1933"
	src, _ := deletionTree1933(t)
	out, err := ghostshipCycle1854(t, e, src, name, "--track-deletes")
	require.NoError(t, err, out)
	prefix := pipeline.WriterPrefix(name, "w1")
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))

	lp := newLostManifestProxy(t, e, prefix, true, vs[0].UploadID)
	t.Setenv("AWS_ENDPOINT_URL", lp.url)
	out, err = ghostshipCycle1854(t, e, src, name, "--track-deletes")
	require.Error(t, err, out)
	_, _, stored, reads := lp.counts()
	require.True(t, stored, "the proxy must have stored the version's manifest:\n%s", out)
	require.Positive(t, reads, "the cycle must have tried to read its manifest back")
	assert.Contains(t, out, "may or may not be stored")
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
	require.NoError(t, err)
	require.True(t, found, "the cycle must write a heartbeat")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK)
	assert.Contains(t, st.Sources[0].LastError, "may or may not be stored")
}

// TestGhostshipRun_ADeletionOnlyVersionThatMayBeStoredKeepsItsModeWarning
// pins #1933's test 3. A deletion-only cycle with --encrypt-manifest on a
// dataset whose manifests are plaintext gives the dataset an encrypted
// manifest, which prune refuses from then on, and says so (#1888). When its
// manifest may be stored, the version may exist, so the cycle logs the
// warning at WARN with its failure, and the heartbeat carries it (#1854),
// as the latest cycle's alone (#1889 item 7). A cycle that returned no
// result lost it. When no manifest is stored, as when S3 refuses the write,
// no version exists, so nothing is mixed: the cycle returns no result, and
// neither the log nor the heartbeat warns (#1933 review, N2). A write whose
// connection closed may yet be stored, though nothing is there when it is
// read back, so it warns as a stored one does (#3136).
func TestGhostshipRun_ADeletionOnlyVersionThatMayBeStoredKeepsItsModeWarning(t *testing.T) {
	for _, c := range []struct {
		name string
		// proxy breaks the cycle's manifest write, and reports whether it
		// did and how often the cycle read the key back.
		proxy func(t *testing.T, e *uploadEmulator, prefix, v1 string) (endpoint string, counts func() (bool, int))
		// stored is whether the manifest may be stored.
		stored bool
	}{
		{"the stored manifest can't be read back", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			lp := newLostManifestProxy(t, e, prefix, true, v1)
			return lp.url, func() (bool, int) { _, _, stored, reads := lp.counts(); return stored, reads }
		}, true},
		{"the connection closes", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			dp := newDroppedManifestProxy(t, e, prefix, 0, false, v1)
			return dp.url, func() (bool, int) { _, puts, reads := dp.counts(); return puts > 0, reads }
		}, true},
		{"S3 refuses the write", func(t *testing.T, e *uploadEmulator, prefix, v1 string) (string, func() (bool, int)) {
			dp := newDroppedManifestProxy(t, e, prefix, http.StatusForbidden, false, v1)
			return dp.url, func() (bool, int) { _, puts, reads := dp.counts(); return puts > 0, reads }
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			const name = "deletion-only-modewarn-1933"
			src, _ := deletionTree1933(t)
			out, err := ghostshipCycle1854(t, e, src, name, "--track-deletes")
			require.NoError(t, err, out)
			prefix := pipeline.WriterPrefix(name, "w1")
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 1)
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))

			endpoint, counts := c.proxy(t, e, prefix, vs[0].UploadID)
			t.Setenv("AWS_ENDPOINT_URL", endpoint)
			out, err = ghostshipCycle1854(t, e, src, name, "--track-deletes", "--kms-key-id", key, "--encrypt-manifest")
			require.Error(t, err, out)
			broke, reads := counts()
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
			require.NoError(t, err)
			require.True(t, found, "the cycle must write a heartbeat")
			require.Len(t, st.Sources, 1)
			assert.False(t, st.Sources[0].OK)
			if !c.stored {
				require.True(t, broke, "the proxy must have broken the version's manifest write:\n%s", out)
				require.Contains(t, out, "no manifest was written")
				assert.NotContains(t, out, "may or may not be stored")
				assert.Empty(t, logLine1854(out, "transfer mode"), "no version exists, so nothing is mixed:\n%s", out)
				assert.Contains(t, st.Sources[0].LastError, "no manifest was written")
				assert.Empty(t, st.Sources[0].Warning, "no version exists, so nothing is mixed")
				assert.Len(t, deletionTestVersions(t, e, prefix), 1, "nothing may be recorded")
				return
			}
			require.True(t, broke, "the proxy must have stored the version's encrypted manifest:\n%s", out)
			require.Positive(t, reads, "the cycle must have tried to read its manifest back")
			require.Contains(t, out, "may or may not be stored")
			if line := logLine1854(out, "transfer mode"); assert.NotEmpty(t, line, "the failed cycle must log the warning:\n%s", out) {
				assert.Contains(t, line, "level=WARN")
				assert.Contains(t, line, "warning="+strconv.Quote(encryptPruneText1888))
			}
			assert.Contains(t, st.Sources[0].LastError, "may or may not be stored")
			assert.Equal(t, encryptPruneText1888, st.Sources[0].Warning, "the heartbeat must carry it, alone")
		})
	}
}
