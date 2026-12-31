//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// failPutsEndingIn is an http.RoundTripper that fails every PUT whose path
// ends in suffix, as S3 refusing it does: a direct file that isn't stored.
type failPutsEndingIn struct {
	next   http.RoundTripper
	suffix string
	failed atomic.Int64
}

func (f *failPutsEndingIn) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, f.suffix) {
		return f.next.RoundTrip(r)
	}
	f.failed.Add(1)
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusInternalServerError,
		Status:     "500 Internal Server Error",
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// TestResume_DedupFileThatBecameACopyIsRecordedAsTheCopy pins #2310. A
// resume with --enable-dedup of a file the interrupted run stored, which has
// since become a byte-for-byte copy of another file, kept the file's stored
// entry: its old bytes, modification time and object. The scan recorded it
// as a copy, which the builder dropped for the key it had preloaded (#447),
// and a copy isn't stored, so it never met the resume's check of a stored
// file against the source. The resume exited 0, a restore returned the old
// bytes, and `verify --deep` passed. The copy's entry now replaces the
// stored one: the file restores as it is, and the object that held its old
// bytes, which no entry names, isn't kept. Direct mode too.
//
// Review of #2344, item 2: so is a resume of the resume, when the first
// resume's final manifest write is refused (#1899). Its partial manifest
// records the file as the copy, so nothing names the old object, which the
// resume that completes deletes and counts: a chunk unbound (#1440), or a
// direct object its sweep of what no manifest names removes (#2004).
func TestResume_DedupFileThatBecameACopyIsRecordedAsTheCopy(t *testing.T) {
	for _, direct := range []bool{false, true} {
		for _, refused := range []bool{false, true} {
			name := map[bool]string{false: "chunked", true: "direct"}[direct]
			if refused {
				name += ", the first resume's manifest refused"
			}
			t.Run(name, func(t *testing.T) {
				runDedupResume2310(t, direct, refused)
			})
		}
	}
}

func runDedupResume2310(t *testing.T, direct, refused bool) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	pathStyle := func(o *s3.Options) { o.UsePathStyle = substrateURL != "" }
	plain := s3.NewFromConfig(cfg, pathStyle)
	var failing http.RoundTripper = &failOneChunk{next: http.DefaultTransport}
	n := 300
	if direct {
		n = 20
		failing = &failPutsEndingIn{next: http.DefaultTransport, suffix: "/" + DirectFilesSegment + "/a010.dat"}
	}
	flaky := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: failing} })

	src := t.TempDir()
	writeRandomFiles(t, src, "a", n, 40*1024)
	prefix := fmt.Sprintf("dedup-resume-2310-%t-%d", direct, time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	newPipe := func(client *s3.Client, resume bool) *Pipeline {
		t.Helper()
		resumeID := ""
		if resume {
			resumeID = uploadID
		}
		pc := &PipelineConfig{
			// One scan worker: the files are hashed in the walk's order, so
			// a000.dat is the original and the file that became its copy is
			// the copy.
			ScannerWorkers: 1, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: uploadID, ResumeMode: resume, ResumeUploadID: resumeID,
			EnableManifest: true, EnablePartialManifest: true, PartialManifestSaveInterval: time.Hour,
			SourcePath: src, DirectUploadMaxFiles: 1, FileChecksums: true,
			EnableDeduplication: true,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
			},
			EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		}
		if direct {
			KeepDirectUpload(pc)
			pc.EnableDirectUpload = true
			pc.DirectUploadMaxFiles = 0
			pc.DirectUploadWorkers = 2
		}
		p, err := NewPipeline(pc)
		require.NoError(t, err)
		return p
	}

	// Run 1: a chunk, or a direct file, isn't stored, so the run stops with
	// a partial manifest.
	r1, err := runClosed(ctx, newPipe(flaky, false), src)
	require.NoError(t, err)
	require.False(t, r1.Success)
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	var stored []manifest.FileEntry
	for _, f := range partial.Files {
		if f.S3Key != "" && filepath.Base(f.Path) != "a000.dat" {
			stored = append(stored, f)
		}
	}
	require.NotEmpty(t, stored, "run 1 must have stored a file other than a000.dat")
	slices.SortFunc(stored, func(a, b manifest.FileEntry) int { return strings.Compare(a.Path, b.Path) })
	became := stored[len(stored)-1] // after a000.dat in the walk
	oldKey := became.S3Key
	t.Logf("%s, stored in %s, becomes a copy of a000.dat", filepath.Base(became.Path), oldKey)

	// The file becomes a copy of a000.dat, an hour later.
	copied, err := os.ReadFile(filepath.Join(src, "a000.dat"))
	require.NoError(t, err)
	becamePath := filepath.Join(src, filepath.Base(became.Path))
	require.NoError(t, os.WriteFile(becamePath, copied, 0o600))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(becamePath, later, later))

	if refused {
		denied := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) {
			o.HTTPClient = &http.Client{Transport: &refuseFinalManifest{next: http.DefaultTransport}}
		})
		rr, err := runClosed(ctx, newPipe(denied, true), src)
		require.NoError(t, err)
		require.False(t, rr.Success, "the first resume's final manifest write is refused")
		kept, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
		require.NoError(t, err, "it keeps its resume state (#1899)")
		for _, f := range kept.Files {
			if f.Path == became.Path {
				require.True(t, f.IsDuplicate, "its partial manifest records %s as the copy", f.Path)
			}
		}
	}

	r2, err := runClosed(ctx, newPipe(plain, true), src)
	require.NoError(t, err)
	require.True(t, r2.Success, "resume errors: %v", r2.Errors)
	var deleted int64
	for _, c := range r2.ReplacedDeleted {
		deleted += c.Objects
	}
	assert.Positive(t, deleted+r2.Swept.Objects, "the resume counts the object it deletes: replaced %d, swept %d",
		deleted, r2.Swept.Objects)
	assert.Zero(t, r2.Undeleted.Objects)

	m, err := manifest.DownloadFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, n, "every source file exactly once")
	for _, f := range m.Files {
		if f.Path == became.Path {
			assert.True(t, f.IsDuplicate, "%s is recorded as the copy it is", f.Path)
			assert.True(t, later.Equal(f.ModTime), "with its modification time: %s", f.ModTime)
			assert.NotEqual(t, oldKey, f.S3Key, "not at the object of its old bytes")
		}
	}
	v := manifest.NewValidator(m).Validate()
	assert.True(t, v.Valid, "validation errors: %v", v.Errors)

	// The object of its old bytes is one no entry names: a chunk the resume
	// stored its other files again of, or its direct object. It isn't kept.
	named := map[string]bool{}
	for _, f := range m.Files {
		named[f.S3Key] = true
	}
	assert.False(t, named[oldKey], "no entry names the object of the old bytes")
	full := oldKey // a direct file's key is the object's; a chunk's is under the prefix
	if !strings.HasPrefix(full, prefix+"/") {
		full = prefix + "/" + full
	}
	_, herr := plain.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(full)})
	assert.True(t, manifest.IsNotFound(herr), "the object of the old bytes is deleted: %v", herr)

	restored := restoreAll1766(t, plain, bucket, prefix, m)
	assert.Len(t, restored, n)
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		want, err := os.ReadFile(filepath.Join(src, e.Name()))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, restored[e.Name()]), "%s restored wrong or missing", e.Name())
	}
}

// refuseFinalManifest is an http.RoundTripper that refuses each PUT of an
// upload's final manifest, 403, as a role without s3:PutObject on it does.
type refuseFinalManifest struct{ next http.RoundTripper }

func (f *refuseFinalManifest) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
		return f.next.RoundTrip(r)
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>injected</Message></Error>`
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Status:     "403 Forbidden",
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// TestResume_DedupCopyThatIsNoLongerOneIsStoredAsItself pins #2310's other
// half, the path of a file that isn't a copy. A run whose final manifest
// write was refused keeps its resume state (#1899): a partial manifest that
// records each copy as one, pointed at its original's object. A file that
// was a copy, and was changed before the resume, is stored by it as a file
// of its own, but the builder kept the preloaded entry (#447), which the
// uploader bound to the new object, and which still said it was a copy. At
// finalize it was pointed at its original's object again: a restore returned
// the original's bytes. The entry is now the file's own.
func TestResume_DedupCopyThatIsNoLongerOneIsStoredAsItself(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{false: "chunked", true: "direct"}[direct], func(t *testing.T) {
			src := t.TempDir()
			content := bytes.Repeat([]byte("cargoship-test 2310 a.dat's bytes "), 1500)
			for name, data := range map[string][]byte{"a.dat": content, "b.dat": content,
				"c.dat": []byte("cargoship-test 2310 c.dat")} {
				require.NoError(t, os.WriteFile(filepath.Join(src, name), data, 0o600))
			}
			ctx := context.Background()
			refused, bucket, region := skipped1766(t, &refuseFinalManifest{next: http.DefaultTransport})
			plain, _, _ := skipped1766(t, nil)
			prefix := fmt.Sprintf("dedup-nocopy-2310-%t-%d", direct, time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			set := func(resume bool) func(*PipelineConfig) {
				return func(cfg *PipelineConfig) {
					cfg.EnableDeduplication = true
					cfg.UploadID = uploadID
					cfg.EnablePartialManifest = true
					cfg.CleanupOnFailure = false
					cfg.ResumeMode = resume
					if resume {
						cfg.ResumeUploadID = uploadID
					}
					if direct {
						KeepDirectUpload(cfg)
						cfg.EnableDirectUpload = true
					} else {
						RequireChunkedUpload(cfg)
					}
				}
			}

			r1 := upload1766(t, refused, bucket, region, prefix, src, set(false), nil, nil)
			require.False(t, r1.Success, "the final manifest's write is refused")
			partial, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
			require.NoError(t, err, "the run keeps its resume state (#1899)")
			var wasCopy bool
			for _, f := range partial.Files {
				if filepath.Base(f.Path) == "b.dat" {
					wasCopy = f.IsDuplicate && f.S3Key != ""
				}
			}
			require.True(t, wasCopy, "the partial manifest records b.dat as a copy of a.dat, stored: %+v", partial.Files)

			// b.dat is no longer a copy.
			changed := []byte("cargoship-test 2310 b.dat as it is now")
			bPath := filepath.Join(src, "b.dat")
			require.NoError(t, os.WriteFile(bPath, changed, 0o600))
			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(bPath, later, later))

			r2 := upload1766(t, plain, bucket, region, prefix, src, set(true), nil, nil)
			require.True(t, r2.Success, "resume errors: %v", r2.Errors)
			m, err := manifest.DownloadFromS3(ctx, plain, bucket, prefix, uploadID)
			require.NoError(t, err)
			require.Len(t, m.Files, 3)
			for _, f := range m.Files {
				if filepath.Base(f.Path) == "b.dat" {
					assert.False(t, f.IsDuplicate, "b.dat is recorded as the file it is now")
					assert.Empty(t, f.DuplicateOfHash)
					assert.Equal(t, int64(len(changed)), f.Size)
				}
			}
			restored := restoreAll1766(t, plain, bucket, prefix, m)
			assert.True(t, bytes.Equal(changed, restored["b.dat"]), "b.dat restores as it is now: got %d bytes",
				len(restored["b.dat"]))
			assert.True(t, bytes.Equal(content, restored["a.dat"]), "a.dat restores")
		})
	}
}
