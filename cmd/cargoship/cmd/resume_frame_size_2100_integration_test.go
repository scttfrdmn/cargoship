//go:build integration

package cmd

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// frameSizeFiles2100 is the number of files tinySource2100 writes: three
// chunks, as the scanner chunks 1,000 files at a time.
const frameSizeFiles2100 = 3000

// tinySource2100 is frameSizeFiles2100 files of 12 bytes each, so at 16-byte
// frames each file's bytes are in one frame of their own, and a restore of
// one reads it with a ranged GET of that frame. It returns the source and
// each file's content, by its path relative to the source.
func tinySource2100(t *testing.T) (string, map[string]string) {
	t.Helper()
	files := make(map[string]string, frameSizeFiles2100)
	for i := range frameSizeFiles2100 {
		files[fmt.Sprintf("f%04d.txt", i)] = fmt.Sprintf("cs2100-%04d\n", i)
	}
	return writeSourceTree(t, files), files
}

// TestResumes_FrameARecordedSizeBelowTheMinimumAtTheDefault pins #2100.
// Since v0.50.0 (#1627) --frame-size is 0 or at least 64 KiB, but a resume
// doesn't read the flag: `cargoship resume` and `create upload --resume`
// restored the frame size the upload's state records with no check, so a
// state a release before v0.50.0 saved with --frame-size 16 resumed at
// 16-byte frames, which S3 stores at about twice the bytes. Now such a size
// resumes at DefaultFrameSize, with one warning that names both sizes, and
// the upload holds chunks of both frame sizes, which every reader reads:
// restore, verify --deep and the ranged GET of a single file's frame.
// `upload --resume` takes --frame-size, never the recorded size, so it framed
// at the default before #2100 too, and doesn't warn.
func TestResumes_FrameARecordedSizeBelowTheMinimumAtTheDefault(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		warns  bool
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}, true},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}, true},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src, want := tinySource2100(t)
			prefix := fmt.Sprintf("resume-2100-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
			// The interrupted run framed at 16 bytes, as a release before
			// v0.50.0 did with --frame-size 16, and its state records that.
			e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.FrameSize = 16 })
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.NotNil(t, st.Settings)
			require.Equal(t, int64(16), st.Settings.FrameSize)
			first := map[string]bool{}
			for _, k := range e.keys(t, prefix) {
				first[k] = true
			}

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			warning := "records a frame size of 16 bytes, below the 64 KiB minimum (#1627), so this resume frames the " +
				"chunks it stores at 16 MiB (16777216 bytes), the default"
			if tc.warns {
				assert.Equal(t, 1, strings.Count(out, warning), "one warning names both sizes:\n%s", out)
			} else {
				assert.NotContains(t, out, warning)
			}

			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			m := ms[0]
			require.Equal(t, id, m.UploadID)
			var tiny, resumed *manifest.FileEntry
			for _, c := range m.Chunks {
				key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
				if first[key] {
					assert.Greater(t, len(c.Frames), 100, "the chunk the interrupted run stored keeps its 16-byte frames")
					tiny = fileOfChunk2100(m, c.S3Key)
					continue
				}
				assert.Len(t, c.Frames, 1, "a chunk the resume stored is framed at 16 MiB, so it is one frame")
				resumed = fileOfChunk2100(m, c.S3Key)
			}
			require.NotNil(t, tiny, "the interrupted run stored a chunk")
			require.NotNil(t, resumed, "the resume stored a chunk")

			// Every reader reads an upload of both frame sizes.
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			restoresAll(t, url, want)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)
			ranged := rangedGets2100(t)
			for _, f := range []*manifest.FileEntry{tiny, resumed} {
				dest := t.TempDir()
				out, err := runOut(t, NewRestoreCmd(), url, dest, "--file", f.Path, "--region", testRegion)
				require.NoError(t, err, out)
				assert.Equal(t, want[filepath.Base(f.Path)], restoredFile2100(t, dest, filepath.Base(f.Path)))
				assert.True(t, ranged.of(manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)),
					"%s is read with a ranged GET of its frame", f.Path)
			}
		})
	}
}

// fileOfChunk2100 is a file m stores in the chunk at s3Key, or nil.
func fileOfChunk2100(m *manifest.Manifest, s3Key string) *manifest.FileEntry {
	for i := range m.Files {
		if m.Files[i].S3Key == s3Key && m.Files[i].Size > 0 {
			return &m.Files[i]
		}
	}
	return nil
}

// restoredFile2100 is the content of the file named base under dest.
func restoredFile2100(t *testing.T, dest, base string) string {
	t.Helper()
	var got string
	require.NoError(t, filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != base {
			return err
		}
		b, err := os.ReadFile(p)
		got = string(b)
		return err
	}))
	return got
}

// rangedKeys2100 records the keys the commands read with a ranged GET.
type rangedKeys2100 struct {
	mu   sync.Mutex
	keys map[string]bool
}

func (r *rangedKeys2100) of(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.keys[key]
}

// rangedGets2100 points the commands at a proxy in front of the emulator
// that records each key a GET with a Range header reads.
func rangedGets2100(t *testing.T) *rangedKeys2100 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	r := &rangedKeys2100{keys: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.Header.Get("Range") != "" {
			// Path-style: /bucket/key.
			parts := strings.SplitN(strings.TrimPrefix(req.URL.Path, "/"), "/", 2)
			if len(parts) == 2 {
				r.mu.Lock()
				r.keys[parts[1]] = true
				r.mu.Unlock()
			}
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return r
}
