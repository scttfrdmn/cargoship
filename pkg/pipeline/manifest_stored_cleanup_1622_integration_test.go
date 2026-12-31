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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// errLostResponse is what the SDK sees when a connection drops after S3 has
// answered: it retries, since the request may not have arrived.
var errLostResponse = errors.New("read tcp: connection reset by peer (cargoship-test #1622)")

// manifestWriteFault breaks the writes of the final manifest's key (#1622).
// With store set, the first PUT reaches S3 and is stored; its response is lost
// all the same, and so is each retry's, which never reaches S3. With plant
// set, it runs in place of the first PUT, as another upload of the same ID
// would store its own manifest there. With readsFail, every GET and HEAD of
// the key fails too, so the run can't read back what is stored.
type manifestWriteFault struct {
	next      http.RoundTripper
	key       string // both URL styles end with it
	store     bool
	plant     func() error
	readsFail bool

	mu     sync.Mutex
	puts   int
	stored bool
	reads  int
}

func (f *manifestWriteFault) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/"+f.key) {
		return f.next.RoundTrip(r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		f.puts++
		if f.puts == 1 && f.plant != nil {
			if err := f.plant(); err != nil {
				return nil, err
			}
		}
		if f.puts == 1 && f.store {
			resp, err := f.next.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			f.stored = resp.StatusCode == http.StatusOK
		} else if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
		return nil, errLostResponse
	case http.MethodGet, http.MethodHead:
		if f.readsFail {
			f.reads++
			return nil, errors.New("dial tcp: i/o timeout (cargoship-test #1622)")
		}
	}
	return f.next.RoundTrip(r)
}

func (f *manifestWriteFault) counts() (puts int, stored bool, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts, f.stored, f.reads
}

// lostManifestFixture runs uploads whose final manifest write fault breaks.
type lostManifestFixture struct {
	*modeFixture
	kms    *kms.Client
	keyARN string // the KMS key of an --encrypt-manifest upload
}

func newLostManifestFixture(t *testing.T, encrypt bool) *lostManifestFixture {
	t.Helper()
	f := &lostManifestFixture{modeFixture: newModeFixture(t)}
	if encrypt {
		if substrateURL == "" {
			t.Skip("needs the emulator: it creates a KMS key, which real AWS (the CI role) refuses")
		}
		f.kms = kms.NewFromConfig(f.cfg)
		key, err := f.kms.CreateKey(f.ctx, &kms.CreateKeyInput{})
		require.NoError(t, err)
		f.keyARN = aws.ToString(key.KeyMetadata.Arn)
	}
	return f
}

// lostManifestUpload is one upload of src under prefix, as uploadID.
type lostManifestUpload struct {
	src, prefix, uploadID string
	direct                bool // one object per file, not chunks
	resume                bool // continue uploadID's interrupted upload
}

func (f *lostManifestFixture) config(u lostManifestUpload, client *s3.Client) *PipelineConfig {
	cfg := &PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: f.bucket, S3Prefix: u.prefix, S3Region: f.region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 << 20,
		UploadID: u.uploadID, EnableManifest: true, EnablePartialManifest: true, EnableLocalState: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		CleanupOnFailure: true, // as `cargoship upload` and `cargoship sync` (#1563) run
		SourcePath:       u.src, FileChecksums: true, Quiet: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 256 << 10, MinChunkSize: 128 << 10, MaxChunkSize: 256 << 10,
		},
		EnableMultiPrefix: true, ShardCount: 2, WorkersPerPrefix: 1,
	}
	if u.direct {
		cfg.ForceDirectUpload = true
	} else {
		cfg.DirectUploadMaxFiles = 1
	}
	if f.keyARN != "" {
		cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = f.keyARN, true, f.kms
	}
	if u.resume {
		cfg.ResumeMode, cfg.ResumeUploadID = true, u.uploadID
	}
	return cfg
}

// run runs upload u with fault in front of the emulator. Its error is
// NewPipeline's (a resume of a completed upload is refused there) or Run's.
func (f *lostManifestFixture) run(t *testing.T, u lostManifestUpload, fault *manifestWriteFault) (*Result, error) {
	t.Helper()
	client := f.plain
	if fault != nil {
		fault.next = http.DefaultTransport
		client = s3.NewFromConfig(f.cfg, func(o *s3.Options) {
			o.UsePathStyle = substrateURL != ""
			o.HTTPClient = &http.Client{Transport: fault}
			o.RetryMaxAttempts = 3
		})
	}
	p, err := NewPipeline(f.config(u, client))
	if err != nil {
		return nil, err
	}
	return runClosed(f.ctx, p, u.src)
}

// manifestKey is the key of upload u's final manifest.
func (f *lostManifestFixture) manifestKey(u lostManifestUpload) string {
	name := manifest.ManifestFileNameGZ
	if f.keyARN != "" {
		name = manifest.EncryptedManifestFileNameGZ
	}
	return manifest.UploadKey(u.prefix, u.uploadID, name)
}

func (f *lostManifestFixture) partialKey(u lostManifestUpload) string {
	name := manifest.PartialManifestFileNameGZ
	if f.keyARN != "" {
		name = manifest.PartialEncryptedManifestFileNameGZ
	}
	return manifest.UploadKey(u.prefix, u.uploadID, name)
}

func (f *lostManifestFixture) exists(key string) bool {
	_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
	return err == nil
}

// download reads upload u's stored final manifest.
func (f *lostManifestFixture) download(u lostManifestUpload) (*manifest.Manifest, error) {
	if f.kms != nil {
		return manifest.DownloadFromS3WithDecryption(f.ctx, f.plain, f.kms, f.bucket, u.prefix, u.uploadID)
	}
	return manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, u.prefix, u.uploadID)
}

// assertRestores restores every file of upload u's stored manifest and checks
// it against the source, byte for byte: every object the manifest names is
// still stored.
func (f *lostManifestFixture) assertRestores(t *testing.T, u lostManifestUpload) {
	t.Helper()
	m, err := f.download(u)
	require.NoError(t, err, "the final manifest must be stored and readable")
	want := map[string][]byte{}
	entries, err := os.ReadDir(u.src)
	require.NoError(t, err)
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(u.src, e.Name()))
		require.NoError(t, err)
		want[e.Name()] = b
	}
	var paths []string
	for _, fe := range m.Files {
		paths = append(paths, fe.Path)
	}
	sort.Strings(paths)
	require.Len(t, paths, len(want), "the manifest must list every source file")

	dest := t.TempDir()
	stats, err := manifest.NewSelectiveExtractor(m, f.plain, 0).SetBucket(f.bucket).BatchRestore(f.ctx, paths, dest)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed, "every object the stored manifest names must still be stored: %v", stats.Errors)
	for name, body := range want {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if assert.NoError(t, err, name) {
			assert.True(t, bytes.Equal(body, got), "%s must restore byte for byte", name)
		}
	}
}

func newLostManifestUpload(t *testing.T, name string, direct bool) lostManifestUpload {
	t.Helper()
	u := lostManifestUpload{
		src:      t.TempDir(),
		prefix:   fmt.Sprintf("lost-manifest-1622-%s-%d", name, time.Now().UnixNano()),
		uploadID: fmt.Sprintf("20261204-%d", time.Now().UnixNano()),
		direct:   direct,
	}
	writePrefixedFiles(t, u.src, "f", 8, 64<<10)
	t.Cleanup(func() { _ = resume.DeleteState(u.uploadID) })
	return u
}

// errorsText joins a result's errors.
func errorsText(r *Result) string {
	var b strings.Builder
	for _, err := range r.Errors {
		b.WriteString(err.Error())
		b.WriteString("\n")
	}
	return b.String()
}

// TestUpload_StoredManifestIsNotCleanedUp pins #1622: S3 stored the final
// manifest, but the response to its PUT was lost, and to every retry. The run
// counted as failed, and its cleanup deleted the chunks and direct objects the
// stored manifest names, so the upload's manifest listed data that was gone.
// A manifest at the key that is byte for byte the one this run sent is this
// run's: the upload is complete.
func TestUpload_StoredManifestIsNotCleanedUp(t *testing.T) {
	for _, c := range []struct {
		name            string
		direct, encrypt bool
	}{
		{"chunked", false, false},
		{"direct", true, false},
		{"encrypted manifest", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, c.encrypt)
			u := newLostManifestUpload(t, strings.ReplaceAll(c.name, " ", "-"), c.direct)
			fault := &manifestWriteFault{key: f.manifestKey(u), store: true}

			r, err := f.run(t, u, fault)
			require.NoError(t, err)
			require.NotNil(t, r)
			puts, stored, _ := fault.counts()
			require.True(t, stored, "the test must have stored the first final-manifest PUT")
			require.Greater(t, puts, 1, "the SDK must have retried the write whose response was lost")

			assert.True(t, r.Success, "a manifest this run stored completes the upload: %v", r.Errors)
			assert.False(t, r.Interrupted)
			assert.Equal(t, c.direct, r.DirectUpload)
			f.assertRestores(t, u)
			assert.False(t, f.exists(f.partialKey(u)), "a completed upload removes its partial manifest")
			_, serr := resume.LoadState(u.uploadID)
			assert.Error(t, serr, "a completed upload removes its local resume state")
		})
	}
}

// TestUpload_UnconfirmedManifestDeletesNothing: when the write failed and the
// key can't be read back either, whether the manifest is stored can't be
// told. Nothing may be deleted, since a stored manifest would name all of it,
// and the run is interrupted, not failed, so it keeps its resume state. Its
// error says the manifest may or may not be stored, and the rerun the error
// asks for finishes the upload either way.
func TestUpload_UnconfirmedManifestDeletesNothing(t *testing.T) {
	for _, c := range []struct {
		name   string
		stored bool // the first PUT reached S3
	}{
		{"the manifest is stored", true},
		{"the manifest is not stored", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostManifestFixture(t, false)
			u := newLostManifestUpload(t, "unconfirmed", false)
			fault := &manifestWriteFault{key: f.manifestKey(u), store: c.stored, readsFail: true}

			r, err := f.run(t, u, fault)
			require.NoError(t, err)
			require.NotNil(t, r)
			_, stored, reads := fault.counts()
			require.Equal(t, c.stored, stored)
			assert.Positive(t, reads, "the run must have tried to read the manifest's key back")

			assert.False(t, r.Success)
			assert.True(t, r.Interrupted, "a run that can't tell whether its manifest is stored is interrupted, not failed")
			msg := errorsText(r)
			assert.Contains(t, msg, "may or may not be stored")
			assert.Contains(t, msg, "Nothing was deleted")
			assert.Nil(t, r.CleanupError())
			assert.True(t, f.exists(f.partialKey(u)), "the resume state is kept")
			_, serr := resume.LoadState(u.uploadID)
			assert.NoError(t, serr, "the local resume state is kept")

			// Every object the run stored is still there: --resume finishes the
			// upload when the manifest isn't stored, and finds it complete when
			// it is.
			u.resume = true
			r, err = f.run(t, u, nil)
			if c.stored {
				require.Error(t, err, "the upload is complete; a resume must say so")
				assert.Contains(t, err.Error(), "already completed")
			} else {
				require.NoError(t, err)
				require.True(t, r.Success, "the resume must finish the upload: %v", r.Errors)
				assert.Zero(t, r.ChunksUploaded, "every chunk was kept, so the resume uploads none")
			}
			f.assertRestores(t, u)
		})
	}
}

// TestUpload_ManifestNeverStoredIsCleanedUp: a final manifest write that
// never reached S3 leaves nothing at the key, so the run failed and its
// cleanup deletes what it stored, as before #1622.
func TestUpload_ManifestNeverStoredIsCleanedUp(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "never-stored", false)
	fault := &manifestWriteFault{key: f.manifestKey(u)}

	r, err := f.run(t, u, fault)
	require.NoError(t, err)
	require.NotNil(t, r)
	puts, stored, _ := fault.counts()
	require.False(t, stored)
	require.Positive(t, puts)

	assert.False(t, r.Success)
	assert.False(t, r.Interrupted, "a manifest that is not stored is a failed write")
	assert.Empty(t, f.keys(t, u.prefix), "a failed upload with no manifest deletes what it stored")
}

// TestUpload_AnotherUploadsManifestKeepsObjects: when the object at the key
// is another upload's manifest (the same ID, #1436), that upload's manifest
// names objects at this run's keys, so the run fails and deletes nothing.
func TestUpload_AnotherUploadsManifestKeepsObjects(t *testing.T) {
	f := newLostManifestFixture(t, false)
	u := newLostManifestUpload(t, "another", false)
	foreign := []byte("cargoship-test #1622: another upload's manifest")
	fault := &manifestWriteFault{key: f.manifestKey(u), plant: func() error {
		_, err := f.plain.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(f.bucket),
			Key: aws.String(f.manifestKey(u)), Body: bytes.NewReader(foreign)})
		return err
	}}

	r, err := f.run(t, u, fault)
	require.NoError(t, err)
	require.NotNil(t, r)

	assert.False(t, r.Success)
	assert.False(t, r.Interrupted)
	assert.Contains(t, errorsText(r), "taken by another upload")
	var data int
	for _, k := range f.keys(t, u.prefix) {
		if strings.Contains(k, "/chunk-") {
			data++
		}
	}
	assert.Positive(t, data, "the objects at this upload ID's keys must be kept")
	out, gerr := f.plain.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(f.manifestKey(u))})
	require.NoError(t, gerr)
	defer func() { _ = out.Body.Close() }()
	got, _ := io.ReadAll(out.Body)
	assert.Equal(t, foreign, got, "the other upload's manifest must be untouched")
}
