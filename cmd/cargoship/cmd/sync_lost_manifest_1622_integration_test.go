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

// lostManifestProxy is a proxy in front of the emulator that loses the
// response to a new version's final manifest PUT (#1622), an encrypted one's
// too (#1854). It forwards the
// first such PUT, so S3 stores the manifest, then closes the connection
// before the response; each retry's connection it closes without forwarding.
// With readsFail, it closes the connection of every GET and HEAD of that key
// too, so the sync can't read back what is stored.
type lostManifestProxy struct {
	url       string
	readsFail bool

	mu     sync.Mutex
	key    string // the manifest key it broke
	puts   int
	stored bool
	reads  int
}

// newLostManifestProxy starts the proxy for a sync under prefix whose earlier
// versions are known.
func newLostManifestProxy(t *testing.T, e *uploadEmulator, prefix string, readsFail bool, known ...string) *lostManifestProxy {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	lp := &lostManifestProxy{readsFail: readsFail}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		lp.mu.Lock()
		if name := key[strings.LastIndex(key, "/")+1:]; r.Method == http.MethodPut && lp.key == "" &&
			newUploadIn(prefix, key, known...) != "" &&
			(name == manifest.ManifestFileNameGZ || name == manifest.EncryptedManifestFileNameGZ) {
			lp.key = key
		}
		broken := lp.key != "" && key == lp.key
		lp.mu.Unlock()
		if !broken {
			proxy.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			lp.mu.Lock()
			lp.puts++
			first := lp.puts == 1
			lp.mu.Unlock()
			if first {
				rec := httptest.NewRecorder()
				proxy.ServeHTTP(rec, r)
				lp.mu.Lock()
				lp.stored = rec.Code == http.StatusOK
				lp.mu.Unlock()
			} else {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			closeConn(t, w)
			return
		case http.MethodGet, http.MethodHead:
			if lp.readsFail {
				lp.mu.Lock()
				lp.reads++
				lp.mu.Unlock()
				closeConn(t, w)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	lp.url = srv.URL
	return lp
}

// closeConn drops the client's connection without a response.
func closeConn(t *testing.T, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("the proxy's connection can't be hijacked")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func (lp *lostManifestProxy) counts() (key string, puts int, stored bool, reads int) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.key, lp.puts, lp.stored, lp.reads
}

// assertDatasetRestores restores the dataset under prefix at HEAD and checks
// every file against want.
func assertDatasetRestores(t *testing.T, e *uploadEmulator, prefix string, want map[string]string) {
	t.Helper()
	ms := e.manifestsUnder(t, prefix)
	require.NotEmpty(t, ms)
	ds, err := manifest.DatasetIDOf(context.Background(), ms[0], inMemoryFetch(ms))
	require.NoError(t, err)
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix, dest, "--dataset-id", ds, "--all", "--region", testRegion)
	require.NoError(t, err, "the dataset must restore:\n%s", out)
	for rel, body := range want {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		if assert.NoError(t, err, "%s must restore:\n%s", rel, out) {
			assert.Equal(t, body, string(got), rel)
		}
	}
}

// TestSync_LostManifestResponseKeepsTheVersion pins #1622 for sync, where the
// loss was silent: S3 stored the new version's manifest, but the response to
// its PUT was lost, and to every retry. Since #1563 a failed sync cleans up,
// so the cycle said "no manifest was written, so rerun sync" and deleted the
// changed file's only copy, the object the stored manifest names. The next
// cycle found that version as HEAD, matching the source, and wrote nothing.
func TestSync_LostManifestResponseKeepsTheVersion(t *testing.T) {
	for _, c := range []struct {
		name      string
		readsFail bool // the read-back fails too, so the sync can't tell
	}{
		{"the stored manifest is read back", false},
		{"the manifest can't be read back", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "lost-manifest-1622"
			want := map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"}
			src := writeSourceTree(t, want)
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			v1 := ids[0]

			// The second cycle uploads the changed a.txt, then loses the response
			// to its manifest's PUT.
			lp := newLostManifestProxy(t, e, prefix, c.readsFail, v1)
			t.Setenv("AWS_ENDPOINT_URL", lp.url)
			want["a.txt"] = "cargoship-test a, version two\n"
			touchFile(t, src, "a.txt", want["a.txt"], time.Now().Add(-time.Hour))
			err := runSyncCmd(t, e, src, prefix)
			key, puts, stored, reads := lp.counts()
			require.True(t, stored, "the proxy must have stored the new version's manifest")
			require.Greater(t, puts, 1, "the SDK must have retried the write whose response was lost")
			v2 := newUploadIn(prefix, key, v1)
			require.NotEmpty(t, v2)

			if c.readsFail {
				require.Error(t, err, "a sync that can't tell whether its version is recorded must fail")
				t.Log(err)
				assert.Positive(t, reads, "the sync must have tried to read its manifest back")
				assert.Contains(t, err.Error(), "may or may not be stored")
				assert.Contains(t, err.Error(), "Nothing was deleted")
				assert.NotContains(t, err.Error(), "no manifest was written", "the manifest may be stored")
				assert.Equal(t, ExitError, ExitCode(err))
			} else {
				assert.NoError(t, err, "the version is recorded: its manifest is stored, and it is this sync's")
			}
			m2, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
			require.NoError(t, err)
			named := 0
			for _, f := range m2.Files {
				if p := filepath.ToSlash(f.Path); p != "a.txt" && !strings.HasSuffix(p, "/a.txt") {
					continue
				}
				named++
				_, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.ResolveObjectKey(m2.Prefix, e.bucket, f.S3Key))})
				assert.NoError(t, herr, "the object the stored manifest names for a.txt must be kept")
			}
			require.Equal(t, 1, named, "v2 must record the changed a.txt")

			// The next cycle, on a working network, finds the version stored and
			// the dataset restores at HEAD.
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			require.NoError(t, runSyncCmd(t, e, src, prefix))
			assert.ElementsMatch(t, []string{v1, v2}, syncUploadIDs(t, e, prefix), "the next cycle has nothing new to record")
			assertDatasetRestores(t, e, prefix, want)
		})
	}
}
