//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_StoresAgainAFileRewrittenAtItsSizeAndTime_2369 pins #2369. A
// resume skipped a stored chunk, or a direct file, whose files kept their
// size and modification time. A file rewritten in place to the same size,
// with its mtime set back (as rsync --times, a restore from backup or a
// tool that preserves times does), was skipped, and its entry kept the
// interrupted run's checksum. So verify --deep passed, as the stored bytes
// match the checksum recorded for them, and the restore returned the old
// bytes. With checksums recorded (the default), the resume re-reads each
// file it would skip and stores again one whose bytes changed.
func TestResume_StoresAgainAFileRewrittenAtItsSizeAndTime_2369(t *testing.T) {
	for _, tc := range []struct {
		name   string
		direct bool
	}{
		{"chunked", false},
		{"direct", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-2369-%s-%d", tc.name, time.Now().UnixNano())
			id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
			var src string
			if tc.direct {
				src = rewriteSource(t, 20)
				e.interruptedDirectUpload(t, src, prefix, id)
			} else {
				src = interruptedSource(t)
				e.interruptedUploadWith(t, src, prefix, id, func(c *pipeline.PipelineConfig) { c.FileChecksums = true })
			}

			partial, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			stored := storedChecksummedEntry(t, partial)
			path := filepath.FromSlash(stored.Path)
			info, err := os.Stat(path)
			require.NoError(t, err)

			// Rewrite it in place: the same size, new bytes, the old mtime.
			fresh := make([]byte, info.Size())
			_, err = rand.Read(fresh)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, fresh, 0o600))
			require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
			now, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, info.Size(), now.Size())
			require.True(t, info.ModTime().Equal(now.ModTime()), "the test needs the file at its old mtime")

			var out string
			began := time.Now()
			stdout := captureStdout(t, func() { out, err = runResumeCmd(t, id) })
			require.NoError(t, err, stdout+out)
			for _, line := range strings.Split(stdout, "\n") {
				if strings.Contains(line, "Re-read") {
					t.Logf("%s (the resume took %s)", line, time.Since(began).Round(time.Millisecond))
				}
			}
			assert.Contains(t, stdout, ": 1 changed, which this run stores again",
				"the resume says what it re-read of what was stored")

			sum := sha256.Sum256(fresh)
			final, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			for _, f := range final.Files {
				if f.Path == stored.Path {
					assert.Equal(t, hex.EncodeToString(sum[:]), f.Checksum, "the manifest records the file's new checksum")
				}
			}

			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			out, err = runRootCaptured(t, "", "verify", url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			require.NoError(t, err, out)
			got := restoredFile(t, dest, filepath.Base(path))
			assert.True(t, bytes.Equal(fresh, got),
				"the restore returned the bytes the interrupted run stored, not the file's own (%d bytes)", len(got))
		})
	}
}

// rewriteSource is a source of n incompressible 4 KiB files.
func rewriteSource(t *testing.T, n int) string {
	t.Helper()
	src := t.TempDir()
	for i := 0; i < n; i++ {
		buf := make([]byte, 4<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test resume-2369 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	return src
}

// storedChecksummedEntry returns an entry of partial the interrupted run
// stored, with a checksum.
func storedChecksummedEntry(t *testing.T, partial *manifest.Manifest) manifest.FileEntry {
	t.Helper()
	for _, f := range partial.Files {
		if f.S3Key != "" && f.Checksum != "" && !f.IsDuplicate {
			return f
		}
	}
	t.Fatalf("the interrupted run stored no file with a checksum (%d entries)", len(partial.Files))
	return manifest.FileEntry{}
}

// restoredFile returns the bytes of the one file named name restored under
// dest.
func restoredFile(t *testing.T, dest, name string) []byte {
	t.Helper()
	var found []string
	require.NoError(t, filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.Name() == name {
			found = append(found, p)
		}
		return err
	}))
	require.Len(t, found, 1, "restored %s once", name)
	data, err := os.ReadFile(found[0])
	require.NoError(t, err)
	return data
}

// holdAfterFirstFile lets the first direct-mode file object through and
// holds every write of another until the request is cancelled, as
// holdAfterFirstChunk does for chunks.
type holdAfterFirstFile struct {
	next  http.RoundTripper
	mu    sync.Mutex
	first string
	held  int
}

func (h *holdAfterFirstFile) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/files/") {
		h.mu.Lock()
		if h.first == "" {
			h.first = r.URL.Path
		}
		hold := h.first != r.URL.Path
		if hold {
			h.held++
		}
		h.mu.Unlock()
		if hold {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
	return h.next.RoundTrip(r)
}

func (h *holdAfterFirstFile) heldRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// interruptedDirectUpload is interruptedUploadWith for a direct-mode
// upload: it is interrupted once its first file is stored.
func (e *uploadEmulator) interruptedDirectUpload(t *testing.T, src, prefix, id string) {
	t.Helper()
	hold := &holdAfterFirstFile{next: http.DefaultTransport}
	held := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: hold} })
	cfg := pipeline.DefaultUploadConfig()
	cfg.ScannerWorkers, cfg.DirectUploadWorkers = 1, 1
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = e.bucket, prefix, testRegion, held
	cfg.S3StorageClass = "STANDARD"
	cfg.UploadID, cfg.SourcePath = id, src
	cfg.EnablePartialManifest = true
	cfg.ForceDirectUpload = true
	cfg.FileChecksums = true
	p, err := pipeline.NewPipeline(cfg)
	require.NoError(t, err)
	defer func() { _ = p.Close() }() // #3155 review, round 3: the lock of its upload's runs
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.Run(ctx, src)
	}()
	require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 30*time.Second, 10*time.Millisecond,
		"the test needs a second file to hold, or the run just finishes")
	require.Eventually(t, func() bool { _, err := resume.LoadState(id); return err == nil }, 30*time.Second, 20*time.Millisecond)
	interrupt()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}
