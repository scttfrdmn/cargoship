//go:build integration

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// shellRun2661 opens the archive shell on url, runs the lines of input in
// it, and returns what it wrote and what its run returned.
func shellRun2661(t *testing.T, url, input string) (string, error) {
	t.Helper()
	sh, err := openArchiveShell(context.Background(), url, testRegion, 0, shellTrust{}, false)
	require.NoError(t, err)
	var buf bytes.Buffer
	sh.in = bufio.NewScanner(strings.NewReader(input))
	sh.out = &buf
	err = sh.run(context.Background())
	return buf.String(), err
}

// TestReaders_TheOthersStopOnASignal pins #2661. restore and download catch
// SIGINT and SIGTERM since #2619, but three other commands that write files
// out of an upload didn't: browse, once its selection is made, restore jobs
// download, and the archive shell's get. A Ctrl-C killed each as it wrote a
// file, and left that file's .cargoship-restore-<hex>.tmp at the
// destination, full size or part-written, which a later sync stored. A job
// download killed so also left its job "downloading", which its next
// download refuses. Each catches both now, as restore does: the signal
// cancels the read, which removes the temporary files of the files it was
// writing, and the command exits 130 or 143, saying what it kept and how to
// finish. A job download the signal stopped leaves its job ready. The shell
// ends after the get the signal reached. A signal that lands as the read
// finishes, or fails on its own, is said, and the exit code is the read's.
func TestReaders_TheOthersStopOnASignal(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the jobs' store, this test's own
	const prefix = "readers-signal-2661"
	src := writeSourceTree(t, map[string]string{
		"a.txt":   strings.Repeat("cargoship-test 2661 a|", 512),
		"d/b.txt": strings.Repeat("cargoship-test 2661 b|", 512),
	})
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	s3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	data := map[string]bool{}
	var keys, paths []string
	for _, f := range m.Files {
		if !data[f.S3Key] {
			keys = append(keys, f.S3Key)
		}
		data[f.S3Key] = true
		paths = append(paths, f.Path)
	}
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	// job saves a ready job, id, of every file of the upload, to dest.
	job := func(t *testing.T, id, dest string) string {
		t.Helper()
		require.NoError(t, store.Save(&restore.Job{ID: id, Status: restore.JobStatusReady, S3URL: s3URL, OutputDir: dest,
			Prefix: prefix, UploadID: m.UploadID, Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
			ChunkKeys: keys, Selection: restore.SelectionCriteria{FilePaths: paths}, CreatedAt: time.Now()}))
		return id
	}
	statusOf := func(t *testing.T, id string) restore.JobStatus {
		t.Helper()
		j, err := store.Load(id)
		require.NoError(t, err)
		return j.Status
	}

	readers := []struct {
		name, verb, rerun string
		sig               os.Signal
		code              int
		// files is how many files a run that isn't stopped restores.
		files int
		// job is the ID of the job a run downloads, "" for none.
		job string
		run func(t *testing.T, dest string) (string, error)
	}{
		{name: "browse", verb: "restore", rerun: "run the same browse command again and select the files again",
			sig: syscall.SIGINT, code: ExitInterrupted, files: 2,
			run: func(t *testing.T, dest string) (string, error) {
				return runOut(t, newBrowseCmd(selectAllFiles), s3URL, dest, "--region", testRegion)
			}},
		{name: "restore jobs download", verb: "download of job 2661000000000001",
			rerun: "the job stays ready: run the same command again", sig: syscall.SIGTERM, code: ExitTerminated,
			files: 2, job: "2661000000000001",
			run: func(t *testing.T, dest string) (string, error) {
				return runOut(t, newRestoreJobsDownloadCmd(), job(t, "2661000000000001", dest))
			}},
		{name: "shell get", verb: "get", rerun: "open the shell again and run the same get",
			sig: syscall.SIGINT, code: ExitInterrupted, files: 1,
			run: func(t *testing.T, dest string) (string, error) {
				return shellRun2661(t, s3URL, "get a.txt '"+dest+"'\nls\n") // quoted: a temp dir can hold a space
			}},
	}
	for _, rd := range readers {
		t.Run(rd.name+" stopped as it reads", func(t *testing.T) {
			deliver := signalOnDemand2619(t)
			heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
				if !deliver(rd.sig) {
					forward.ServeHTTP(w, r) // nothing caught it: the read goes on
					return
				}
				select {
				case <-r.Context().Done():
				case <-time.After(30 * time.Second):
					t.Errorf("the read of %s went on after %v", r.URL.Path, rd.sig)
				}
			})
			dest := t.TempDir()

			out, err := rd.run(t, dest)
			require.Error(t, err, out)
			assert.Equal(t, rd.code, ExitCode(err), "%v\n%s", err, out)
			assert.ErrorContains(t, err, rd.verb+" interrupted by "+signalName(rd.sig)+" before it restored a file to "+dest+",")
			assert.ErrorContains(t, err, "; "+rd.rerun+": ", "how to finish")
			assert.ErrorContains(t, err, "context canceled", "the run's own error is kept")
			temps, files := leftIn2619(t, dest)
			assert.Empty(t, temps, "no temporary file is left")
			assert.Empty(t, files, "nothing was restored: its read was held")
			if rd.name == "shell get" {
				assert.Equal(t, 1, strings.Count(out, "archive:/> "), "the shell ends at the get: %s", out)
			}
			if rd.job == "" {
				return
			}
			assert.Equal(t, restore.JobStatusReady, statusOf(t, rd.job), "the job can be downloaded again")

			// Run again, as the error says, the download completes.
			useEndpoint(t, substrateURL)
			out, err = runOut(t, newRestoreJobsDownloadCmd(), rd.job)
			require.NoError(t, err, out)
			assert.Equal(t, restore.JobStatusComplete, statusOf(t, rd.job))
			_, files = leftIn2619(t, dest)
			assert.Len(t, files, rd.files)
		})
	}

	// One taken as the read fails on its own, whose context it never
	// cancelled, is said, and the failure is the command's error, exit 1.
	for _, rd := range readers {
		t.Run(rd.name+" failing on its own as a signal comes", func(t *testing.T) {
			take := signalTaken(t, os.Interrupt)
			heldReads2619(t, e.bucket, data, func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
				take()
				refused(w)
			})
			dest := t.TempDir()

			out, err := rd.run(t, dest)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out)
			assert.NotContains(t, err.Error(), "interrupted")
			assert.Contains(t, out, "SIGINT arrived as the "+rd.verb+" failed on its own")
			temps, _ := leftIn2619(t, dest)
			assert.Empty(t, temps)
			if rd.name == "shell get" {
				assert.Equal(t, 1, strings.Count(out, "archive:/> "), "the shell ends at the get: %s", out)
			}
		})
	}

	// One that lands as the handler is stopped, once the files are written,
	// doesn't undo the read, and is said.
	for _, rd := range readers {
		t.Run(rd.name+" signalled once it is done", func(t *testing.T) {
			signalAtStop(t, os.Interrupt)
			useEndpoint(t, substrateURL)
			dest := t.TempDir()

			out, err := rd.run(t, dest)
			require.NoError(t, err, out)
			assert.Contains(t, out, "SIGINT arrived as the "+rd.verb+" finished, too late to stop it")
			temps, files := leftIn2619(t, dest)
			assert.Empty(t, temps)
			assert.Len(t, files, rd.files)
			if rd.name == "shell get" {
				assert.Equal(t, 1, strings.Count(out, "archive:/> "), "the shell ends at the get: %s", out)
				assert.FileExists(t, filepath.Join(dest, "a.txt"))
			}
			if rd.job != "" {
				assert.Equal(t, restore.JobStatusComplete, statusOf(t, rd.job))
			}
		})
	}
}
