//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// collisionEnv is the bucket, clients and helpers the #1436 tests share.
type collisionEnv struct {
	bucket, region string
	cfg            aws.Config
	plain          *s3.Client
}

func newCollisionEnv(t *testing.T) *collisionEnv {
	t.Helper()
	e := &collisionEnv{bucket: os.Getenv("CARGOSHIP_TEST_BUCKET"), region: os.Getenv("AWS_REGION")}
	if e.bucket == "" {
		e.bucket = "cargoship-pipeline-test"
	}
	if e.region == "" {
		e.region = "us-east-1"
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(e.region))
	require.NoError(t, err)
	e.cfg = cfg
	e.plain = s3.NewFromConfig(cfg, e.pathStyle)
	return e
}

func (e *collisionEnv) pathStyle(o *s3.Options) { o.UsePathStyle = substrateURL != "" }

// upload runs a fresh, chunked upload of src under prefix as uploadID.
func (e *collisionEnv) upload(t *testing.T, client *s3.Client, src, prefix, uploadID string) (*Result, error) {
	t.Helper()
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: e.bucket, S3Prefix: prefix, S3Region: e.region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 << 20,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true, // as `cargoship upload` runs
		SourcePath:       src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 256 << 10, MinChunkSize: 128 << 10, MaxChunkSize: 256 << 10,
		},
		EnableMultiPrefix: true, ShardCount: 2, WorkersPerPrefix: 1,
	})
	require.NoError(t, err)
	return runClosed(context.Background(), p, src)
}

// keys lists every object under prefix.
func (e *collisionEnv) keys(t *testing.T, prefix string) []string {
	t.Helper()
	var keys []string
	pager := s3.NewListObjectsV2Paginator(e.plain, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket), Prefix: aws.String(prefix + "/")})
	for pager.HasMorePages() {
		page, err := pager.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	sort.Strings(keys)
	return keys
}

func (e *collisionEnv) get(t *testing.T, key string) []byte {
	t.Helper()
	out, err := e.plain.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err, key)
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	return b
}

// TestUpload_RefusesAnUploadIDInUse pins #1436: a fresh upload never checked
// whether uploads/<id>/ was in use, so one that drew an earlier upload's ID
// replaced its chunks and manifest, orphaned the rest, and both runs reported
// success. Put, Get, Head, List and Delete only.
func TestUpload_RefusesAnUploadIDInUse(t *testing.T) {
	e := newCollisionEnv(t)
	prefix := fmt.Sprintf("upload-id-in-use-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("20261203-%d", time.Now().UnixNano())

	first := t.TempDir()
	writePrefixedFiles(t, first, "first", 30, 32<<10)
	r, err := e.upload(t, e.plain, first, prefix, uploadID)
	require.NoError(t, err)
	require.True(t, r.Success, "first upload: %v", r.Errors)
	before := e.keys(t, prefix)
	manifestKey := manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)
	stored := e.get(t, manifestKey)

	second := t.TempDir()
	writePrefixedFiles(t, second, "second", 3, 32<<10)
	r, err = e.upload(t, e.plain, second, prefix, uploadID)
	if assert.Error(t, err, "a fresh upload must refuse an upload ID that is already in use") {
		assert.Contains(t, err.Error(), "already in use")
		assert.Nil(t, r)
	}

	assert.Equal(t, before, e.keys(t, prefix), "the refused upload must write nothing")
	assert.True(t, bytes.Equal(stored, e.get(t, manifestKey)), "the first upload's manifest must be untouched")
	m, err := manifest.DownloadFromS3(context.Background(), e.plain, e.bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 30)
}

// TestUpload_RefusesAnUploadIDInUseUnderAnotherSpelling pins the #3251 delta
// review's last item: a fresh run's check that its ID is unused
// (manifest.RefuseUsedUploadID) looked under the prefix and in the pre-floor
// trees, but not under the prefix's other spellings. So a run given its
// UploadID by a library caller, of an upload a release before v0.58.0 stored
// under x//y, went ahead under x/y. The check makes the one look every path
// makes (manifest.CheckOldLayouts) now, and refuses the ID as the format
// floor refuses what such a release wrote, writing nothing.
func TestUpload_RefusesAnUploadIDInUseUnderAnotherSpelling(t *testing.T) {
	e := newCollisionEnv(t)
	top := fmt.Sprintf("upload-id-spelling-%d", time.Now().UnixNano())
	prefix, spelled := top+"/y", top+"//y"
	uploadID := fmt.Sprintf("20261203-%016x", time.Now().UnixNano())
	theirs := []string{manifest.UploadKey(spelled, uploadID, manifest.ManifestFileNameGZ),
		manifest.UploadKey(spelled, uploadID, "files/a.txt")}
	for _, k := range theirs {
		_, err := e.plain.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(k), Body: strings.NewReader("cargoship-test 3251 theirs")})
		require.NoError(t, err)
	}
	before := e.keys(t, top)
	require.ElementsMatch(t, theirs, before)

	src := t.TempDir()
	writePrefixedFiles(t, src, "spelled", 3, 32<<10)
	r, err := e.upload(t, e.plain, src, prefix, uploadID)
	if assert.Error(t, err, "a fresh upload must refuse an upload ID in use under another spelling of its prefix") {
		assert.ErrorContains(t, err, "upload ID "+uploadID+" is already in use")
		assert.ErrorContains(t, err, manifest.UploadKey(spelled, uploadID, ""), "the refusal names what it found")
		assert.ErrorContains(t, err, "another spelling of")
		assert.True(t, floor.Refused(err), "refused as the floor refuses: %v", err)
		assert.Nil(t, r)
	}
	assert.Equal(t, before, e.keys(t, top), "the refused upload must write nothing")
}

// plantManifestOnFirstChunk stands in for another upload of the same ID
// finishing first: once the run has stored its first data object, it writes a
// final manifest at the run's manifest key.
type plantManifestOnFirstChunk struct {
	next  http.RoundTripper
	once  sync.Once
	plant func()
	dir   string // "/uploads/<id>/"
}

func (h *plantManifestOnFirstChunk) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := h.next.RoundTrip(r)
	// Both URL styles carry the key in the path ("/bucket/key" or "/key").
	if err == nil && r.Method == http.MethodPut && resp.StatusCode == http.StatusOK &&
		strings.Contains(r.URL.Path, h.dir) && !strings.Contains(r.URL.Path, "/manifest") {
		h.once.Do(h.plant)
	}
	return resp, err
}

// TestUpload_FinalManifestNeverReplacesAnother pins the second half of #1436:
// the final manifest is written with If-None-Match: *, so an upload whose ID
// another upload took while it ran (after the check before its first write)
// can't replace that upload's manifest. It fails instead, and leaves its
// objects alone, since the other upload's share their keys.
func TestUpload_FinalManifestNeverReplacesAnother(t *testing.T) {
	e := newCollisionEnv(t)
	prefix := fmt.Sprintf("upload-id-race-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("20261203-%d", time.Now().UnixNano())
	manifestKey := manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)
	planted := []byte("cargoship-test the other upload's manifest")

	hook := &plantManifestOnFirstChunk{next: http.DefaultTransport, dir: "/uploads/" + uploadID + "/"}
	hook.plant = func() {
		_, err := e.plain.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifestKey), Body: bytes.NewReader(planted)})
		assert.NoError(t, err)
	}
	hooked := s3.NewFromConfig(e.cfg, e.pathStyle, func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: hook} })

	src := t.TempDir()
	writePrefixedFiles(t, src, "race", 20, 32<<10)
	r, err := e.upload(t, hooked, src, prefix, uploadID)
	require.NoError(t, err)
	require.NotNil(t, r)
	assert.False(t, r.Success, "the upload must fail rather than replace another upload's manifest")
	assert.Equal(t, planted, e.get(t, manifestKey), "the other upload's manifest must be untouched")
	var chunks int
	for _, k := range e.keys(t, prefix) {
		if strings.HasSuffix(k, ".tar.zst") {
			chunks++
		}
	}
	assert.Positive(t, chunks, "the run must not delete objects under an upload ID another upload holds")
}
