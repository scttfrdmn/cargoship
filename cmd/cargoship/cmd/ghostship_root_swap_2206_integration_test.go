//go:build integration

package cmd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// onFirstListing runs hook once, on the first ListObjectsV2 under prefix,
// before it sends the request on through next.
type onFirstListing struct {
	next   http.RoundTripper
	prefix string
	once   sync.Once
	hook   func()
}

func (h *onFirstListing) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	if r.Method == http.MethodGet && q.Get("list-type") == "2" && strings.HasPrefix(q.Get("prefix"), h.prefix) {
		h.once.Do(h.hook)
	}
	return h.next.RoundTrip(r)
}

// swapTree2206 makes base/share/docs, holding mine.txt, the watch path, and
// base/other/docs, holding not-in-scope.txt, outside it, with every link in
// base's path resolved (macOS's /var is a link). swap renames share away and
// puts a symbolic link to other in its place.
func swapTree2206(t *testing.T) (docs, share string, swap func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for dir, name := range map[string]string{"share": "mine.txt", "other": "not-in-scope.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, dir, "docs"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(base, dir, "docs", name), []byte("cargoship-test 2206 "+name+"\n"), 0o600))
	}
	share = filepath.Join(base, "share")
	return filepath.Join(share, "docs"), share, func() {
		if err := os.Rename(share, share+".old"); err != nil {
			t.Errorf("rename share: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "other"), share); err != nil {
			t.Errorf("link share to other: %v", err)
		}
	}
}

// storedNames is the base name of every file the manifests under prefix
// record.
func storedNames(ms []*manifest.Manifest) []string {
	var out []string
	for _, m := range ms {
		for _, f := range m.Files {
			out = append(out, filepath.Base(filepath.FromSlash(f.Path)))
		}
	}
	return out
}

// TestGhostshipRun_AParentSwappedForALinkAfterTheCheckIsRefused is #2206's
// repro, in the agent. The cycle checks its watch path for a link (#1417)
// once, then makes its S3 round trips (the version it builds on, and so on),
// and only then scans the path, by name, following links. A local user who
// can write to a directory above the watch path swapped it for a link in
// that window, and the cycle backed up the other directory's files under the
// watch path's name, exit 0. The cycle now pins the directory it checked, and
// checks it again just before the scan: it stops there, and stores nothing.
func TestGhostshipRun_AParentSwappedForALinkAfterTheCheckIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	docs, share, swap := swapTree2206(t)
	prefix := pipeline.WriterPrefix("fleet", "w1")
	t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, &onFirstListing{next: http.DefaultTransport, prefix: prefix + "/",
		hook: swap}))

	out, err := runGhostship(t, "run", docs, "s3://"+e.bucket+"/fleet", "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
	t.Log(out)
	assert.NotContains(t, storedNames(e.manifestsUnder(t, prefix)), "not-in-scope.txt",
		"the other directory's files must not be backed up")
	assert.Empty(t, e.keys(t, prefix+"/uploads"), "nothing may be stored") // keys adds the "/"
	require.Error(t, err, "a parent swapped for a link after the check must be refused")
	assert.Contains(t, err.Error(), "watch path "+docs+" is now reached through the symbolic link "+share+
		", which it wasn't when this cycle checked it, so the cycle stopped before the scan (#2206)")

	st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK, "the heartbeat reports the refusal")
	assert.Contains(t, st.Sources[0].LastError, "#2206")
}
