package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// BuildSnapshot is the manifest under construction, serialised at one instant
// (#1008).
type BuildSnapshot struct {
	// JSON is the manifest in its ToJSON form.
	JSON []byte
	// UploadID is the manifest's upload ID.
	UploadID string
	// Files and Chunks count the manifest's entries.
	Files, Chunks int
}

// SnapshotJSON serialises the manifest being built while it holds the builder's
// lock, so the upload can keep adding to it (#1008). Build returns the live
// manifest, and serialising that after Build returned raced the uploaders'
// AddChunk and BindChunkFiles: a torn resume snapshot, or a crash on a torn
// slice or string header.
func (b *Builder) SnapshotJSON() (*BuildSnapshot, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	data, err := b.manifest.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("serialize manifest snapshot: %w", err)
	}
	return &BuildSnapshot{
		JSON:     data,
		UploadID: b.manifest.UploadID,
		Files:    len(b.manifest.Files),
		Chunks:   len(b.manifest.Chunks),
	}, nil
}

// ChunkCount returns how many chunks the manifest records so far (thread-safe).
func (b *Builder) ChunkCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.manifest.Chunks)
}

// StoredFileCount returns how many file entries record a stored object (an S3
// key) so far (thread-safe). A direct upload stores its files with no chunks,
// so ChunkCount alone can't tell whether it has stored anything (#1318).
func (b *Builder) StoredFileCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	n := 0
	for i := range b.manifest.Files {
		if b.manifest.Files[i].S3Key != "" {
			n++
		}
	}
	return n
}

// Compressed returns the snapshot as a plaintext partial manifest object: the
// same gzip-compressed JSON that ToJSONCompressed produces.
func (s *BuildSnapshot) Compressed() ([]byte, error) {
	if err := s.checkWriteLimits(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(s.JSON); err != nil {
		return nil, fmt.Errorf("failed to compress JSON: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("failed to close gzip writer: %w", err)
	}
	if err := checkWriteObject(partialWhat, s.UploadID, buf.Len()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Encrypted returns the snapshot as an encrypted partial manifest object, the
// form EncryptedPartialBytes produces, sealed under kmsKeyID (#913).
func (s *BuildSnapshot) Encrypted(ctx context.Context, kmsClient encryption.KMSClient, kmsKeyID string) ([]byte, error) {
	if err := s.checkWriteLimits(); err != nil {
		return nil, err
	}
	return sealPartialJSON(ctx, kmsClient, kmsKeyID, s.UploadID, s.JSON)
}

// checkWriteLimits refuses a snapshot a resume could not read back (#1035).
func (s *BuildSnapshot) checkWriteLimits() error {
	if err := checkWriteCounts(partialWhat, s.UploadID, s.Files, s.Chunks); err != nil {
		return err
	}
	return checkWriteJSON(partialWhat, s.UploadID, len(s.JSON))
}
