//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rewriteOnPut1766 rewrites the file at path in place, to the same size with
// a newer modification time, as each direct PUT of it (a key ending in
// suffix) goes through: a file being written through every upload of it. S3
// refuses each PUT whose body no longer matches the checksum the SDK took of
// it (BadDigest), and stores the bytes it read of one without.
type rewriteOnPut1766 struct {
	t      *testing.T
	next   http.RoundTripper
	suffix string
	path   string

	mu   sync.Mutex
	puts int
}

func (r *rewriteOnPut1766) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, r.suffix) {
		r.mu.Lock()
		r.puts++
		n := r.puts
		r.mu.Unlock()
		// On the SDK's goroutine: assert, not require (#1834).
		f, err := os.OpenFile(r.path, os.O_WRONLY, 0)
		if assert.NoError(r.t, err) {
			_, err = f.WriteAt(bytes.Repeat([]byte{byte('a' + n)}, live1766Size), 0)
			assert.NoError(r.t, err)
			assert.NoError(r.t, f.Close())
			at := time.Now().Add(-time.Hour).Add(time.Duration(n) * time.Minute)
			assert.NoError(r.t, os.Chtimes(r.path, at, at))
		}
	}
	return r.next.RoundTrip(req)
}

// live1766Size is the size of the file #1766's command tests rewrite.
const live1766Size = 4096

// source1766 is a tree of two files and live.db, the one each test rewrites
// during each of its PUTs, and the RoundTripper that does.
func source1766(t *testing.T) (string, *rewriteOnPut1766) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1766 a\n", "b.txt": "cargoship-test 1766 b\n",
		"live.db": strings.Repeat("x", live1766Size)})
	return src, &rewriteOnPut1766{t: t, next: http.DefaultTransport, suffix: "/files/live.db", path: filepath.Join(src, "live.db")}
}

// manifestPaths is m's file paths, by base name.
func manifestPaths(m *manifest.Manifest) map[string]bool {
	out := map[string]bool{}
	for _, f := range m.Files {
		out[filepath.Base(f.Path)] = true
	}
	return out
}

// TestUpload_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne pins #1766
// for `upload`. A file being written while it was uploaded failed the run:
// no manifest, and the other files' objects deleted. The run now stores and
// records the others, writes its manifest, names the file on stderr and in
// --json's skipped_files, and exits 1. The next run stores it.
func TestUpload_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne(t *testing.T) {
	e := newUploadEmulator(t)
	src, rw := source1766(t)
	t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, rw))
	const prefix = "left-1766"

	var stdout, stderr bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget", "--json"})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	err := c.Execute()
	t.Log(stderr.String())
	require.Error(t, err, "a run that left a file out exits 1")
	assert.Equal(t, ExitError, ExitCode(err))
	var left *pipeline.SkippedFilesError
	require.ErrorAs(t, err, &left)
	assert.Equal(t, 3, rw.puts, "live.db was sent three times")

	var res uploadResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &res), "stdout is the result: %s", stdout.String())
	require.NotEmpty(t, res.UploadID)
	assert.Equal(t, left.UploadID, res.UploadID)
	assert.Equal(t, finalManifestKey(prefix, res.UploadID, false), res.ManifestKey)
	assert.Equal(t, int64(2), res.Files, "the files the manifest records")
	require.Len(t, res.SkippedFiles, 1)
	assert.Equal(t, "live.db", filepath.Base(res.SkippedFiles[0].Path))
	assert.Equal(t, pipeline.SkipChanged, res.SkippedFiles[0].Reason)
	assert.Contains(t, res.SkippedFiles[0].Detail, "changed while it was being uploaded")
	assert.Equal(t, ExitError, res.ExitCode)
	assert.Contains(t, res.Error, "left out 1 file")
	assert.Contains(t, stdout.String(), `"skipped_files"`)
	assert.Contains(t, stderr.String(), "left out 1 file", "stderr names it")
	assert.Contains(t, stderr.String(), "live.db\", changed")

	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, res.UploadID)
	require.NoError(t, err, "the run wrote its manifest")
	assert.Equal(t, map[string]bool{"a.txt": true, "b.txt": true}, manifestPaths(m))

	// The next run, with live.db holding still, stores it. In a bucket of
	// its own: the command caches its S3 client by bucket, and so the proxy.
	e = newUploadEmulator(t)
	stdout.Reset()
	stderr.Reset()
	c = NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget", "--json"})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), stderr.String())
	var again uploadResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &again), "stdout is the result, whatever stderr warns of: %s", stdout.String())
	assert.Empty(t, again.SkippedFiles)
	assert.Empty(t, again.Error)
	m, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, again.UploadID)
	require.NoError(t, err)
	assert.True(t, manifestPaths(m)["live.db"])
}

// TestSync_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne is
// TestUpload_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne for `sync`:
// the version records the others, and the next sync uploads the file.
func TestSync_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne(t *testing.T) {
	e := newUploadEmulator(t)
	src, rw := source1766(t)
	const prefix = "sync-left-1766"
	t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, rw))
	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	t.Log(out)
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err))
	var left *pipeline.SkippedFilesError
	require.ErrorAs(t, err, &left)
	assert.Contains(t, out, "left out 1 file")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	ids := syncUploadIDs(t, e, prefix)
	require.Equal(t, []string{left.UploadID}, ids, "the sync recorded its version")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, ids[0])
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"a.txt": true, "b.txt": true}, manifestPaths(m))

	out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.NoError(t, err, out)
	ids = syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 2)
	var next string
	for _, id := range ids {
		if id != left.UploadID {
			next = id
		}
	}
	m, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, next)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"live.db": true}, manifestPaths(m), "the next version stores the file it left out")
}

// TestGhostshipRun_ACycleThatLeavesAFileOutIsAmber pins #1766 for a fleet
// writer: a cycle that left a file out stored the rest and is a warning in
// the heartbeat (amber), not a failure (red): its source stays OK and the
// writer healthy, and last_error stays empty. --once exits 1. The next cycle
// stores the file, and the warning clears.
func TestGhostshipRun_ACycleThatLeavesAFileOutIsAmber(t *testing.T) {
	e := newUploadEmulator(t)
	src, rw := source1766(t)
	cache := t.TempDir()
	run := func() (string, error) {
		t.Helper()
		return runGhostship(t, "run", src, "s3://"+e.bucket+"/gs1766", "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", cache)
	}
	heartbeat := func() fleet.WriterStatus {
		t.Helper()
		st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, pipeline.WriterPrefix("gs1766", "w1"))
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, st.Sources, 1)
		return st
	}

	t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, rw))
	out, err := run()
	t.Log(out)
	require.Error(t, err, "--once exits 1")
	assert.Equal(t, ExitError, ExitCode(err))
	var left *pipeline.SkippedFilesError
	require.ErrorAs(t, err, &left)
	line := logLine1854(out, "files left out")
	require.NotEmpty(t, line, "the agent logs it:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.Empty(t, logLine1854(out, "sync cycle failed"), "the cycle didn't fail")

	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	st := heartbeat()
	s := st.Sources[0]
	assert.True(t, s.OK, "the cycle stored the rest")
	assert.Empty(t, s.LastError)
	assert.Contains(t, s.Warning, "this cycle left out 1 file")
	assert.Contains(t, s.Warning, "live.db: changed")
	assert.Equal(t, left.UploadID, s.UploadID)
	assert.True(t, st.HealthyAt(time.Now(), fleet.DefaultStaleThreshold), "amber is healthy")
	assert.Contains(t, writerLastError(st), "warning: this cycle left out 1 file", "fleet status shows the warning")

	out, err = run()
	require.NoError(t, err, out)
	st = heartbeat()
	assert.True(t, st.Sources[0].OK)
	assert.NotContains(t, st.Sources[0].Warning, "left out", "the warning is the latest cycle's")
	assert.Equal(t, int64(1), st.Sources[0].Files, "the next cycle stores the file it left out")
}
