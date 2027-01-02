//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// fixedChunkMB is the --chunk-size-mb of #1968's uploads, S3's 5 MB part
// minimum, and chunkSizeFiles the files of chunkSizeSource: 48 of 256 KB,
// 12 MB that packs into three chunks of that size. They are big enough that
// the size packs them, not the files-per-chunk limit.
const (
	fixedChunkMB   = 5
	chunkSizeFiles = 48
)

// chunkSizeSource is a source of chunkSizeFiles files of random bytes, which
// don't compress.
func chunkSizeSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for i := 0; i < chunkSizeFiles; i++ {
		buf := make([]byte, 256<<10)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test resume-1968 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	return src
}

// stoppedCreateUpload runs `create upload` of src under prefix with args, and
// stops it once it has stored one chunk: a proxy refuses, with 403, the writes
// of every other chunk. --no-cleanup keeps what it stored and its resume
// state. It returns the upload's ID and the chunk keys it stored.
func (e *uploadEmulator) stoppedCreateUpload(t *testing.T, src, prefix string, args ...string) (string, []string) {
	t.Helper()
	var mu sync.Mutex
	first := ""
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if first == "" {
			first = r.URL.Path
		}
		if r.URL.Path == first {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
		return true
	}))
	out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--no-cleanup"}, args...)...)
	require.Error(t, err, out)
	useEndpoint(t, substrateURL)

	_, stored := splitKeys(e.keys(t, prefix))
	require.Len(t, stored, 1, "the run stored one chunk: %s", out)
	id := strings.Split(strings.TrimPrefix(stored[0], prefix+"/uploads/"), "/")[0]
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	return id, stored
}

// chunkWrites points the commands at a proxy that records the chunk keys
// written through it.
func chunkWrites(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]bool{}
	useEndpoint(t, chunkProxy(t, func(_ http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		seen[r.URL.Path] = true
		return false
	}))
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		var keys []string
		for k := range seen {
			keys = append(keys, k)
		}
		return keys
	}
}

// TestResumes_KeepTheFixedChunkSize pins #1968. `create upload
// --chunk-size-mb N` records N in the upload's resume state (#1492), and only
// `cargoship resume` applied it again. `create upload --resume` and `upload
// --resume` sized the chunks adaptively, so none matched a stored chunk, and
// every file was stored again. Every resume packs the files as the upload
// did now, so the stored chunks are skipped.
func TestResumes_KeepTheFixedChunkSize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
		{"create upload --resume with its own --chunk-size-mb", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id,
				"--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume")
		}},
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-chunk-size-1968-%d", time.Now().UnixNano())
			src := chunkSizeSource(t)
			id, stored := e.stoppedCreateUpload(t, src, prefix, "--chunk-size-mb", fmt.Sprint(fixedChunkMB))
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Equal(t, fixedChunkMB, st.ChunkSizeMB)

			written := chunkWrites(t)
			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			require.Len(t, m.Files, chunkSizeFiles)

			var keys []string
			for _, c := range m.Chunks {
				keys = append(keys, prefix+"/"+c.S3Key)
			}
			// The stored chunk is skipped: the resume writes only the others,
			// and leaves no chunk the manifest doesn't name.
			assert.Subset(t, keys, stored, "the chunk the first run stored is the upload's")
			for _, k := range written() {
				assert.False(t, slices.ContainsFunc(stored, func(s string) bool { return strings.HasSuffix(k, "/"+s) }),
					"the resume stored chunk %s again", k)
			}
			assert.Len(t, written(), len(keys)-len(stored), "the resume stores only the chunks the first run didn't")
			_, data := splitKeys(e.keys(t, prefix))
			assert.ElementsMatch(t, keys, data, "every chunk stored is in the manifest")
			// And the others are packed as the first run packed them.
			assert.Greater(t, len(keys), 2, "the files fill three chunks of %d MB", fixedChunkMB)
			for _, c := range m.Chunks {
				assert.LessOrEqual(t, c.UncompressedSize, int64(fixedChunkMB)<<20,
					"chunk %s is packed to --chunk-size-mb %d", c.S3Key, fixedChunkMB)
			}
		})
	}

	// Without the upload's local resume state (another host), nothing records
	// the size: the partial manifest doesn't. --chunk-size-mb is taken, so the
	// upload's own resumes it.
	t.Run("with no local state, its --chunk-size-mb", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("resume-chunk-size-1968-partial-%d", time.Now().UnixNano())
		src := chunkSizeSource(t)
		id, stored := e.stoppedCreateUpload(t, src, prefix, "--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))

		written := chunkWrites(t)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id,
			"--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		require.NoError(t, err, out)
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Len(t, m.Files, chunkSizeFiles)
		var keys []string
		for _, c := range m.Chunks {
			keys = append(keys, prefix+"/"+c.S3Key)
		}
		assert.Subset(t, keys, stored, "the chunk the first run stored is the upload's")
		assert.Len(t, written(), len(keys)-len(stored), "the resume stores only the chunks the first run didn't")
		assert.NotContains(t, out, "doesn't record the chunk size", "its --chunk-size-mb names it")
	})

	// #1975 review (N2): and without it the rest is packed in adaptive sizes,
	// which match none of the chunks it stored, so it warns.
	t.Run("with no local state and no --chunk-size-mb", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("resume-chunk-size-1968-partial-warn-%d", time.Now().UnixNano())
		src := chunkSizeSource(t)
		id, _ := e.stoppedCreateUpload(t, src, prefix, "--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))

		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		assert.Contains(t, out, "⚠️  Upload "+id+" has no local resume state here, and its partial manifest doesn't "+
			"record the chunk size it was started with, so the rest is packed in adaptive sizes. If it was started "+
			"with --chunk-size-mb, the ")
		assert.Contains(t, out, "and their files are stored again: pass the same --chunk-size-mb to resume it")
	})

	t.Run("another --chunk-size-mb", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("resume-chunk-size-1968-another-%d", time.Now().UnixNano())
		src := chunkSizeSource(t)
		id, _ := e.stoppedCreateUpload(t, src, prefix, "--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--chunk-size-mb", "64")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, fmt.Sprintf("upload %s was started with --chunk-size-mb %d, and --chunk-size-mb is 64; "+
			"resume it without --chunk-size-mb, or with --chunk-size-mb %d, or run it without --resume to start a new upload",
			id, fixedChunkMB, fixedChunkMB))
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})

	// An upload that sized its chunks adaptively, as create upload does
	// without --chunk-size-mb, is resumed so too: a size would match none of
	// the chunks it stored.
	t.Run("a --chunk-size-mb for an adaptive upload", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix := fmt.Sprintf("resume-chunk-size-1968-adaptive-%d", time.Now().UnixNano())
		src := interruptedSource(t) // the files-per-chunk limit packs it into three
		id, _ := e.stoppedCreateUpload(t, src, prefix, "--shards", "2")
		st, err := resume.LoadState(id)
		require.NoError(t, err)
		require.Zero(t, st.ChunkSizeMB)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id,
			"--chunk-size-mb", fmt.Sprint(fixedChunkMB))
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, fmt.Sprintf("upload %s was started with adaptive chunk sizes, and --chunk-size-mb is %d; "+
			"resume it without --chunk-size-mb, or run it without --resume to start a new upload", id, fixedChunkMB))
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	})
}
