package manifest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putCounter is a minimal S3 endpoint that accepts every request and counts
// the PUTs, so a test can tell whether a manifest reached S3.
type putCounter struct{ puts atomic.Int64 }

func (c *putCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	if r.Method == http.MethodPut {
		c.puts.Add(1)
	}
	w.Header().Set("ETag", `"cargoship-test"`)
	w.WriteHeader(http.StatusOK)
}

func newPutCounter(t *testing.T) (*s3.Client, *putCounter) {
	t.Helper()
	sink := &putCounter{}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}), sink
}

// lowerWriteLimits sets the write-side limits for one test.
func lowerWriteLimits(t *testing.T, l manifestLimits) {
	t.Helper()
	old := writeLimits
	writeLimits = l
	t.Cleanup(func() { writeLimits = old })
}

// limitsManifest has 3 files and 2 chunks.
func limitsManifest(enc *EncryptionMetadata) *Manifest {
	m := &Manifest{Version: ManifestVersion, UploadID: "u-limits", Bucket: "b", Prefix: "p", Encryption: enc}
	for i := range 3 {
		m.Files = append(m.Files, FileEntry{Path: fmt.Sprintf("f%d.txt", i), Size: 1, ChunkID: i % 2, S3Key: "uploads/u-limits/c", ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	for i := range 2 {
		m.Chunks = append(m.Chunks, ChunkEntry{ID: i, S3Key: fmt.Sprintf("uploads/u-limits/c%d", i), FileCount: 1})
	}
	return m
}

var roomy = manifestLimits{files: 1000, chunks: 1000, jsonBytes: 1 << 20, objectBytes: 1 << 20}

// TestManifestWrite_RefusesWhatAReaderRejects pins #1035. The readers cap a
// manifest's file and chunk counts, its JSON size and its object size, but the
// writers never checked: an over-limit upload succeeded and left an archive that
// restore, verify and info reject. Every manifest write, final or partial,
// plaintext or encrypted, must refuse such a manifest before it reaches S3.
func TestManifestWrite_RefusesWhatAReaderRejects(t *testing.T) {
	ctx := context.Background()
	const key = "arn:aws:kms:us-east-1:111122223333:key/k"
	encrypted := func() *EncryptionMetadata {
		return &EncryptionMetadata{Enabled: true, ManifestEncrypted: true, ManifestKMSKeyID: key}
	}
	withLimit := func(f func(*manifestLimits)) manifestLimits {
		l := roomy
		f(&l)
		return l
	}
	tooFewFiles := withLimit(func(l *manifestLimits) { l.files = 2 })
	tooFewChunks := withLimit(func(l *manifestLimits) { l.chunks = 1 })
	smallJSON := withLimit(func(l *manifestLimits) { l.jsonBytes = 64 })
	smallObject := withLimit(func(l *manifestLimits) { l.objectBytes = 64 })

	type write func(t *testing.T, client *s3.Client) error
	final := func(compress bool) write {
		return func(t *testing.T, client *s3.Client) error {
			return limitsManifest(nil).UploadToS3(ctx, client, compress)
		}
	}
	finalEncrypted := func(compress bool) write {
		return func(t *testing.T, client *s3.Client) error {
			return limitsManifest(encrypted()).UploadToS3WithEncryption(ctx, client, &fakeKMS{}, compress)
		}
	}
	snapshot := func(seal bool) write {
		return func(t *testing.T, _ *s3.Client) error {
			b, err := NewBuilderFromExisting(limitsManifest(nil))
			require.NoError(t, err)
			snap, err := b.SnapshotJSON()
			require.NoError(t, err)
			if seal {
				_, err = snap.Encrypted(ctx, &fakeKMS{}, key)
			} else {
				_, err = snap.Compressed()
			}
			return err
		}
	}
	partialEncrypted := func(t *testing.T, _ *s3.Client) error {
		_, err := limitsManifest(nil).EncryptedPartialBytes(ctx, &fakeKMS{}, key)
		return err
	}

	writes := map[string]write{
		"final compressed":            final(true),
		"final uncompressed":          final(false),
		"final encrypted compressed":  finalEncrypted(true),
		"final encrypted":             finalEncrypted(false),
		"partial snapshot":            snapshot(false),
		"partial snapshot encrypted":  snapshot(true),
		"partial encrypted from file": partialEncrypted,
	}
	limits := map[string]manifestLimits{
		"files":  tooFewFiles,
		"chunks": tooFewChunks,
		"json":   smallJSON,
		"object": smallObject,
	}
	for wname, w := range writes {
		t.Run(wname+"/within limits", func(t *testing.T) {
			lowerWriteLimits(t, roomy)
			client, _ := newPutCounter(t)
			require.NoError(t, w(t, client))
		})
		for lname, l := range limits {
			t.Run(wname+"/over "+lname, func(t *testing.T) {
				lowerWriteLimits(t, l)
				client, sink := newPutCounter(t)
				err := w(t, client)
				require.Error(t, err, "a manifest a reader would reject must not be written")
				assert.ErrorIs(t, err, ErrManifestOverLimit)
				assert.Contains(t, err.Error(), "u-limits", "the error names the upload")
				assert.Zero(t, sink.puts.Load(), "nothing may reach S3")
			})
		}
	}
}

// TestWriteLimits_AreTheReadLimits pins that the write side checks exactly the
// readers' limits (#1035): anything looser stores an unreadable archive.
func TestWriteLimits_AreTheReadLimits(t *testing.T) {
	assert.Equal(t, manifestLimits{
		files:       MaxManifestFiles,
		chunks:      MaxManifestChunks,
		jsonBytes:   MaxManifestJSONBytes,
		objectBytes: MaxManifestObjectBytes,
	}, writeLimits)
}
