//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// headHookProxy2475 sits in front of another endpoint. It counts the GETs
// of each object of bucket, and runs a hook, once, before it forwards the
// first HEAD of an object the hook is set for.
type headHookProxy2475 struct {
	mu    sync.Mutex
	gets  map[string]int
	hooks map[string]func()
}

// newHeadHookProxy2475 points the CLI at a headHookProxy2475 in front of
// next.
func newHeadHookProxy2475(t *testing.T, next, bucket string) *headHookProxy2475 {
	t.Helper()
	target, err := url.Parse(next)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	p := &headHookProxy2475{gets: map[string]int{}, hooks: map[string]func(){}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		p.mu.Lock()
		var hook func()
		if ok && r.Method == http.MethodHead {
			hook = p.hooks[key]
			delete(p.hooks, key)
		}
		if ok && r.Method == http.MethodGet {
			p.gets[key]++
		}
		p.mu.Unlock()
		if hook != nil {
			hook()
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return p
}

// onHead runs hook before the next HEAD of key is forwarded.
func (p *headHookProxy2475) onHead(key string, hook func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hooks[key] = hook
}

// removeOnHead removes path before the next HEAD of key is forwarded. The
// func it returns reports what the removal returned, or that no HEAD of key
// came. A channel hands it over, so the race detector sees it ordered.
func (p *headHookProxy2475) removeOnHead(key, path string) func() error {
	done := make(chan error, 1)
	p.onHead(key, func() { done <- os.Remove(path) })
	return func() error {
		select {
		case err := <-done:
			return err
		default:
			return fmt.Errorf("no HEAD of %s came", key)
		}
	}
}

// getsOf is how many GETs of key were sent.
func (p *headHookProxy2475) getsOf(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets[key]
}

// direct2475 uploads files under prefix, as a direct upload outside KMS,
// one object per file, and returns its URL and each file's object key.
func (e *uploadEmulator) direct2475(t *testing.T, prefix string, files map[string]string) (string, map[string]string) {
	t.Helper()
	out, err := e.upload(t, writeSourceTree(t, files), prefix)
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	objects := map[string]string{}
	for _, k := range e.keys(t, prefix+"/uploads/"+id) {
		if strings.Contains(filepath.Base(k), "manifest") {
			continue
		}
		got, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, err)
		require.NoError(t, got.Body.Close())
		for name, want := range files {
			if bytes.Equal(body, []byte(want)) {
				objects[name] = k
			}
		}
	}
	require.Len(t, objects, len(files), "each file's object: %v", objects)
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id, objects
}

// TestRestoreJobsDownload_AKeptFileGoneDuringTheHEADsIsntRead pins #2475:
// a download HEADs each object it reads before any GET, but for those only
// the files --skip-existing keeps need (#2465), and BatchRestore decided
// again which files it keeps. a.txt was kept when the HEADs ran, so its
// object wasn't judged, and deleted while they ran, so BatchRestore didn't
// keep it, and read its object, moved since the restore into GLACIER_IR,
// whose read S3 bills and the restore didn't price, past the restore's
// --max-restore-cost. BatchRestore keeps the files the HEADs were judged
// against now: a.txt fails, unread, and the job stays ready. Run again,
// a.txt isn't kept, so its object is judged by its HEAD, and its read
// withheld.
func TestRestoreJobsDownload_AKeptFileGoneDuringTheHEADsIsntRead(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	src, objects := e.direct2475(t, "kept-gone-2475", map[string]string{
		"a.txt": "cargoship-test 2475 a, kept, then gone during the HEADs, in GLACIER_IR by then\n",
		"b.txt": "cargoship-test 2475 b, in GLACIER\n",
	})
	a, b := objects["a.txt"], objects["b.txt"]
	thaw := e.freeze(t, b)
	glacier := newGlacierProxy(t)
	p := newHeadHookProxy2475(t, glacier.url, e.bucket)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all", "--max-restore-cost", "100")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.ElementsMatch(t, []string{a, b}, job.ChunkKeys)

	kept := filepath.Join(dest, "a.txt")
	require.NoError(t, os.WriteFile(kept, []byte("a local copy of a.txt\n"), 0o600))
	e.inClass(t, s3types.StorageClassGlacierIr, a) // as a lifecycle rule moves it
	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	removed := p.removeOnHead(b, kept)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	require.NoError(t, removed(), "the hook ran, and deleted a.txt during the HEADs")
	assert.Error(t, err, out)
	assert.Zero(t, p.getsOf(a), "GETs of a's object, which no HEAD judged")
	assert.ErrorContains(t, err, "a.txt: "+manifest.ErrKeptGone.Error())
	assert.ErrorContains(t, err, "so the job stays ready: run `cargoship restore jobs download "+job.ID+" --skip-existing`")
	assert.NoFileExists(t, kept)
	assert.FileExists(t, filepath.Join(dest, "b.txt"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the download can be run again, as the restore needn't be")

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	assert.Error(t, err, out)
	assert.Zero(t, p.getsOf(a), "a's object is judged by its HEAD now, and its read withheld")
	assert.Contains(t, out, "The restore didn't price the reads of 1 object(s) S3 bills each GB read of")
	assert.Contains(t, out, ":\n     "+a+"\n")
	assert.NoFileExists(t, kept)
}
