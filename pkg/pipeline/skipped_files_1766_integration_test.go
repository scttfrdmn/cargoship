//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rewriteOnPut is an http.RoundTripper that rewrites the file at path in
// place, to the same size with a newer modification time, as each PUT of
// the direct object whose key ends in suffix is sent: a file that changes
// during every upload of it (#1015).
type rewriteOnPut struct {
	t      *testing.T
	next   http.RoundTripper
	suffix string
	path   string
	size   int

	// answered rewrites the file once S3 has answered the PUT, so S3
	// stores the bytes sent: the file changed as the PUT ended. Otherwise
	// it is rewritten before the body is sent, and the PUT is refused as
	// S3 refuses a body that no longer matches the checksum the SDK sent
	// with it (BadDigest). That refusal is the transport's (badDigest),
	// not S3's: over TLS the SDK sends a trailing checksum, taken of the
	// bytes as they are sent, so real S3 stores a body that changes as it
	// is sent (#2602).
	answered bool

	mu    sync.Mutex
	puts  int
	mtime time.Time
}

func (r *rewriteOnPut) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, r.suffix) {
		return r.next.RoundTrip(req)
	}
	rewrite := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.puts++
		r.mtime = r.mtime.Add(time.Minute)
		// On the SDK's goroutine: assert, not require (#1834).
		assert.NoError(r.t, rewriteInPlace(r.path, byte('A'+r.puts), r.size, r.mtime))
	}
	if !r.answered {
		rewrite()
		return badDigest(req)
	}
	resp, err := r.next.RoundTrip(req)
	rewrite()
	return resp, err
}

// badDigest answers req, without sending it, as S3 refuses a PUT whose body
// doesn't match the checksum sent with it: 400 BadDigest. The SDK makes of it
// what it makes of S3's or the emulator's refusal, an API error BadDigest in
// a ResponseError of status 400, which WriteRefused takes as storing
// nothing. The body is read in full first, as S3 reads it, and closed.
//
// #2602: a test whose file changes before its PUT is sent can't rely on S3
// to refuse it. Over plain HTTP, the emulator's, the SDK reads the body for
// a checksum header before it sends it, so the changed body doesn't match.
// Over TLS it sends a trailing checksum taken of the bytes as they are sent
// (service/internal/checksum, ComputeInputPayloadChecksum), so real S3
// stores the changed body with a 200.
func badDigest(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, err := io.Copy(io.Discard, req.Body)
		if cerr := req.Body.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fmt.Errorf("read the body of the PUT it refuses: %w", err)
		}
	}
	const id = "CARGOSHIPTESTREFUSAL"
	body := `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<Error><Code>BadDigest</Code><Message>The Content-MD5 or checksum value that you specified did not match what the server received.</Message>` +
		`<RequestId>` + id + `</RequestId><HostId>` + id + `</HostId></Error>`
	return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request",
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: req,
		Header: http.Header{"Content-Type": []string{"application/xml"},
			"X-Amz-Request-Id": []string{id}, "X-Amz-Id-2": []string{id}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
}

// skipped1766 is the S3 client, bucket and region the #1766 tests upload
// with: through rt, when it is set.
func skipped1766(t *testing.T, rt http.RoundTripper) (*s3.Client, string, string) {
	t.Helper()
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	awsCfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		if rt != nil {
			o.HTTPClient = &http.Client{Transport: rt}
		}
	})
	return client, bucket, region
}

// upload1766 runs an upload of src to prefix with cfg as set, and with
// visited as the scan's hook and read as the archiver's.
func upload1766(t *testing.T, client *s3.Client, bucket, region, prefix, src string, set func(*PipelineConfig),
	visited func(string), read func(string, io.Reader) io.Reader) *Result {
	t.Helper()
	cfg := DefaultUploadConfig()
	cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 1, 1
	cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = bucket, prefix, region, client
	cfg.SourcePath = src
	cfg.FileChecksums = true
	cfg.CleanupOnFailure = true // as upload sets it
	if set != nil {
		set(cfg)
	}
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	p.SetScanVisited(visited)
	p.archiveReadHook = read
	result, err := runClosed(context.Background(), p, src)
	require.NoError(t, err)
	return result
}

// restoreAll1766 restores every file m lists into a new directory, checks
// what `verify --deep` checks (runDeepVerify), and returns the restored
// files' contents by base name.
func restoreAll1766(t *testing.T, client *s3.Client, bucket, prefix string, m *manifest.Manifest) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	var targets []string
	for _, f := range m.Files {
		targets = append(targets, f.Path)
	}
	out := t.TempDir()
	stats, err := manifest.NewSelectiveExtractor(m, client, 0).SetBucket(bucket).BatchRestore(ctx, targets, out)
	require.NoError(t, err)
	assert.Equal(t, int64(len(m.Files)), stats.Restored, "reasons: %v", stats.Errors)
	assert.Zero(t, stats.Failed, "reasons: %v", stats.Errors)
	restored := map[string][]byte{}
	require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, rerr := os.ReadFile(p)
			restored[filepath.Base(p)] = b
			return rerr
		}
		return err
	}))

	v := manifest.NewDeepVerifier(m, client).SetBucket(bucket).SetPrefix(prefix)
	if len(m.Chunks) > 0 {
		chunks, err := v.VerifyChunks(ctx)
		require.NoError(t, err)
		assert.True(t, chunks.Passed(), "chunks: %+v", chunks)
	}
	files, err := v.VerifyFiles(ctx)
	require.NoError(t, err)
	assert.True(t, files.Passed(), "files: %+v", files)
	assert.Equal(t, len(m.Files), files.TotalFiles)
	return restored
}

// TestUpload_LeavesOutFilesThatChangeOrVanishAndRecordsTheRest is #1766's
// end to end check. A file that changed while it was read (#2200, #1015),
// one deleted after the scan, and one another file was renamed over (#1732)
// each failed the run: no manifest, the chunks deleted, and a ghostship
// heartbeat red on every cycle of a busy share. The run now stores and
// records every other file and writes its manifest, which doesn't list the
// ones it left out; its result names them (SkippedError, which the commands
// exit 1 with). The rest restores, and `verify --deep` passes, though a
// streamed chunk holds a member the manifest doesn't name. A direct object a
// torn PUT stored is deleted. The next run stores the files as they are
// then. Each archiver path is covered, and direct mode.
func TestUpload_LeavesOutFilesThatChangeOrVanishAndRecordsTheRest(t *testing.T) {
	type tree struct {
		torn  string // changes during each read or PUT, of tornSize bytes or big
		big   int
		gone  string // deleted once the scan has read it
		swap  string // another file renamed over it once the scan has read it
		files []string
	}
	for _, tc := range []struct {
		name     string
		tree     tree
		direct   bool
		answered bool // direct: the file changes once S3 has stored the PUT
	}{
		// A chunk of fewer than 3 files streams each file into the tar,
		// which can't be rewound: the torn member stays, unlisted.
		{"streaming path, changed while it was read", tree{torn: "torn.img", files: []string{"torn.img", "keep.dat"}}, false, false},
		{"streaming path, vanished", tree{gone: "gone.dat", files: []string{"gone.dat", "keep.dat"}}, false, false},
		{"parallel path", tree{torn: "torn.img", gone: "gone.dat", swap: "swap.dat",
			files: []string{"torn.img", "gone.dat", "swap.dat", "keep1.dat", "keep2.dat", "keep3.dat", "keep4.dat"}}, false, false},
		// A chunk whose every file is left out stores nothing: a file over
		// the chunk size (5 MiB, the least) is chunked alone.
		{"a chunk of only files left out", tree{torn: "torn.img", big: 6 << 20,
			files: []string{"keep1.dat", "keep2.dat", "keep3.dat", "torn.img"}}, false, false},
		{"direct mode, each torn PUT is refused", tree{torn: "torn.img", gone: "gone.dat", swap: "swap.dat",
			files: []string{"torn.img", "gone.dat", "swap.dat", "keep1.dat", "keep2.dat", "keep3.dat", "keep4.dat"}}, true, false},
		{"direct mode, S3 stores each PUT", tree{torn: "torn.img", gone: "gone.dat", swap: "swap.dat",
			files: []string{"torn.img", "gone.dat", "swap.dat", "keep1.dat", "keep2.dat", "keep3.dat", "keep4.dat"}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			want := map[string][]byte{}
			size := tornSize
			if tc.tree.big > 0 {
				size = tc.tree.big
			}
			for _, name := range tc.tree.files {
				data := []byte("cargoship-test 1766 " + name)
				if name == tc.tree.torn {
					data = bytes.Repeat([]byte("A"), size)
				}
				require.NoError(t, os.WriteFile(filepath.Join(src, name), data, 0o600))
				want[name] = data
			}
			tornPath := filepath.Join(src, tc.tree.torn)
			var rt http.RoundTripper
			var read func(string, io.Reader) io.Reader
			var puts *rewriteOnPut
			if tc.tree.torn != "" {
				if tc.direct {
					puts = &rewriteOnPut{t: t, next: http.DefaultTransport, suffix: "/files/" + tc.tree.torn,
						path: tornPath, size: size, mtime: time.Now().Add(-time.Hour), answered: tc.answered}
					rt = puts
				} else {
					read = func(p string, r io.Reader) io.Reader {
						if filepath.Base(p) != tc.tree.torn {
							return r
						}
						return rewriteEveryRead(t, p, size)(p, r)
					}
				}
			}
			client, bucket, region := skipped1766(t, rt)
			prefix := fmt.Sprintf("skipped-1766-%d", time.Now().UnixNano())
			visited := func(p string) {
				// On the walk's goroutine: assert, not require (#1834).
				switch filepath.Base(p) {
				case tc.tree.gone:
					assert.NoError(t, os.Remove(p))
				case tc.tree.swap:
					other := filepath.Join(filepath.Dir(src), "swap-1766-"+filepath.Base(src))
					assert.NoError(t, os.WriteFile(other, []byte("cargoship-test 1766 renamed over"), 0o600))
					assert.NoError(t, os.Rename(other, p))
				}
			}
			set := func(cfg *PipelineConfig) {
				if tc.direct {
					KeepDirectUpload(cfg)
					cfg.EnableDirectUpload = true
				} else {
					RequireChunkedUpload(cfg)
				}
				if tc.tree.big > 0 {
					cfg.ForceChunkSizeMB = 5
				}
			}

			result := upload1766(t, client, bucket, region, prefix, src, set, visited, read)
			require.True(t, result.Success, "a run that leaves files out stores the rest: %v", result.Errors)
			// #2880 review, round 7: a chunk of only files left out stored
			// nothing, and is no PUT left unanswered. A torn file's PUT S3
			// stored is one the run doesn't count as stored, so it is, erring
			// high.
			if !tc.answered {
				assert.False(t, result.SentUnanswered, "each PUT the run sent was answered")
			}
			wantLeft := map[string]SkipReason{}
			if tc.tree.torn != "" {
				wantLeft[tc.tree.torn] = SkipChanged
			}
			if tc.tree.gone != "" {
				wantLeft[tc.tree.gone] = SkipVanished
			}
			if tc.tree.swap != "" {
				wantLeft[tc.tree.swap] = SkipReplaced
			}
			assert.Equal(t, wantLeft, skippedReasons(result.SkippedFiles))
			left := result.SkippedError()
			require.NotNil(t, left, "the run's error, which exits 1")
			assert.Equal(t, result.UploadID, left.UploadID)
			t.Log(left)
			kept := len(tc.tree.files) - len(wantLeft)
			assert.Equal(t, int64(kept), result.TotalFiles, "the files stored")

			m, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
			require.NoError(t, err, "the run writes its manifest")
			require.Len(t, m.Files, kept, "it lists every file but those left out")
			assert.Equal(t, int64(kept), int64(m.TotalFiles))
			for _, f := range m.Files {
				_, out := wantLeft[filepath.Base(f.Path)]
				assert.False(t, out, "%s is listed", f.Path)
				assert.NotEmpty(t, f.S3Key, "%s is stored", f.Path)
			}
			if !tc.direct {
				// No chunk is stored but those the manifest records: not one
				// of files all left out.
				list, err := client.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
					Prefix: aws.String(manifest.UploadKey(prefix, result.UploadID, "shard-"))})
				require.NoError(t, err)
				assert.Len(t, list.Contents, len(m.Chunks), "the chunks stored")
				assert.Equal(t, len(m.Chunks), result.ChunksUploaded)
			}
			restored := restoreAll1766(t, client, bucket, prefix, m)
			for name, data := range want {
				if _, out := wantLeft[name]; out {
					assert.NotContains(t, restored, name)
					continue
				}
				assert.True(t, bytes.Equal(data, restored[name]), "%s restores: got %d bytes, want %d", name,
					len(restored[name]), len(data))
			}
			if tc.direct && puts != nil {
				assert.Equal(t, 3, puts.puts, "the torn file was sent three times")
				_, err := client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket),
					Key: aws.String(manifest.UploadKey(prefix, result.UploadID, DirectFilesSegment+"/"+tc.tree.torn))})
				assert.Error(t, err, "no object, which no manifest would name, is left of the torn file")
				assert.Zero(t, result.Undeleted.Objects)
			}

			// The next run stores them as they are then.
			client, _, _ = skipped1766(t, nil)
			again := upload1766(t, client, bucket, region, prefix+"-again", src, set, nil, nil)
			require.True(t, again.Success, "errors: %v", again.Errors)
			assert.Empty(t, again.SkippedFiles)
			assert.Nil(t, again.SkippedError())
			m2, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix+"-again", again.UploadID)
			require.NoError(t, err)
			names := map[string]bool{}
			for _, f := range m2.Files {
				names[filepath.Base(f.Path)] = true
			}
			for name := range wantLeft {
				assert.Equal(t, name != tc.tree.gone, names[name], "%s, as it is now", name)
			}
			there := len(tc.tree.files)
			if tc.tree.gone != "" {
				there--
			}
			assert.Len(t, m2.Files, there, "every file there is")
			restoreAll1766(t, client, bucket, prefix+"-again", m2)
		})
	}
}

// TestUpload_LeavingOutMoreThanTheCapFailsTheRun pins #1766's cap. Files
// vanishing by the hundred look like files being edited, but are what a
// share that unmounts during the run leaves. A run that leaves out more
// than its cap allows, MaxDeletePercent (sync's --max-delete-percent) or 50%,
// fails as it did before: no manifest. 100 turns the cap off, and a sync
// counts the files against the source's (SourceFiles), not its delta's.
func TestUpload_LeavingOutMoreThanTheCapFailsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(*PipelineConfig)
		fails bool
	}{
		{"3 of 4 files left out", nil, true},
		{"the cap off", func(cfg *PipelineConfig) { cfg.MaxDeletePercent = 100 }, false},
		{"3 of a source of 100 files", func(cfg *PipelineConfig) { cfg.SourceFiles = 100 }, false},
		{"a cap of 80%", func(cfg *PipelineConfig) { cfg.MaxDeletePercent = 80 }, false},
		{"a cap of 70%", func(cfg *PipelineConfig) { cfg.MaxDeletePercent = 70 }, true},
	} {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, direct %t", tc.name, direct), func(t *testing.T) {
				src := t.TempDir()
				for _, name := range []string{"a.dat", "b.dat", "c.dat", "d.dat"} {
					require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("cargoship-test 1766 "+name), 0o600))
				}
				client, bucket, region := skipped1766(t, nil)
				prefix := fmt.Sprintf("skipcap-1766-%d", time.Now().UnixNano())
				visited := func(p string) {
					if name := filepath.Base(p); strings.HasSuffix(name, ".dat") && name != "a.dat" {
						assert.NoError(t, os.Remove(p)) // the walk's goroutine (#1834)
					}
				}
				set := func(cfg *PipelineConfig) {
					if direct {
						KeepDirectUpload(cfg)
						cfg.EnableDirectUpload = true
					} else {
						RequireChunkedUpload(cfg)
					}
					if tc.set != nil {
						tc.set(cfg)
					}
				}
				result := upload1766(t, client, bucket, region, prefix, src, set, visited, nil)
				assert.Len(t, result.SkippedFiles, 3)
				_, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
				if !tc.fails {
					require.True(t, result.Success, "errors: %v", result.Errors)
					require.NoError(t, err, "the run records the file it stored")
					assert.NotNil(t, result.SkippedError())
					return
				}
				require.False(t, result.Success, "a run that leaves out 3 of its 4 files fails")
				var capped *SkipCapError
				require.True(t, errors.As(errors.Join(result.Errors...), &capped), "errors: %v", result.Errors)
				t.Log(capped)
				assert.Equal(t, int64(3), capped.Skipped)
				assert.Equal(t, int64(4), capped.Of)
				assert.Error(t, err, "no manifest is written")
				assert.Nil(t, result.SkippedError(), "the run's error is the cap's")
			})
		}
	}
}
