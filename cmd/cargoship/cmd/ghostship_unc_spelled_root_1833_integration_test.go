//go:build integration

package cmd

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestGhostshipRun_ARootSpelledWithTwoSlashesIsRecordedClean pins #1833's
// round-3 review. `ghostship run SOURCE_DIR` backs a watch path up by its
// path as given once it is absolute, so on POSIX `//Volumes/src`, which the
// OS reads as /Volumes/src, went into the manifest's source_path as given,
// with the files under it cleaned, /Volumes/src/a.txt. A reader that takes
// two leading slashes for a UNC path then found every file outside the root,
// and restore refused the dataset. The cycle now records the root cleaned.
func TestGhostshipRun_ARootSpelledWithTwoSlashesIsRecordedClean(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("on Windows, two leading slashes are a UNC path")
	}
	e := newUploadEmulator(t)
	src, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	want := map[string]string{"a.txt": "cargoship-test 1833 a\n", "sub/b.txt": "cargoship-test 1833 b\n"}
	for rel, body := range want {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
	out, err := runGhostship(t, "run", "/"+src, "s3://"+e.bucket+"/unc", "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
	require.NoError(t, err, out)

	prefix := pipeline.WriterPrefix("unc", "w1")
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 1)
	assert.Equal(t, src, versions[0].SourcePath, "the root, cleaned")
	assertDatasetRestores(t, e, prefix, want)
}

// writeOnlyEndpoint points the CLI at a proxy of the emulator that denies
// every GET and HEAD of an object under prefix's uploads/, as S3 answers a
// writer whose write-only role can't read its manifests (#1561), and passes
// everything else through. The emulator doesn't check IAM, and a command
// builds its own client, so this is how a test runs one as that role.
func writeOnlyEndpoint(t *testing.T, prefix string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	uploads := "/" + manifest.UploadsPrefix(prefix)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.URL.Path, uploads) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
					`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// writeOnlyRun runs `ghostship run dir s3://bucket/ro --once` for writer w1,
// with cache as its manifest cache, and returns its output.
func writeOnlyRun(t *testing.T, e *uploadEmulator, dir, cache string) string {
	t.Helper()
	out, err := runGhostship(t, "run", dir, "s3://"+e.bucket+"/ro", "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
	require.NoError(t, err, out)
	return out
}

// TestGhostshipRun_ARootSpellingKeepsTheCacheEntry pins #1833's round-3 I1
// through the path `ghostship run` resolves, not runOneSync's: the manifest
// cache keys an entry by the root as the agent passes it to the cycle
// (cacheKeyFor), and a writer that can't read its manifests builds on that
// entry. The round's cleaning of an absolute root moved the key, so an
// agent whose config spelled its root `/data/src/` found no entry after the
// upgrade, and wrote a full version in a new dataset. The root is recorded
// cleaned (#1803's recordedSourcePath), and the key isn't moved.
func TestGhostshipRun_ARootSpellingKeepsTheCacheEntry(t *testing.T) {
	want := map[string]string{"a.txt": "cargoship-test 1833 a\n", "sub/b.txt": "cargoship-test 1833 b\n"}
	prefix := pipeline.WriterPrefix("ro", "w1")

	t.Run("a relative root, with and without a trailing slash", func(t *testing.T) {
		e := newUploadEmulator(t)
		writeOnlyEndpoint(t, prefix)
		src, err := filepath.EvalSymlinks(writeSourceTree(t, want))
		require.NoError(t, err)
		cache := t.TempDir()
		t.Chdir(filepath.Dir(src))
		name := filepath.Base(src)
		writeOnlyRun(t, e, name+string(filepath.Separator), cache)
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 1)
		for _, dir := range []string{name + string(filepath.Separator), name, "." + string(filepath.Separator) + name} {
			out := writeOnlyRun(t, e, dir, cache)
			require.Len(t, deletionTestVersions(t, e, prefix), 1, "%s: no new version:\n%s", dir, out)
		}
		assert.Equal(t, filepath.ToSlash(src), vs[0].SourcePath)
		t.Setenv("AWS_ENDPOINT_URL", substrateURL) // the operator restores, with full access
		assertDatasetRestores(t, e, prefix, want)
	})

	t.Run("an absolute root with a trailing slash", func(t *testing.T) {
		e := newUploadEmulator(t)
		writeOnlyEndpoint(t, prefix)
		src, err := filepath.EvalSymlinks(writeSourceTree(t, want))
		require.NoError(t, err)
		cache := t.TempDir()
		dir := src + string(filepath.Separator)
		writeOnlyRun(t, e, dir, cache)
		out := writeOnlyRun(t, e, dir, cache)
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 1, "no new version:\n%s", out)
		assert.Equal(t, filepath.ToSlash(src), vs[0].SourcePath, "the root, cleaned")

		store, err := manifestcache.NewStore(cache)
		require.NoError(t, err)
		m, err := store.Load(manifestcache.Key{Bucket: e.bucket, Prefix: prefix, SourcePath: dir, WriterID: "w1"}, time.Hour)
		require.NoError(t, err)
		require.NotNil(t, m, "the entry is keyed by the root as the agent passes it, as before this release")
		assert.Equal(t, vs[0].UploadID, m.UploadID)
		t.Setenv("AWS_ENDPOINT_URL", substrateURL) // the operator restores, with full access
		assertDatasetRestores(t, e, prefix, want)
	})
}

// TestRestore_ARootRecordedWithTwoSlashesRestoresInPlace pins #1833's
// round-3 I2. A v0.51 agent run as `ghostship run //<abs>` recorded the root
// as given and its files cleaned, /<abs>/a.txt. Round 3 read that root as a
// POSIX one, so restore's check found no file outside it, but its mapping
// compared the recorded text and wrote every file to <dest>/<abs>/…, without
// a word. With #1803 the mapping compares both cleaned too
// (manifest.RelativeToSource), so the check and the mapping read the root by
// one rule, the one the writer records it by: the next version, which
// records it cleaned, chains to it as one root.
func TestRestore_ARootRecordedWithTwoSlashesRestoresInPlace(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("on Windows, two leading slashes are a UNC path")
	}
	e := newUploadEmulator(t)
	want := map[string]string{"a.txt": "cargoship-test 1833 a\n", "sub/b.txt": "cargoship-test 1833 b\n"}
	src, err := filepath.EvalSymlinks(writeSourceTree(t, want))
	require.NoError(t, err)
	run := func() {
		t.Helper()
		out, err := runGhostship(t, "run", "/"+src, "s3://"+e.bucket+"/unc", "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
		require.NoError(t, err, out)
	}
	run()
	prefix := pipeline.WriterPrefix("unc", "w1")
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	v1 := vs[0].UploadID
	raw := e.rawManifest(t, prefix, v1)
	raw["source_path"] = "/" + src // as a v0.51 agent recorded it
	e.putRawManifest(t, prefix, v1, raw)
	require.Equal(t, "/"+src, deletionTestVersions(t, e, prefix)[0].SourcePath)

	restoredInPlace := func(want map[string]string) {
		t.Helper()
		ms := e.manifestsUnder(t, prefix)
		ds, err := manifest.DatasetIDOf(context.Background(), ms[0], inMemoryFetch(ms))
		require.NoError(t, err)
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix, dest, "--dataset-id", ds, "--all",
			"--region", testRegion)
		require.NoError(t, err, out)
		for rel, body := range want {
			got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
			if assert.NoError(t, err, "%s restores under the destination:\n%s", rel, out) {
				assert.Equal(t, body, string(got), rel)
			}
		}
		_, err = os.Stat(filepath.Join(dest, strings.TrimPrefix(src, "/")))
		assert.ErrorIs(t, err, fs.ErrNotExist, "nothing restores under <dest>/<abs>/:\n%s", out)
	}
	restoredInPlace(want)

	want["c.txt"] = "cargoship-test 1833 c\n"
	require.NoError(t, os.WriteFile(filepath.Join(src, "c.txt"), []byte(want["c.txt"]), 0o600))
	run()
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, src, vs[1].SourcePath, "recorded cleaned")
	assert.Equal(t, v1, vs[1].PreviousManifestID, "one root: the version chains to the one recorded with two slashes")
	restoredInPlace(want)
}
