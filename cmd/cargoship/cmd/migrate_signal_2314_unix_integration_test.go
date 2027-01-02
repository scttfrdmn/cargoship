//go:build integration && unix

package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// putInterruptedArchive stores at key a legacy tar.gz archive of
// interruptedFiles incompressible 4 KiB files, which migrate packs into
// several chunks, as interruptedSource is.
func putInterruptedArchive(t *testing.T, e *uploadEmulator, key string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for i := 0; i < interruptedFiles; i++ {
		body := make([]byte, 4<<10)
		_, err := rand.Read(body)
		require.NoError(t, err)
		copy(body, fmt.Sprintf("cargoship-test migrate-2314 %04d\n", i))
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("f%04d.dat", i), Typeflag: tar.TypeReg,
			Mode: 0o644, Size: int64(len(body))}))
		_, err = tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)
	return buf.Bytes()
}

// migrateCmd runs `cargoship migrate` of the archive at key to prefix in the
// emulator bucket, with its extraction under tempDir.
func (e *uploadEmulator) migrateCmd(key, prefix, tempDir string, args ...string) signalledRun {
	var buf bytes.Buffer
	c := NewMigrateCmd()
	c.SetArgs(append([]string{"s3://" + e.bucket + "/" + key, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--quiet", "--temp-dir", tempDir, "--shard-count", "2"}, args...))
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	err := c.Execute()
	return signalledRun{out: buf.String(), err: err}
}

// signalledMigrate runs `cargoship migrate` of the archive at key to prefix,
// with its extraction under tempDir, through an endpoint that holds every
// chunk write after the first, and sends sig to the process once the upload
// stored its first chunk and saved its resume state. A migration the signal
// doesn't stop is let finish, and fails the test.
func (e *uploadEmulator) signalledMigrate(t *testing.T, key, prefix, tempDir string, sig syscall.Signal,
	args ...string) signalledRun {
	t.Helper()
	endpoint, hold, release := holdingEndpointVia(t, http.DefaultTransport)
	useEndpoint(t, endpoint)
	// Without this, a signal nothing else handles ends the test binary.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, sig)
	defer signal.Stop(keep)

	done := make(chan signalledRun, 1)
	go func() { done <- e.migrateCmd(key, prefix, tempDir, args...) }()
	var id string
	require.Eventually(t, func() bool { id = stateUnder(e.bucket, prefix); return hold.heldRequests() > 0 && id != "" },
		60*time.Second, 20*time.Millisecond, "the upload must store its first chunk, and save its state, with a second chunk to hold")
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	require.NoError(t, syscall.Kill(syscall.Getpid(), sig))
	var r signalledRun
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		release()
		r = <-done
		t.Fatalf("the migration didn't stop on %v, and ran on to %v\n%s", sig, r.err, r.out)
	}
	release()
	r.id = id
	return r
}

// extractionDirs returns the extraction directories migrate made under dir.
func extractionDirs(t *testing.T, dir string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(dir, "cargoship-migrate-*"))
	require.NoError(t, err)
	return dirs
}

// TestMigrate_StopsOnASignal pins #2314 for migrate, which ran on
// context.Background() and caught no signal: SIGINT or SIGTERM killed it
// mid-run, saving no checkpoint, leaving its extraction directory behind,
// and saying nothing. It stops as upload does now: the upload keeps what it
// stored and its partial manifest, the original archive is kept, the
// extracted files are removed unless --keep-temp, and with them the resume
// state (#2314 review), and migrate exits 130 or 143, saying which upload is
// left and the way on.
func TestMigrate_StopsOnASignal(t *testing.T) {
	t.Run("the extracted files removed", func(t *testing.T) {
		e := newUploadEmulator(t)
		const key, prefix = "legacy/archive-2314.tar.gz", "migrate-signal-2314"
		putInterruptedArchive(t, e, key)
		tempDir := t.TempDir()

		r := e.signalledMigrate(t, key, prefix, tempDir, syscall.SIGTERM, "--delete-original")
		e.assertMigrateInterrupted(t, r, key, prefix, false)
		assert.ErrorContains(t, r.err, "The extracted files it uploads from are removed, so it can't be resumed, "+
			"and its local resume state is removed with them")
		assert.ErrorContains(t, r.err, "`cargoship delete` upload "+r.id)
		assert.Empty(t, extractionDirs(t, tempDir), "the extracted files are removed")
		// #2314 review: and the state whose source they were. `cargoship
		// delete` doesn't remove a local state, so `resume list` offered it
		// for ever.
		assert.False(t, resume.StateExists(r.id), "the resume state of the removed files is removed: %v", r.err)
	})
	t.Run("while it extracts the archive", func(t *testing.T) {
		e := newUploadEmulator(t)
		const key, prefix = "legacy/archive-2314.tar.gz", "migrate-signal-extract-2314"
		archive := putInterruptedArchive(t, e, key)
		tempDir := t.TempDir()
		// The archive's download sends half of it, then waits for the
		// migration to give up on it.
		held := make(chan struct{}, 1)
		useEndpoint(t, requestProxy(t, func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+key) && r.Header.Get("Range") == ""
		}, func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
			w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(archive[:len(archive)/2])
			w.(http.Flusher).Flush()
			select {
			case held <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done(): // the migration gave up on it
			case <-time.After(20 * time.Second): // nothing gave up on it: send the rest
				_, _ = w.Write(archive[len(archive)/2:])
			}
		}))
		keep := make(chan os.Signal, 1)
		signal.Notify(keep, syscall.SIGTERM)
		defer signal.Stop(keep)
		done := make(chan signalledRun, 1)
		go func() { done <- e.migrateCmd(key, prefix, tempDir) }()
		select {
		case <-held:
		case <-time.After(60 * time.Second):
			t.Fatal("the migration never downloaded the archive")
		}
		require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
		var r signalledRun
		select {
		case r = <-done:
		case <-time.After(60 * time.Second):
			t.Fatal("the migration did not return after SIGTERM")
		}

		require.Error(t, r.err, r.out)
		var stopped *InterruptedError
		require.True(t, errors.As(r.err, &stopped), "%v", r.err)
		assert.Equal(t, ExitTerminated, ExitCode(r.err), "%v", r.err)
		assert.Empty(t, stopped.UploadID, "no upload started")
		assert.ErrorContains(t, r.err, "migration interrupted by SIGTERM before it stored anything")
		assert.ErrorContains(t, r.err, "the original archive is kept")
		assert.Empty(t, extractionDirs(t, tempDir), "the extracted files are removed")
		assert.Empty(t, e.keys(t, prefix), "nothing is stored")
		assert.Empty(t, stateUnder(e.bucket, prefix), "no resume state is saved")
	})
	t.Run("--keep-temp", func(t *testing.T) {
		e := newUploadEmulator(t)
		const key, prefix = "legacy/archive-2314.tar.gz", "migrate-signal-keep-2314"
		putInterruptedArchive(t, e, key)
		tempDir := t.TempDir()

		r := e.signalledMigrate(t, key, prefix, tempDir, syscall.SIGINT, "--keep-temp")
		e.assertMigrateInterrupted(t, r, key, prefix, true)
		assert.Equal(t, ExitInterrupted, ExitCode(r.err), "%v", r.err)
		dirs := extractionDirs(t, tempDir)
		require.Len(t, dirs, 1, "--keep-temp keeps the extracted files")
		assert.ErrorContains(t, r.err, "--keep-temp kept the extracted files in "+dirs[0])
		assert.ErrorContains(t, r.err, "run `cargoship resume "+r.id+"` to finish the upload from them")

		useEndpoint(t, substrateURL)
		out, err := runResumeCmd(t, r.id)
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, r.id)
		require.NoError(t, err, "the resume completes the upload")
		assert.Len(t, m.Files, interruptedFiles)
	})
	// #2314 review: a signal before the upload's first write, as the
	// pipeline checks its upload ID, said the extracted files were removed,
	// though --keep-temp kept them, and named no directory.
	t.Run("--keep-temp, before the upload's first write", func(t *testing.T) {
		e := newUploadEmulator(t)
		const key, prefix = "legacy/archive-2314.tar.gz", "migrate-signal-keep-first-write-2314"
		putLegacyArchive(t, e, key, map[string]string{"a.txt": "cargoship-test 2314 a\n"})
		tempDir := t.TempDir()
		endpoint, held := heldUploadIDCheck(t, prefix)
		useEndpoint(t, endpoint)
		keep := make(chan os.Signal, 1)
		signal.Notify(keep, syscall.SIGTERM)
		defer signal.Stop(keep)
		done := make(chan signalledRun, 1)
		go func() { done <- e.migrateCmd(key, prefix, tempDir, "--keep-temp") }()
		select {
		case <-held:
		case <-time.After(60 * time.Second):
			t.Fatal("the migration's upload never checked its upload ID")
		}
		require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
		var r signalledRun
		select {
		case r = <-done:
		case <-time.After(60 * time.Second):
			t.Fatal("the migration did not return after SIGTERM")
		}

		require.Error(t, r.err, r.out)
		assert.Equal(t, ExitTerminated, ExitCode(r.err), "%v", r.err)
		dirs := extractionDirs(t, tempDir)
		require.Len(t, dirs, 1, "--keep-temp keeps the extracted files")
		assert.ErrorContains(t, r.err, "migration interrupted by SIGTERM before it stored anything: --keep-temp kept "+
			"the extracted files in "+dirs[0])
		assert.NotContains(t, r.err.Error(), "the extracted files are removed")
		assert.Empty(t, stateUnder(e.bucket, prefix), "no resume state is saved")
	})
}

// assertMigrateInterrupted checks what every migration r a signal stopped
// mid-upload says and keeps; kept is whether --keep-temp kept the extracted
// files, and with them the resume state.
func (e *uploadEmulator) assertMigrateInterrupted(t *testing.T, r signalledRun, key, prefix string, kept bool) {
	t.Helper()
	require.Error(t, r.err, "a migration stopped by a signal must say so: %s", r.out)
	var stopped *InterruptedError
	require.True(t, errors.As(r.err, &stopped), "%v", r.err)
	assert.Equal(t, stopped.ExitCode(), ExitCode(r.err))
	assert.Equal(t, r.id, stopped.UploadID)
	if kept {
		assert.ErrorContains(t, r.err, "upload "+r.id+" keeps what it stored, its partial manifest and its local resume state")
		assert.True(t, resume.StateExists(r.id), "the resume state is kept: %v", r.err)
	} else {
		assert.ErrorContains(t, r.err, "upload "+r.id+" keeps what it stored and its partial manifest")
	}
	assert.ErrorContains(t, r.err, "the original archive is kept")
	assert.NotContains(t, r.err.Error(), "--resume", "migrate has no --resume flag")

	partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, r.id)
	require.NoError(t, err, "the partial manifest is saved")
	assert.NotEmpty(t, partial.Chunks, "the partial manifest records the chunk stored before the signal")
	_, err = e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	assert.NoError(t, err, "the original archive is kept")
}
