//go:build integration

package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// failDeletes refuses every DeleteObjects request, as a policy that denies
// s3:DeleteObject does, and passes the rest on.
type failDeletes struct{ next http.RoundTripper }

func (f failDeletes) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
		body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1,
			ProtoMinor: 1, Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)), Request: r}, nil
	}
	return f.next.RoundTrip(r)
}

// heldFile is a file a data object holds: its name and size.
type heldFile struct {
	name string
	size int64
}

// storedDataObjects returns the data objects stored under upload id at
// prefix, chunks and direct files, each by its key with the files it holds.
func storedDataObjects(ctx context.Context, t *testing.T, client *s3.Client, bucket, prefix, id string) map[string][]heldFile {
	t.Helper()
	stored := map[string][]heldFile{}
	base := manifest.UploadKey(prefix, id, "")
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base)})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			switch {
			case strings.Contains(key, "/"+DirectFilesSegment+"/"):
				stored[key] = []heldFile{{name: path.Base(key), size: aws.ToInt64(o.Size)}}
			case strings.Contains(key, "/chunk-"):
				stored[key] = chunkMembers(ctx, t, client, bucket, key)
			}
		}
	}
	return stored
}

// assertReplacedDeleted checks #2049's wiring (review mutant 1): what a
// resume, r, deleted of interrupted, the data objects the interrupted run
// stored under upload id, is counted in r.ReplacedDeleted, in the class the
// emulator lists it in, beside what the sweep deleted (r.Swept). With every
// delete refused, it is empty.
func assertReplacedDeleted(ctx context.Context, t *testing.T, client *s3.Client, bucket, prefix, id string,
	interrupted map[string][]heldFile, r *Result) {
	t.Helper()
	now := map[string]bool{}
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(manifest.UploadKey(prefix, id, ""))})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			now[aws.ToString(o.Key)] = true
		}
	}
	var deleted int64
	for key := range interrupted {
		if !now[key] {
			deleted++
		}
	}
	var counted int64
	for class, ct := range r.ReplacedDeleted {
		assert.Equal(t, types.StorageClassStandard, class, "the class the emulator lists")
		counted += ct.Objects
	}
	assert.Equal(t, deleted, counted+r.Swept.Objects, "what the resume deleted of what the interrupted run stored, "+
		"counted (ReplacedDeleted: %v, Swept: %+v)", r.ReplacedDeleted, r.Swept)
}

// chunkMembers returns the regular files chunk object key holds.
func chunkMembers(ctx context.Context, t *testing.T, client *s3.Client, bucket, key string) []heldFile {
	t.Helper()
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	raw, err := io.ReadAll(out.Body)
	_ = out.Body.Close()
	require.NoError(t, err)
	var r io.Reader = bytes.NewReader(raw)
	if strings.HasSuffix(key, ".zst") {
		dec, err := zstd.NewReader(r)
		require.NoError(t, err)
		defer dec.Close()
		r = dec
	}
	var held []heldFile
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return held
		}
		require.NoError(t, err, "chunk %s", key)
		if hdr.Typeflag == tar.TypeReg && hdr.Name != ".padding" {
			held = append(held, heldFile{name: path.Base(hdr.Name), size: hdr.Size})
		}
	}
}

// deletedFileCase is an upload interrupted with some of its files stored,
// one of which is then deleted from the source.
type deletedFileCase struct {
	f        *modeFixture
	src      string
	prefix   string
	uploadID string
	resumeOf func(client *s3.Client) *PipelineConfig
	deleted  string // the name of the file deleted
}

// chunkedDeletedFile is 300 files of 40 KiB packed in 1 MiB chunks. One
// chunk fails, so the run stops with the others stored, and one file of a
// stored chunk is deleted.
func chunkedDeletedFile(t *testing.T) *deletedFileCase {
	t.Helper()
	f := newModeFixture(t)
	c := &deletedFileCase{f: f, src: t.TempDir(), prefix: fmt.Sprintf("resume-deleted-%d", time.Now().UnixNano()),
		uploadID: fmt.Sprintf("u-%d", time.Now().UnixNano())}
	writeRandomFiles(t, c.src, "a", 300, 40*1024)
	cfg := func(client *s3.Client, resume bool) *PipelineConfig {
		resumeID := ""
		if resume {
			resumeID = c.uploadID
		}
		return &PipelineConfig{
			ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: f.bucket, S3Prefix: c.prefix, S3Region: f.region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: c.uploadID, ResumeMode: resume, ResumeUploadID: resumeID,
			EnableManifest: true, EnablePartialManifest: true, PartialManifestSaveInterval: time.Hour,
			SourcePath: c.src, DirectUploadMaxFiles: 1,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
			},
			EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		}
	}
	p, err := NewPipeline(cfg(f.client(&failOneChunk{next: http.DefaultTransport}), false))
	require.NoError(t, err)
	r1, err := runClosed(f.ctx, p, c.src)
	require.NoError(t, err)
	require.False(t, r1.Success)
	partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, c.prefix, c.uploadID)
	require.NoError(t, err)
	require.NotEmpty(t, partial.Chunks, "run 1 must have stored some chunks")
	var held []string
	for _, fe := range partial.Files {
		if fe.S3Key == partial.Chunks[0].S3Key {
			held = append(held, filepath.Base(fe.Path))
		}
	}
	require.Greater(t, len(held), 1, "the stored chunk must hold several files")
	c.deleted = held[0]
	require.NoError(t, os.Remove(filepath.Join(c.src, c.deleted)))
	c.resumeOf = func(client *s3.Client) *PipelineConfig { return cfg(client, true) }
	return c
}

// directDeletedFile is 12 direct files of 8 KiB. The run is interrupted with
// 5 of them stored, and one of those is deleted.
func directDeletedFile(t *testing.T) *deletedFileCase {
	t.Helper()
	const files, storedFirst = 12, 5
	f := newModeFixture(t)
	c := &deletedFileCase{f: f, src: t.TempDir(), prefix: fmt.Sprintf("resume-deleted-direct-%d", time.Now().UnixNano()),
		uploadID: fmt.Sprintf("u-%d", time.Now().UnixNano())}
	writePrefixedFiles(t, c.src, "d", files, 8*1024)
	t.Cleanup(func() { _ = resume.DeleteState(c.uploadID) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: c.prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: c.uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: c.src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}
	gate := &directPutGate{next: http.DefaultTransport, allow: storedFirst}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, c.src)
	}()
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		if _, done, held := gate.state(); done != storedFirst || held == 0 {
			return false
		}
		snap, err := builder.SnapshotJSON() // Build would race the uploader's writes
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == storedFirst
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, c.prefix, c.uploadID)
	require.NoError(t, err, "the interrupted run must save its partial manifest")
	var stored []string
	for p := range storedDirectFiles(pm) {
		stored = append(stored, filepath.Base(p))
	}
	require.Len(t, stored, storedFirst)
	slices.Sort(stored)
	c.deleted = stored[0]
	require.NoError(t, os.Remove(filepath.Join(c.src, c.deleted)))
	c.resumeOf = func(client *s3.Client) *PipelineConfig {
		cfg := resumeConfig(t, base, c.uploadID)
		cfg.S3Client = client
		return cfg
	}
	return c
}

// byWayOfALink returns src by way of a link to the directory it is in, as
// /tmp is on macOS. The scan doesn't follow a root that is a link itself.
func byWayOfALink(t *testing.T, src string) string {
	t.Helper()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(filepath.Dir(src), link))
	return filepath.Join(link, filepath.Base(src))
}

// inOtherCase returns src with the case of its parent's letters swapped, the
// same directory on a file system that compares names without case, as
// macOS's and Windows' do by default; elsewhere the test is skipped.
func inOtherCase(t *testing.T, src string) string {
	t.Helper()
	dir, base := filepath.Split(src)
	variant := filepath.Join(strings.Map(func(r rune) rune {
		if u := unicode.ToUpper(r); u != r {
			return u
		}
		return unicode.ToLower(r)
	}, dir), base)
	a, errA := os.Stat(src)
	b, errB := os.Stat(variant)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		t.Skipf("%s is on a file system that compares names by case", src)
	}
	return variant
}

// TestResume_AStoredFileDeletedBeforeTheResume pins #1959. A file the
// interrupted run stored, then deleted from the source, kept its entry in the
// final manifest, bound to the stored chunk, so the chunk stayed too, and its
// other files, which the resume packed into new chunks, were stored and
// billed twice. A resume that succeeds now stores what an uninterrupted run
// of the source would: the version leaves the file out, and the object that
// held it is deleted once the final manifest is stored, a chunk or a direct
// file's. An object it can't delete is said on stderr, and the run's result
// counts it, so the budget ledger records what S3 holds.
//
// #1959 review round 1: the files left out are named on stderr (F3). A
// resume given the source by another spelling, by way of a link or a case
// variant (F2), scans it by the spelling the upload records: it found none
// of the stored files, left them all out, and stored them again under paths
// outside the root the manifest records, which a restore wrote out by their
// whole path.
func TestResume_AStoredFileDeletedBeforeTheResume(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T) *deletedFileCase
		deletesFail bool
		alias       func(t *testing.T, src string) string // the source as the resume is given it
	}{
		{name: "chunked", setup: chunkedDeletedFile},
		{name: "direct", setup: directDeletedFile},
		{name: "chunked, the delete refused", setup: chunkedDeletedFile, deletesFail: true},
		{name: "direct, the delete refused", setup: directDeletedFile, deletesFail: true},
		{name: "chunked, by way of a link", setup: chunkedDeletedFile, alias: byWayOfALink},
		{name: "direct, by way of a link", setup: directDeletedFile, alias: byWayOfALink},
		{name: "chunked, in other case", setup: chunkedDeletedFile, alias: inOtherCase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.setup(t)
			f := c.f
			var rt http.RoundTripper = http.DefaultTransport
			if tc.deletesFail {
				rt = failDeletes{next: rt}
			}
			cfg := c.resumeOf(f.client(rt))
			root := c.src
			if tc.alias != nil {
				root = tc.alias(t, c.src)
				cfg.SourcePath = root
			}
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			interrupted := storedDataObjects(f.ctx, t, f.plain, f.bucket, c.prefix, c.uploadID)
			var r2 *Result
			stderr := captureStderr(t, func() {
				r2, err = runClosed(f.ctx, p, root)
			})
			require.NoError(t, err)
			require.True(t, r2.Success, "resume errors: %v", r2.Errors)
			assertReplacedDeleted(f.ctx, t, f.plain, f.bucket, c.prefix, c.uploadID, interrupted, r2)
			assert.Contains(t, stderr, fmt.Sprintf("⚠️  1 file upload %s stored is not in %s now, so the resume leaves it "+
				"out of the upload:\n     %s\n", c.uploadID, filepath.ToSlash(c.src), c.deleted), "the file left out, named")

			m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, c.prefix, c.uploadID)
			require.NoError(t, err)
			entries, err := os.ReadDir(c.src)
			require.NoError(t, err)
			onDisk := map[string]bool{}
			for _, e := range entries {
				onDisk[e.Name()] = true
			}
			listedFiles := map[string]bool{}
			for _, fe := range m.Files {
				listedFiles[filepath.Base(fe.Path)] = true
			}
			assert.Equal(t, onDisk, listedFiles, "the version lists the files of the source, and only them")
			assert.Equal(t, int64(len(onDisk)), m.TotalFiles)

			// Each file of the source is in one object the manifest lists, and
			// the deleted file in none. The objects a refused delete left are
			// the only others.
			listed := map[string]bool{}
			for _, ch := range m.Chunks {
				listed[objectKeyFor(c.prefix, ch.S3Key)] = true
			}
			for _, fe := range m.Files {
				if strings.Contains(fe.S3Key, "/"+DirectFilesSegment+"/") {
					listed[fe.S3Key] = true
				}
			}
			stored := storedDataObjects(f.ctx, t, f.plain, f.bucket, c.prefix, c.uploadID)
			holders := map[string]int{}
			var heldBytes int64
			var leftOver []string
			for key, held := range stored {
				for _, h := range held {
					heldBytes += h.size
				}
				if !listed[key] {
					leftOver = append(leftOver, key)
					continue
				}
				for _, h := range held {
					holders[h.name]++
				}
			}
			for name := range onDisk {
				assert.Equal(t, 1, holders[name], "%s: the listed objects that hold it", name)
			}
			assert.Zero(t, holders[c.deleted], "no listed object holds the deleted file")
			if tc.deletesFail {
				// The chunk that held the deleted file, and any other stored
				// chunk the resume packed differently.
				require.NotEmpty(t, leftOver, "the objects the refused delete left")
				assert.True(t, slices.ContainsFunc(leftOver, func(key string) bool {
					return slices.ContainsFunc(stored[key], func(h heldFile) bool { return h.name == c.deleted })
				}), "an object left holds the deleted file")
				for _, key := range leftOver {
					assert.Contains(t, stderr, "⚠️  Could not delete s3://"+f.bucket+"/"+key+",")
				}
				assert.Contains(t, stderr, "it may still be stored and billed until you delete it; the budget counts it")
				assert.Equal(t, int64(len(leftOver)), r2.Undeleted.Objects)
			} else {
				assert.Empty(t, leftOver, "every data object stored is one the manifest lists")
				assert.NotContains(t, stderr, "Could not delete")
				assert.Zero(t, r2.Undeleted.Objects)
			}

			// The budget ledger records r2.StoredObjects() objects and, for a
			// resume, its files' bytes and Undeleted's: what S3 holds.
			var ledgerBytes int64
			for _, fe := range m.Files {
				if !fe.IsDuplicate {
					ledgerBytes += fe.Size
				}
			}
			ledgerBytes += r2.Undeleted.Bytes
			assert.Equal(t, int64(len(stored)), r2.StoredObjects(), "the objects the ledger records")
			assert.Equal(t, heldBytes, ledgerBytes, "the bytes the ledger records")
			var classObjects int64
			for _, ct := range r2.StoredByClass {
				classObjects += ct.Objects
			}
			assert.Equal(t, int64(len(stored)), classObjects, "the objects StoredByClass counts (--auto-tier's ledger)")

			// A restore of the version is the source as it is.
			var targets []string
			for _, fe := range m.Files {
				targets = append(targets, fe.Path)
			}
			out := t.TempDir()
			stats, err := manifest.NewSelectiveExtractor(m, f.plain, 0).SetBucket(f.bucket).BatchRestore(f.ctx, targets, out)
			require.NoError(t, err)
			assert.Zero(t, stats.Failed, "reasons: %v", stats.Errors)
			restored := map[string][]byte{}
			require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() {
					b, rerr := os.ReadFile(p)
					rel, _ := filepath.Rel(out, p)
					restored[filepath.ToSlash(rel)] = b // where the restore put it: the source is flat
					return rerr
				}
				return err
			}))
			assert.Len(t, restored, len(onDisk))
			for name := range onDisk {
				want, err := os.ReadFile(filepath.Join(c.src, name))
				require.NoError(t, err)
				assert.True(t, bytes.Equal(want, restored[name]), "%s restored wrong or missing", name)
			}
		})
	}
}

// TestResume_RefusedWhenTheSourceHasNoneOfItsStoredFiles pins #1959 review
// round 1's refusal. A resume whose source holds none of the files the
// interrupted run stored, a volume that isn't mounted or another directory,
// left each of them out of the version and deleted the objects that held
// them. It is now refused before it stores or deletes anything, naming the
// root the upload records and the way on, and its resume state is kept.
func TestResume_RefusedWhenTheSourceHasNoneOfItsStoredFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) *deletedFileCase
		other bool // the source holds other files than the stored ones
	}{
		{name: "chunked, the source empty", setup: chunkedDeletedFile},
		{name: "chunked, other files", setup: chunkedDeletedFile, other: true},
		{name: "direct, other files", setup: directDeletedFile, other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.setup(t)
			f := c.f
			before := storedDataObjects(f.ctx, t, f.plain, f.bucket, c.prefix, c.uploadID)
			require.NotEmpty(t, before)
			require.NoError(t, os.Rename(c.src, c.src+".away"))
			require.NoError(t, os.Mkdir(c.src, 0o750))
			if tc.other {
				writeRandomFiles(t, c.src, "other", 5, 4*1024)
			}

			p, err := NewPipeline(c.resumeOf(f.client(http.DefaultTransport)))
			require.NoError(t, err)
			var r2 *Result
			stderr := captureStderr(t, func() {
				r2, err = runClosed(f.ctx, p, c.src)
			})
			require.Error(t, err, "result: %+v", r2)
			msg := err.Error()
			assert.Contains(t, msg, "and none of them is there now", "what the source lacks")
			assert.Contains(t, msg, " from "+filepath.ToSlash(c.src)+",", "the root the upload records")
			assert.Contains(t, msg, "nothing was stored or deleted, and the resume state is kept")
			assert.Contains(t, msg, "`cargoship resume clean "+c.uploadID+"`", "the way on, for a source that really is empty")
			assert.NotContains(t, stderr, "out of the upload")

			assert.Equal(t, before, storedDataObjects(f.ctx, t, f.plain, f.bucket, c.prefix, c.uploadID),
				"nothing stored or deleted")
			_, err = manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, c.prefix, c.uploadID)
			assert.Error(t, err, "no final manifest")
			_, err = manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, c.prefix, c.uploadID)
			assert.NoError(t, err, "the partial manifest is kept for the resume once the source is back")

			// With the source back, the resume goes ahead.
			require.NoError(t, os.RemoveAll(c.src))
			require.NoError(t, os.Rename(c.src+".away", c.src))
			p, err = NewPipeline(c.resumeOf(f.client(http.DefaultTransport)))
			require.NoError(t, err)
			_ = captureStderr(t, func() {
				r2, err = runClosed(f.ctx, p, c.src)
			})
			require.NoError(t, err)
			assert.True(t, r2.Success, "resume errors: %v", r2.Errors)
		})
	}
}
