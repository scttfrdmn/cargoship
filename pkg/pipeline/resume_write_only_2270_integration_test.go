//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// dataReadsDenied is the S3 a --write-only fleet writer's role sees
// (fleet.WriterIAMPolicy, #1610). The role may s3:GetObject its manifests
// alone, so a HEAD or GET of a data object, a chunk under shard-<n>/ or a
// direct file under files/, is refused, 403 AccessDenied. It may
// s3:ListBucket its own prefix, so a listing goes through, as everything
// else does. It records the data PUTs it lets through, and the reads it
// refuses.
type dataReadsDenied struct {
	next http.RoundTripper

	mu     sync.Mutex
	puts   []string // the path of each data PUT
	denied []string // the method and path of each data read refused
}

func (d *dataReadsDenied) RoundTrip(r *http.Request) (*http.Response, error) {
	path := r.URL.Path
	if !strings.Contains(path, "/shard-") && !strings.Contains(path, "/"+DirectFilesSegment+"/") {
		return d.next.RoundTrip(r)
	}
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		d.mu.Lock()
		d.denied = append(d.denied, r.Method+" "+path)
		d.mu.Unlock()
		body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 2270: the writer's role reads only its manifests</Message></Error>`
		if r.Method == http.MethodHead {
			body = "" // S3 answers a HEAD with no body
		}
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden",
			Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)), Request: r}, nil
	case http.MethodPut:
		d.mu.Lock()
		d.puts = append(d.puts, path)
		d.mu.Unlock()
	}
	return d.next.RoundTrip(r)
}

func (d *dataReadsDenied) state() (puts, denied []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.puts...), append([]string(nil), d.denied...)
}

// storedListingFailsOnce fails the first listing the skip check makes
// (listStoredSizes): the first of root, the upload's root, at S3's default
// page size, which the mode listing (ListedTransferMode) doesn't ask for.
// #2610: it was told apart as the one listing that asked for its keys
// URL-encoded, and every listing asks so now. It fails it as a 503 SlowDown
// that outlasts the SDK's retries does: it answers every attempt the SDK
// makes of that call, one invocation ID, with 503 SlowDown. Every request
// after it goes through.
type storedListingFailsOnce struct {
	next http.RoundTripper
	root string

	mu     sync.Mutex
	failed string // the invocation ID of the call it fails
	fails  int    // the attempts of it it answered 503
}

func (s *storedListingFailsOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	if r.Method != http.MethodGet || q.Get("list-type") != "2" || q.Get("prefix") != s.root || q.Has("max-keys") {
		return s.next.RoundTrip(r)
	}
	id := r.Header.Get("Amz-Sdk-Invocation-Id")
	s.mu.Lock()
	if s.failed == "" {
		s.failed = id
	}
	fail := id == s.failed
	if fail {
		s.fails++
	}
	s.mu.Unlock()
	if !fail {
		return s.next.RoundTrip(r)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code>` +
		`<Message>cargoship-test 2270 review: please reduce your request rate</Message></Error>`
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: r}, nil
}

func (s *storedListingFailsOnce) attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fails
}

// sentTo reports whether one of puts, request paths, is a PUT of key.
func sentTo(puts []string, key string) bool {
	for _, p := range puts {
		if strings.HasSuffix(p, "/"+key) {
			return true
		}
	}
	return false
}

// assertNamesOnlyStored checks that every object the final manifest of
// uploadID names is stored, and returns their full keys.
func assertNamesOnlyStored(t *testing.T, f *modeFixture, prefix, uploadID string, files int) map[string]bool {
	t.Helper()
	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	full := func(k string) string {
		if strings.HasPrefix(k, prefix+"/") {
			return k // a direct file's key is full
		}
		return objectKeyFor(prefix, k)
	}
	named := map[string]bool{}
	for _, c := range m.Chunks {
		named[full(c.S3Key)] = true
	}
	for _, fe := range m.Files {
		named[full(fe.S3Key)] = true
	}
	for key := range named {
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		assert.NoError(t, err, "the final manifest names %s, which must be stored", key)
	}
	return named
}

// TestResume_AWriteOnlyWriterResumesChunks pins #2270 for chunks. Since
// #2201 a resume HEADed each stored chunk it would skip, and failed on any
// answer but a 404. A --write-only fleet writer's role may not HEAD a chunk,
// so `cargoship resume` of a failed cycle, the recovery the fleet guide
// gives, failed on the first stored chunk. The resume, rebuilt as `cargoship
// resume` does, runs with that role's view of S3 here: it lists the upload's
// root instead, skips the chunk that is stored, and uploads again the files
// of one that is gone.
//
// #2270 review: a listing that fails, a 503 SlowDown that outlasts the SDK's
// retries, is made again. The first version made it once a resume, and sent
// every check after a failure to the HEAD the role is refused, so one such
// 503 failed the resume as #2270 did.
func TestResume_AWriteOnlyWriterResumesChunks(t *testing.T) {
	for _, tc := range []struct {
		name          string
		gone          bool
		listFailsOnce bool
	}{
		{"its stored chunk is skipped", false, false},
		{"a stored chunk that is gone is uploaded again", true, false},
		{"a listing that fails once is made again", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const files = 200
			f := newModeFixture(t)
			src := t.TempDir()
			writePrefixedFiles(t, src, "a", files, 40*1024)
			prefix := fmt.Sprintf("resume-write-only-2270-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
			base := PipelineConfig{
				ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
				S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
				UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
				EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
				PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
				SourcePath: src, FileChecksums: true, DirectUploadMaxFiles: 1,
				ChunkingConfig: &chunking.ChunkingConfig{
					Workers: 2, AvailableMemory: 1 << 30,
					TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
				},
				EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
			}

			hold := &holdChunksAfterFirst{next: http.DefaultTransport}
			first := base
			first.S3Client = f.client(hold)
			p, err := NewPipeline(&first)
			require.NoError(t, err)
			partialKey := manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_, _ = runClosed(ctx, p, src)
			}()
			require.Eventually(t, func() bool { return hold.heldRequests() > 0 }, 30*time.Second, 10*time.Millisecond,
				"the test needs a second chunk to hold, or the run just finishes")
			require.Eventually(t, func() bool {
				_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(partialKey)})
				_, serr := resume.LoadState(uploadID)
				return err == nil && serr == nil
			}, 30*time.Second, 20*time.Millisecond, "the first chunk's save of the partial manifest and the local state")
			cancel()
			select {
			case <-finished:
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return after its context was cancelled")
			}

			pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
			require.NoError(t, err)
			var stored []string
			for _, c := range pm.Chunks {
				if c.S3Key != "" && !c.UploadedAt.IsZero() {
					stored = append(stored, objectKeyFor(prefix, c.S3Key))
				}
			}
			require.NotEmpty(t, stored, "the interrupted run recorded a stored chunk")
			if tc.gone {
				for _, key := range stored {
					_, err := f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
					require.NoError(t, err)
				}
			}

			deny := &dataReadsDenied{next: http.DefaultTransport}
			listing := &storedListingFailsOnce{next: deny, root: manifest.UploadKey(prefix, uploadID, "")}
			cfg := resumeConfig(t, base, uploadID)
			cfg.S3Client = f.client(deny)
			if tc.listFailsOnce {
				cfg.S3Client = f.client(listing)
			}
			p, err = NewPipeline(cfg)
			require.NoError(t, err)
			r, err := runClosed(f.ctx, p, src)
			puts, denied := deny.state()
			t.Logf("data reads the role refused: %v", denied)
			require.NoError(t, err, "a write-only writer's resume (data reads refused: %v)", denied)
			require.True(t, r.Success, "a write-only writer's resume must complete; errors: %v", r.Errors)
			if tc.listFailsOnce {
				assert.Positive(t, listing.attempts(), "the test must fail the skip check's first listing")
				assert.Empty(t, denied, "the listing is made again, so no stored chunk is HEADed")
			}

			named := assertNamesOnlyStored(t, f, prefix, uploadID, files)
			for _, key := range stored {
				if tc.gone {
					assert.False(t, named[key], "the final manifest must not name the deleted chunk %s", key)
					continue
				}
				assert.True(t, named[key], "the resume keeps the stored chunk %s, which it skips", key)
				assert.False(t, sentTo(puts, key), "the resume must not send the stored chunk %s again", key)
			}
			if tc.gone {
				assert.Zero(t, r.ChunksSkipped, "the only stored chunk is gone")
			} else {
				assert.Positive(t, r.ChunksSkipped, "the chunk the interrupted run stored must not be sent again")
			}
		})
	}
}

// TestResume_AWriteOnlyWriterResumesDirect is
// TestResume_AWriteOnlyWriterResumesChunks for direct mode (#2270), where the
// writer's policy denies a GetObject of uploads/*/files/* outright. Of the
// files the interrupted run stored, two are deleted and one is written over
// at another size. The resume, with that role's view of S3, skips the two
// left as stored and sends the other three again, past a listing that fails
// once too (#2270 review).
func TestResume_AWriteOnlyWriterResumesDirect(t *testing.T) {
	for _, listFailsOnce := range []bool{false, true} {
		t.Run(fmt.Sprintf("listing fails once %v", listFailsOnce), func(t *testing.T) {
			resumeWriteOnlyDirect(t, listFailsOnce)
		})
	}
}

func resumeWriteOnlyDirect(t *testing.T, listFailsOnce bool) {
	const files, storedFirst = 12, 5
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	prefix := fmt.Sprintf("resume-write-only-direct-2270-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}

	gate := &directPutGate{next: http.DefaultTransport, allow: storedFirst}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == storedFirst && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON()
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == storedFirst
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	var keys []string
	for _, key := range storedDirectFiles(pm) {
		keys = append(keys, key)
	}
	require.Len(t, keys, storedFirst)
	sort.Strings(keys)
	gone, resized, kept := keys[:2], keys[2], keys[3:]
	for _, key := range gone {
		_, err := f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err)
	}
	_, err = f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(resized),
		Body: bytes.NewReader([]byte("cargoship-test 2270: another size"))})
	require.NoError(t, err)

	deny := &dataReadsDenied{next: http.DefaultTransport}
	listing := &storedListingFailsOnce{next: deny, root: manifest.UploadKey(prefix, uploadID, "")}
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(deny)
	if listFailsOnce {
		cfg.S3Client = f.client(listing)
	}
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	puts, denied := deny.state()
	t.Logf("data reads the role refused: %v", denied)
	require.NoError(t, err, "a write-only writer's resume (data reads refused: %v)", denied)
	require.True(t, r.Success, "a write-only writer's resume must complete; errors: %v", r.Errors)
	if listFailsOnce {
		assert.Positive(t, listing.attempts(), "the test must fail the skip check's first listing")
	}

	assert.Len(t, puts, files-storedFirst+len(gone)+1,
		"the resume sends the files that are left, the ones that are gone, and the one of another size")
	for _, key := range append(append([]string(nil), gone...), resized) {
		assert.True(t, sentTo(puts, key), "the resume must send %s again", key)
	}
	for _, key := range kept {
		assert.False(t, sentTo(puts, key), "the resume must skip %s, which is stored at its recorded size", key)
	}
	assertNamesOnlyStored(t, f, prefix, uploadID, files)
	head, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(resized)})
	require.NoError(t, err)
	assert.Equal(t, int64(8*1024), aws.ToInt64(head.ContentLength), "the file written over is stored whole again")
	assertSingleModeNoOrphans(t, f, prefix, uploadID, true)
}
