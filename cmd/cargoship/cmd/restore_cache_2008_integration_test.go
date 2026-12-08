//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// chunkGets points the commands at a proxy in front of the emulator that
// counts the GETs of each chunk object, and returns a func that reports the
// counts so far.
func chunkGets(t *testing.T) func() map[string]int {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	gets := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/chunk-") {
			mu.Lock()
			gets[r.URL.Path]++
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]int, len(gets))
		for k, n := range gets {
			out[k] = n
		}
		return out
	}
}

// TestCacheAcrossCalls_ShellKeepsItsHitsAndBrowseHasNone pins what #2008
// keeps of the chunk cache, on chunks a restore reads whole (unframed).
//
// The shell restores once for each command from one extractor, so a later
// command reads the chunk an earlier one kept: two cats of a file read its
// chunk once. Browse chooses its files once and restores them in one call,
// which reads each chunk once, so it has no read across calls for a cache to
// serve; it reads each chunk once, as it did with one.
func TestCacheAcrossCalls_ShellKeepsItsHitsAndBrowseHasNone(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "cache2008"
	src := writeSourceTree(t, map[string]string{
		"a.txt":   "cargoship-test 2008 a\n",
		"d/b.txt": "cargoship-test 2008 b\n",
		"d/c.txt": "cargoship-test 2008 c\n",
	})
	// Chunked, and unframed, so each chunk is read whole: the read a cache keeps.
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--frame-size", "0")
	require.NoError(t, err, out)
	u := "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	t.Run("shell", func(t *testing.T) {
		gets := chunkGets(t)
		t.Chdir(t.TempDir())
		out, err := runWithStdin(t, "cat a.txt\ncat a.txt\nexit\n", NewShellCmd(), u, "--region", testRegion)
		require.NoError(t, err, out)
		require.Equal(t, 2, strings.Count(out, "cargoship-test 2008 a"), "both cats print a.txt:\n%s", out)
		got := gets()
		require.Len(t, got, 1, "a.txt is in one chunk: %v", got)
		for k, n := range got {
			assert.Equal(t, 1, n, "the second cat read %s again: the shell kept no cache", k)
		}
	})

	t.Run("browse", func(t *testing.T) {
		gets := chunkGets(t)
		var choices int
		selectOnce := func(m *manifest.Manifest, hint string) (*tui.RestoreResult, error) {
			choices++
			return selectAllFiles(m, hint)
		}
		dest := t.TempDir()
		out, err := runOut(t, newBrowseCmd(selectOnce), u, dest, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Equal(t, 1, choices, "browse chooses its files once")
		for _, f := range []string{"a.txt", "d/b.txt", "d/c.txt"} {
			assert.FileExists(t, filepath.Join(dest, filepath.FromSlash(f)))
		}
		got := gets()
		require.NotEmpty(t, got, "browse read its chunks through the proxy")
		for k, n := range got {
			assert.Equal(t, 1, n, "browse read %s %d times", k, n)
		}
	})
}
