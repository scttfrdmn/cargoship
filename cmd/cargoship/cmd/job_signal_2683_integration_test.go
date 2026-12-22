//go:build integration

package cmd

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// heldHeads2683 points the commands at a proxy in front of the emulator that
// hands each HEAD of one of keys, objects in bucket, to head, and forwards
// everything else.
func heldHeads2683(t *testing.T, bucket string, keys map[string]bool, head func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k := range keys {
			if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/"+bucket+"/"+k) {
				head(w, r)
				return
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}

// flipped2683 passes a response through with the first byte of its body
// flipped: the object stored corrupt, read in full.
type flipped2683 struct {
	http.ResponseWriter
	done bool
}

func (f *flipped2683) Write(p []byte) (int, error) {
	if f.done || len(p) == 0 {
		return f.ResponseWriter.Write(p)
	}
	f.done = true
	q := append([]byte(nil), p...)
	q[0] ^= 0xff
	return f.ResponseWriter.Write(q)
}

// TestRestoreJobsDownload_SavesWhatItSaysOnASignal pins the #2683 review's
// sixth round, items 3 and 4.
//
// Item 3: a job download that a signal stopped some of the files of, beside
// one that failed on its own, said "the job stays ready: run the same
// command again", but saved the job failed, so that run refused "job X
// previously failed", and the user deleted the job and paid for its
// retrieval again. The job stays ready now, as it says: the run again
// with --skip-existing reads the files the signal stopped, and the others
// that failed.
//
// Item 4: a download the signal stopped as it judged its objects by their
// HEADs, every file of it failing so, exited 1, as failed on its own: the
// HEADs' failures were withheld with their cancellation said, not wrapped,
// and the outcome that says the job stays ready, as its objects couldn't be
// checked, wraps the read's, which the interruption took only bare.
func TestRestoreJobsDownload_SavesWhatItSaysOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the jobs' store, this test's own
	const prefix = "job-signal-2683"
	src := writeSourceTree(t, map[string]string{
		"a.txt":   strings.Repeat("cargoship-test 2683 a|", 512),
		"d/b.txt": strings.Repeat("cargoship-test 2683 b|", 512),
	})
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	require.Empty(t, m.Chunks, "the upload stores each file as its own object")
	s3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	data := map[string]bool{}
	classes := map[string]string{}
	var keys, paths []string
	var keyA string
	for _, f := range m.Files {
		if !data[f.S3Key] {
			keys = append(keys, f.S3Key)
		}
		data[f.S3Key] = true
		classes[f.S3Key] = "STANDARD"
		paths = append(paths, f.Path)
		if strings.HasSuffix(f.Path, "a.txt") {
			keyA = f.S3Key
		}
	}
	require.NotEmpty(t, keyA)
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	// job saves a ready job, id, of every file of the upload, to dest, as
	// a restore of this version saves one, with its objects' classes.
	job := func(t *testing.T, id, dest string) string {
		t.Helper()
		require.NoError(t, store.Save(&restore.Job{ID: id, Status: restore.JobStatusReady, S3URL: s3URL, OutputDir: dest,
			Prefix: prefix, UploadID: m.UploadID, Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
			ChunkKeys: keys, ReadClasses: classes, Selection: restore.SelectionCriteria{FilePaths: paths},
			CreatedAt: time.Now()}))
		return id
	}
	statusOf := func(t *testing.T, id string) restore.JobStatus {
		t.Helper()
		j, err := store.Load(id)
		require.NoError(t, err)
		return j.Status
	}
	// finish runs the download of id again, with args, against the
	// emulator, as the error said to, and it restores every file.
	finish := func(t *testing.T, id, dest string, args ...string) {
		t.Helper()
		useEndpoint(t, substrateURL)
		out, err := runOut(t, newRestoreJobsDownloadCmd(), append([]string{id}, args...)...)
		require.NoError(t, err, out)
		assert.Equal(t, restore.JobStatusComplete, statusOf(t, id))
		temps, files := leftIn2619(t, dest)
		assert.Empty(t, temps)
		assert.Len(t, files, 2)
	}

	t.Run("a checksum failure, then a signal", func(t *testing.T) {
		answered := signalAsAnswered2646(t, os.Interrupt)
		served := make(chan struct{}) // a.txt's corrupt object is served
		var once sync.Once
		heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
			if strings.HasSuffix(r.URL.Path, "/"+keyA) {
				forward.ServeHTTP(&flipped2683{ResponseWriter: w}, r)
				once.Do(func() { close(served) })
				return
			}
			<-served // the signal lands after a.txt's object is read
			answered()
			forward.ServeHTTP(&cleanCut2646{ResponseWriter: w, at: 256}, r)
		})
		dest := t.TempDir()
		id := job(t, "2683000000000003", dest)

		out, err := runOut(t, newRestoreJobsDownloadCmd(), id)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "a.txt failed on its own: %v\n%s", err, out)
		assert.NotContains(t, err.Error(), "interrupted")
		assert.Contains(t, out, "SIGINT arrived as the download of job "+id+" failed on its own")
		assert.Contains(t, out, "1 of the 2 file(s) it failed were stopped by SIGINT")
		assert.Contains(t, out, "the job stays ready: run the same command again with --skip-existing")
		assert.Equal(t, restore.JobStatusReady, statusOf(t, id), "the job is saved as the output says")
		temps, _ := leftIn2619(t, dest)
		assert.Empty(t, temps)

		finish(t, id, dest, "--skip-existing")
	})

	t.Run("a signal as its objects are judged", func(t *testing.T) {
		deliver := signalOnDemand2619(t)
		heldHeads2683(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request) {
			if !deliver(syscall.SIGINT) {
				t.Errorf("no signal handler was listening as %s was judged", r.URL.Path)
			}
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
				t.Errorf("the HEAD of %s went on after SIGINT", r.URL.Path)
			}
		})
		dest := t.TempDir()
		id := job(t, "2683000000000004", dest)

		out, err := runOut(t, newRestoreJobsDownloadCmd(), id)
		require.Error(t, err, out)
		assert.Equal(t, ExitInterrupted, ExitCode(err), "every file failed for the signal: %v\n%s", err, out)
		assert.ErrorContains(t, err, "download of job "+id+" interrupted by SIGINT before it restored a file to "+dest)
		assert.ErrorContains(t, err, "; the job stays ready: run the same command again: ")
		assert.Equal(t, restore.JobStatusReady, statusOf(t, id))
		temps, files := leftIn2619(t, dest)
		assert.Empty(t, temps)
		assert.Empty(t, files)

		finish(t, id, dest)
	})
}
