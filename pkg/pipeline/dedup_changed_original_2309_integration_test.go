//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// changeBeforePut is an http.RoundTripper that calls change, once, as the
// first PUT whose path ends in suffix is sent: before the direct uploader
// opens the files queued after that one.
type changeBeforePut struct {
	next   http.RoundTripper
	suffix string
	change func()
	once   sync.Once
}

func (c *changeBeforePut) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, c.suffix) {
		c.once.Do(c.change)
	}
	return c.next.RoundTrip(req)
}

// TestUpload_DedupCopyOfAFileThatChangedAfterItWasHashedIsLeftOut pins
// #2309. With --enable-dedup the scan hashes each file and records a copy
// of another as a reference to it, which only the original is stored for.
// An original that changed after the scan hashed it and before it was read
// to be stored was stored as it was then, and the copy was pointed at that
// object, which doesn't hold the copy's bytes: the upload exited 0, and a
// restore of the copy failed. The copy is now left out (#1766), as changed,
// and the run's result names it, so the command exits 1; the rest restores
// and `verify --deep` passes. Each check the original's entry is compared
// on is covered: its size and modification time, and its checksum, which
// catches a change that keeps both. Direct mode too. #2309 review: without
// checksums, a change that keeps both, the modification time set back, is
// caught by the original's status change time, which can't be.
func TestUpload_DedupCopyOfAFileThatChangedAfterItWasHashedIsLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		direct    bool
		sameStat  bool // the original keeps its size and modification time
		checksums bool
	}{
		{"chunked, a new size and modification time", false, false, true},
		{"chunked, the same size and modification time", false, true, true},
		{"chunked, no checksums", false, false, false},
		{"chunked, the same size and modification time, no checksums", false, true, false},
		{"direct, a new size and modification time", true, false, true},
		{"direct, the same size and modification time", true, true, true},
		{"direct, no checksums", true, false, false},
		{"direct, the same size and modification time, no checksums", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			first := []byte("cargoship-test 2309 the file read first")
			old := bytes.Repeat([]byte("cargoship-test 2309 the original's bytes as hashed "), 1500)
			require.NoError(t, os.WriteFile(filepath.Join(src, "0first.dat"), first, 0o600))
			orig, copyOf := filepath.Join(src, "a.dat"), filepath.Join(src, "b.dat")
			require.NoError(t, os.WriteFile(orig, old, 0o600))
			require.NoError(t, os.WriteFile(copyOf, old, 0o600))
			byChangeTime := tc.sameStat && !tc.checksums // only the change time shows the rewrite
			if byChangeTime {
				requireChangeTime(t, orig) // #2418: on Windows too
			}
			hashedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
			require.NoError(t, os.Chtimes(orig, hashedAt, hashedAt))
			if byChangeTime {
				// #2424 review: so the rewrite during the run, after the
				// hash, gets a later change time on a coarse clock.
				waitForCtimeTick(t, orig)
			}

			newer := bytes.Repeat([]byte("cargoship-test 2309 the original's bytes once changed "), 1700)
			mtime := hashedAt.Add(time.Minute)
			if tc.sameStat {
				newer = bytes.Repeat([]byte{'N'}, len(old))
				mtime = hashedAt
			}
			changed := false
			change := func() {
				// On the archiver's or the SDK's goroutine: assert, not
				// require (#1834).
				changed = assert.NoError(t, os.WriteFile(orig, newer, 0o600)) &&
					assert.NoError(t, os.Chtimes(orig, mtime, mtime))
			}

			var rt http.RoundTripper
			var read func(string, io.Reader) io.Reader
			if tc.direct {
				rt = &changeBeforePut{next: http.DefaultTransport, suffix: "/" + DirectFilesSegment + "/0first.dat", change: change}
			} else {
				var once sync.Once
				read = func(p string, r io.Reader) io.Reader {
					if filepath.Base(p) == "0first.dat" {
						once.Do(change)
					}
					return r
				}
			}
			set := func(cfg *PipelineConfig) {
				cfg.EnableDeduplication = true
				cfg.FileChecksums = tc.checksums
				if tc.direct {
					KeepDirectUpload(cfg)
					cfg.EnableDirectUpload = true
					cfg.DirectUploadWorkers = 1 // 0first.dat is sent before a.dat is opened
				} else {
					RequireChunkedUpload(cfg)
				}
			}
			client, bucket, region := skipped1766(t, rt)
			prefix := "dedup-changed-2309-" + strings.ReplaceAll(tc.name, " ", "-") + "-" +
				time.Now().Format("150405.000000000")
			result := upload1766(t, client, bucket, region, prefix, src, set, nil, read)
			require.True(t, changed, "the original changed after it was hashed")
			require.True(t, result.Success, "a run that leaves a file out stores the rest: %v", result.Errors)
			assert.Equal(t, map[string]SkipReason{"b.dat": SkipChanged}, skippedReasons(result.SkippedFiles),
				"the copy of the original that changed is left out")
			if left := result.SkippedError(); assert.NotNil(t, left, "the run's error, which exits 1") {
				t.Log(left)
			}
			if len(result.SkippedFiles) == 1 {
				assert.Contains(t, result.SkippedFiles[0].Detail, "a.dat")
			}

			m, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
			require.NoError(t, err, "the run writes its manifest")
			names := map[string]bool{}
			for _, f := range m.Files {
				names[filepath.Base(f.Path)] = true
				assert.False(t, f.IsDuplicate, "%s: no copy is listed", f.Path)
			}
			assert.Equal(t, map[string]bool{"0first.dat": true, "a.dat": true}, names, "the files the manifest lists")
			// #2309 review: nor does the manifest's deduplication record count
			// the copy, or record a.dat's object as holding the bytes it hashed.
			if assert.NotNil(t, m.Deduplication) {
				assert.Zero(t, m.Deduplication.DuplicateFiles, "no copy is counted")
				assert.Zero(t, m.Deduplication.BytesSaved)
				assert.Zero(t, m.Deduplication.DeduplicationPct)
				hashed := sha256.Sum256(old)
				assert.NotContains(t, m.Deduplication.FileReferences, hex.EncodeToString(hashed[:]),
					"a.dat's bytes as hashed are no object's")
				assert.Len(t, m.Deduplication.FileReferences, 1, "0first.dat's")
				assert.Equal(t, int64(1), m.Deduplication.UniqueFiles)
			}
			restored := restore2309(t, client, bucket, prefix, m, tc.checksums || !tc.direct)
			assert.True(t, bytes.Equal(newer, restored["a.dat"]), "a.dat restores as it was stored")
			assert.True(t, bytes.Equal(first, restored["0first.dat"]))
			assert.NotContains(t, restored, "b.dat")

			// The next run stores the copy as it is then: a file of its own.
			client, _, _ = skipped1766(t, nil)
			again := upload1766(t, client, bucket, region, prefix+"-again", src, set, nil, nil)
			require.True(t, again.Success, "errors: %v", again.Errors)
			assert.Empty(t, again.SkippedFiles)
			m2, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix+"-again", again.UploadID)
			require.NoError(t, err)
			require.Len(t, m2.Files, 3)
			restored = restore2309(t, client, bucket, prefix+"-again", m2, tc.checksums || !tc.direct)
			assert.True(t, bytes.Equal(old, restored["b.dat"]), "b.dat restores")
		})
	}
}

// restore2309 is restoreAll1766, which checks what `verify --deep` checks
// too, when verifiable. A direct upload's files have no checksum to verify
// without FileChecksums, so otherwise it restores m's files alone.
func restore2309(t *testing.T, client *s3.Client, bucket, prefix string, m *manifest.Manifest, verifiable bool) map[string][]byte {
	t.Helper()
	if verifiable {
		return restoreAll1766(t, client, bucket, prefix, m)
	}
	var targets []string
	for _, f := range m.Files {
		targets = append(targets, f.Path)
	}
	out := t.TempDir()
	stats, err := manifest.NewSelectiveExtractor(m, client, 0).SetBucket(bucket).BatchRestore(context.Background(), targets, out)
	require.NoError(t, err)
	assert.Equal(t, int64(len(m.Files)), stats.Restored, "reasons: %v", stats.Errors)
	restored := map[string][]byte{}
	require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, rerr := os.ReadFile(p)
			restored[filepath.Base(p)] = b
			return rerr
		}
		return err
	}))
	return restored
}

// TestUpload_DedupCopyThatChangedAfterTheScanIsRecordedAsHashed pins #2309's
// sibling. A copy is recorded from the scan, but its content from the hash
// the dedup index took of it later: a file that became a copy of another in
// between was recorded with the size and modification time the scan saw.
// Its bytes were the original's, but restore matches a copy's bytes by its
// size, so it found none, and the upload had exited 0. The copy is now
// recorded as it was hashed, as the archiver records a file as it was read
// (#910).
func TestUpload_DedupCopyThatChangedAfterTheScanIsRecordedAsHashed(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{false: "chunked", true: "direct"}[direct], func(t *testing.T) {
			src := t.TempDir()
			content := bytes.Repeat([]byte("cargoship-test 2309 the original's bytes "), 1500)
			orig, copyOf := filepath.Join(src, "a.dat"), filepath.Join(src, "b.dat")
			require.NoError(t, os.WriteFile(orig, content, 0o600))
			require.NoError(t, os.WriteFile(copyOf, []byte("cargoship-test 2309 b.dat as the scan found it"), 0o600))
			mtime := time.Now().Add(time.Minute)
			visited := func(p string) {
				if filepath.Base(p) == "b.dat" {
					// On the walk's goroutine: assert, not require (#1834).
					assert.NoError(t, os.WriteFile(p, content, 0o600))
					assert.NoError(t, os.Chtimes(p, mtime, mtime))
				}
			}
			set := func(cfg *PipelineConfig) {
				cfg.EnableDeduplication = true
				if direct {
					KeepDirectUpload(cfg)
					cfg.EnableDirectUpload = true
				} else {
					RequireChunkedUpload(cfg)
				}
			}
			client, bucket, region := skipped1766(t, nil)
			prefix := "dedup-rescanned-2309-" + time.Now().Format("150405.000000000")
			result := upload1766(t, client, bucket, region, prefix, src, set, visited, nil)
			require.True(t, result.Success, "errors: %v", result.Errors)
			assert.Empty(t, result.SkippedFiles)

			m, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
			require.NoError(t, err)
			require.Len(t, m.Files, 2)
			for _, f := range m.Files {
				if filepath.Base(f.Path) == "b.dat" {
					assert.True(t, f.IsDuplicate, "b.dat is a copy of a.dat")
					assert.Equal(t, int64(len(content)), f.Size, "b.dat's size as it was hashed")
					assert.True(t, mtime.Equal(f.ModTime), "b.dat's modification time as it was hashed: %s", f.ModTime)
				}
			}
			restored := restoreAll1766(t, client, bucket, prefix, m)
			assert.True(t, bytes.Equal(content, restored["b.dat"]), "b.dat restores")
		})
	}
}
