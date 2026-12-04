package manifest

import (
	"errors"
	"fmt"
	"strings"
)

// ManifestSource is the manifest object a read used, and its form (#1039).
type ManifestSource struct {
	// Bucket and Key locate the object that was read.
	Bucket, Key string
	// Encrypted is true for the KMS-encrypted form. Its AEAD authenticates it,
	// and it is bound to its upload (CSH-SEC-004). Nothing authenticates a
	// plaintext manifest.
	Encrypted bool
	// RelocatedFrom is the upload ID the manifest records when it was read as
	// another upload with DownloadOptions.AllowRelocated, and re-rooted there
	// (#1426); "" when it records the upload it was read as.
	RelocatedFrom string
}

// Form describes the manifest's form.
func (s ManifestSource) Form() string {
	if s.Encrypted {
		return "encrypted (KMS envelope, authenticated)"
	}
	return "plaintext (not authenticated)"
}

// String describes the form and the object read, for verify and info.
func (s ManifestSource) String() string {
	return fmt.Sprintf("%s, s3://%s/%s", s.Form(), s.Bucket, s.Key)
}

// ErrManifestDowngrade marks a plaintext manifest refused because it records
// manifest encryption (#1039).
var ErrManifestDowngrade = errors.New("refusing a possible downgrade to a plaintext manifest")

// manifestEncryptionClaim returns what in m says its manifest was encrypted,
// or "" when nothing does. Data encryption alone (--kms-key-id without
// --encrypt-manifest) is not a claim: that upload's manifest is plaintext.
func manifestEncryptionClaim(m *Manifest) string {
	e := m.Encryption
	switch {
	case e == nil:
		return ""
	case e.ManifestEncrypted:
		return "manifest_encrypted: true"
	case e.ManifestKMSKeyID != "":
		return "a manifest_kms_key_id"
	case e.EncryptedDEK != "":
		return "an encrypted_dek"
	case e.Algorithm != "":
		return "a manifest encryption algorithm"
	}
	return ""
}

// ErrUploadIDMismatch marks a manifest refused because it records an upload ID
// other than the one it was read as (#1426).
var ErrUploadIDMismatch = errors.New("the manifest records a different upload ID")

// UploadIDMismatchError is ErrUploadIDMismatch with the two IDs.
//
// #1426: an upload copied to a new ID under the same prefix (uploads/A/ to
// uploads/B/) keeps a manifest that records A, and every key it names is under
// uploads/A/. Read as B, it resolved to A's objects: verify --deep B passed
// after B's own data was deleted, and delete B removed A's chunks.
type UploadIDMismatchError struct {
	// Requested is the upload the manifest was read as: the ID in its key.
	Requested string
	// Recorded is the upload ID the manifest records.
	Recorded string
	// Location is the manifest object read, "s3://bucket/key", when known.
	Location string
}

func (e *UploadIDMismatchError) Error() string {
	where := "its manifest"
	if e.Location != "" {
		where += " (" + e.Location + ")"
	}
	return fmt.Sprintf("refusing to read upload %s: %s records upload ID %s, so it is a copy or a move of upload %s "+
		"and the objects it names are that upload's, not this one's", e.Requested, where, e.Recorded, e.Recorded)
}

// Unwrap returns ErrUploadIDMismatch.
func (e *UploadIDMismatchError) Unwrap() error { return ErrUploadIDMismatch }

// checkUploadID returns an *UploadIDMismatchError when m, read as upload
// requested from location, records another upload ID.
func checkUploadID(m *Manifest, requested, location string) error {
	if m.UploadID == requested {
		return nil
	}
	return &UploadIDMismatchError{Requested: requested, Recorded: m.UploadID, Location: location}
}

// DownloadOptions are the choices a manifest read takes (#1426).
type DownloadOptions struct {
	// AllowRelocated reads a manifest that records another upload ID than the
	// one it is read as: a copy or a move. Its keys under the recorded upload
	// (uploads/<recorded>/) are re-rooted at the requested one, so it names its
	// own objects, never the original's (see RelocateUploadID). Without it such
	// a manifest is refused with an *UploadIDMismatchError.
	AllowRelocated bool
}

// RelocateUploadID makes m, a manifest that records another upload ID, describe
// upload requested, the one it is stored as (#1426). Every object key it names
// under the recorded upload, "uploads/<recorded>/…" below its prefix, is
// re-rooted at "uploads/<requested>/…", and its UploadID becomes requested. A
// key outside the recorded upload (an ancestor's chunk, a legacy direct
// upload's object at the prefix) is left as it is: the copy shares it with the
// original, which delete's guard sees. Keys are written in their resolved,
// prefix-scoped form, which every reader resolves to the same object.
func RelocateUploadID(m *Manifest, requested string) {
	from := m.UploadID
	if from == requested {
		return
	}
	reroot := func(key string) string { return rerootUploadKey(m.Prefix, m.Bucket, key, from, requested) }
	for i := range m.Chunks {
		m.Chunks[i].S3Key = reroot(m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		m.Files[i].S3Key = reroot(m.Files[i].S3Key)
		m.Files[i].OriginalS3Key = reroot(m.Files[i].OriginalS3Key)
	}
	for i := range m.Shards {
		m.Shards[i].Prefix = reroot(m.Shards[i].Prefix)
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = reroot(m.Shards[i].ChunkKeys[j])
		}
	}
	m.UploadID = requested
}

// rerootUploadKey returns key, a key m names, moved from upload from to upload
// to when it is under "uploads/<from>/" below prefix; otherwise key unchanged.
func rerootUploadKey(prefix, bucket, key, from, to string) string {
	if key == "" || from == "" {
		return key
	}
	resolved := ResolveObjectKey(prefix, bucket, key)
	rel := resolved
	if p := NormalizePrefix(prefix); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(resolved, p+"/"); !ok {
			return key
		}
	}
	rest, ok := strings.CutPrefix(rel, "uploads/"+from+"/")
	if !ok {
		return key
	}
	return UploadKey(prefix, to, rest)
}
