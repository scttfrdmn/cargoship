package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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

// ObjectEncryption is the server-side encryption S3 reports for an object
// (#1560).
type ObjectEncryption struct {
	// Algorithm is x-amz-server-side-encryption: AES256, aws:kms or
	// aws:kms:dsse.
	Algorithm string
	// KMSKeyID is the KMS key of an SSE-KMS object, "" for the AWS managed
	// key.
	KMSKeyID string
}

// KMS reports whether the object is stored under a KMS key.
func (e ObjectEncryption) KMS() bool {
	return strings.HasPrefix(e.Algorithm, string(types.ServerSideEncryptionAwsKms))
}

// String describes how the object is stored.
func (e ObjectEncryption) String() string {
	switch {
	case e.KMS() && e.KMSKeyID != "":
		return "with SSE-KMS under " + e.KMSKeyID
	case e.KMS():
		return "with SSE-KMS under the AWS managed key"
	case e.Algorithm == "":
		return "with no server-side encryption reported"
	case e.Algorithm == string(types.ServerSideEncryptionAes256):
		return "with SSE-S3 (AES256), not under a KMS key"
	}
	return "with " + e.Algorithm + ", not under a KMS key"
}

// kmsManifestsSince is when CargoShip began storing every manifest of an
// upload whose data is under a KMS key (--kms-key-id) under that key too: the
// release of v0.44.0 (#1016). Until then a plaintext manifest was stored under
// the bucket's default encryption.
var kmsManifestsSince = time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)

// S3ObjectReader reads objects and their metadata. *s3.Client is one.
type S3ObjectReader interface {
	S3Downloader
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// UnauthenticatedManifestError is ErrManifestDowngrade for a plaintext
// manifest stored without its upload's data KMS key (#1560).
//
// Nothing authenticates a plaintext manifest, and #1039 refuses only one that
// says it was encrypted. One that claims no encryption at all passed verify
// --deep and restore with files left out. But an upload whose data is under a
// KMS key has its manifests stored under that key too, since v0.44.0, and
// storing an object under the key takes the right to use it. So a plaintext
// manifest stored without the key beside data stored under it wasn't written
// by CargoShip: it may have replaced an encrypted manifest (--encrypt-manifest),
// written by someone who can write to the bucket but not use the key.
type UnauthenticatedManifestError struct {
	// UploadID is the version whose manifest is refused.
	UploadID string
	// Location is the manifest object, "s3://bucket/key"; "" when none was found.
	Location string
	// Manifest is how the manifest object is stored.
	Manifest ObjectEncryption
	// Data is how a data object the manifest names is stored, and DataKey is
	// that object's key.
	Data    ObjectEncryption
	DataKey string
	// Err is why the manifest object's storage couldn't be read, when it
	// couldn't.
	Err error
}

func (e *UnauthenticatedManifestError) Error() string {
	data := fmt.Sprintf("upload %s's data is stored %s (object %s)", e.UploadID, e.Data, e.DataKey)
	if e.Err != nil {
		return fmt.Sprintf("%s, and how its plaintext manifest is stored couldn't be checked: %v. Nothing else authenticates "+
			"a plaintext manifest, so it is not trusted", data, e.Err)
	}
	return fmt.Sprintf("%s, but its plaintext manifest %s is stored %s. CargoShip has stored such an upload's "+
		"manifests under its data key since v0.44.0, and nothing authenticates a plaintext manifest, so this one may "+
		"have replaced an encrypted manifest (--encrypt-manifest), written by someone who can't use the key: it is not trusted",
		data, e.Location, e.Manifest)
}

// Unwrap returns ErrManifestDowngrade.
func (e *UnauthenticatedManifestError) Unwrap() error { return ErrManifestDowngrade }

// ManifestStorageGuard is an S3Downloader over an upload's data that checks,
// as each object is read, the manifest it was read through (#1560): when the
// data is under a KMS key and the manifest of its version is plaintext, that
// manifest object must be stored under the same key. See
// UnauthenticatedManifestError.
//
// A data object's version is the upload its key is under (uploads/<id>/), so
// each version of a chain is checked against its own data; an object under no
// upload's manifest is checked against the upload read. A version whose
// manifest is encrypted is not checked: its envelope authenticates it.
//
// A plaintext manifest written before v0.44.0 was stored under the bucket's
// default encryption, so for one that old the guard can't tell, and notes it
// instead. Trust turns a refusal into a note too. The guard reads nothing more
// for data that isn't under a KMS key, and a few HEAD requests per version for
// data that is. Safe for concurrent use.
type ManifestStorageGuard struct {
	c              S3ObjectReader
	bucket, prefix string
	uploadID       string
	failReads      bool
	trust          bool
	since          time.Time

	mu       sync.Mutex
	versions map[string]*storedManifest
	refused  []error
	notes    []string
}

// storedManifest is what the guard found for one version's manifest.
type storedManifest struct {
	uploadID  string
	found     bool
	encrypted bool
	location  string
	enc       ObjectEncryption
	written   time.Time
	err       error
	verdicts  map[ObjectEncryption]error
}

// NewManifestStorageGuard returns the guard for reading the data of upload
// uploadID, whose manifests were read from bucket under prefix, through c.
func NewManifestStorageGuard(c S3ObjectReader, bucket, prefix, uploadID string) *ManifestStorageGuard {
	return &ManifestStorageGuard{c: c, bucket: bucket, prefix: prefix, uploadID: uploadID,
		since: kmsManifestsSince, versions: map[string]*storedManifest{}}
}

// FailReads makes a read of data whose manifest is refused fail with the
// refusal, so restore writes nothing from it. Without it the read goes ahead
// and Err reports the refusal: verify --deep checks all of the data first.
func (g *ManifestStorageGuard) FailReads() *ManifestStorageGuard {
	g.failReads = true
	return g
}

// Trust makes a refusal a note (--trust-plaintext-manifest).
func (g *ManifestStorageGuard) Trust(trust bool) *ManifestStorageGuard {
	g.trust = trust
	return g
}

// GetObject reads the object, and checks its version's manifest when the
// object is under a KMS key.
func (g *ManifestStorageGuard) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := g.c.GetObject(ctx, in, opts...)
	if err != nil {
		return out, err
	}
	enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	if !enc.KMS() {
		return out, nil
	}
	if rerr := g.check(ctx, aws.ToString(in.Key), enc); rerr != nil && g.failReads {
		if out.Body != nil {
			_ = out.Body.Close()
		}
		return nil, rerr
	}
	return out, nil
}

// Err returns the refusals, nil when there were none.
func (g *ManifestStorageGuard) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return errors.Join(g.refused...)
}

// Notes returns what the guard couldn't prove but didn't refuse.
func (g *ManifestStorageGuard) Notes() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.notes...)
}

// CheckObject judges the guard's upload's manifest, read from src, against one
// of its data objects, key, without reading data: the check verify makes
// without --deep (#1581). It HEADs key, and only when that object is under a
// KMS key and src is plaintext, src's object; an encrypted src takes no
// request. It returns the refusal a read of key would get, nil when there is
// none; Notes has what it couldn't prove. A HEAD of key that fails is
// returned as it is, not as a refusal: nothing shows how the data is stored.
func (g *ManifestStorageGuard) CheckObject(ctx context.Context, src ManifestSource, key string) error {
	if src.Encrypted {
		return nil
	}
	out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(g.bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("HEAD s3://%s/%s: %w", g.bucket, key, err)
	}
	enc := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
	if !enc.KMS() {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sm, ok := g.versions[g.uploadID]
	if !ok {
		sm = &storedManifest{uploadID: g.uploadID, verdicts: map[ObjectEncryption]error{},
			location: "s3://" + src.Bucket + "/" + src.Key}
		g.versions[g.uploadID] = sm
		hout, herr := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(src.Bucket), Key: aws.String(src.Key)})
		if herr != nil {
			sm.err = fmt.Errorf("HEAD %s: %w", sm.location, herr)
		} else {
			sm.found = true
			sm.enc = ObjectEncryption{Algorithm: string(hout.ServerSideEncryption), KMSKeyID: aws.ToString(hout.SSEKMSKeyId)}
			sm.written = aws.ToTime(hout.LastModified)
		}
	}
	if sm.encrypted {
		return nil
	}
	if v, ok := sm.verdicts[enc]; ok {
		return v
	}
	v := g.judge(sm, key, enc)
	sm.verdicts[enc] = v
	return v
}

// check judges the manifest of the version data object key belongs to, for
// data stored as enc, once per version and encryption.
func (g *ManifestStorageGuard) check(ctx context.Context, key string, enc ObjectEncryption) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	sm := g.manifestOf(ctx, g.versionOf(key))
	if !sm.found && sm.err == nil && sm.uploadID != g.uploadID {
		sm = g.manifestOf(ctx, g.uploadID)
	}
	if sm.encrypted {
		return nil
	}
	if v, ok := sm.verdicts[enc]; ok {
		return v
	}
	v := g.judge(sm, key, enc)
	sm.verdicts[enc] = v
	return v
}

// judge returns the refusal of sm for data object key stored as enc, or nil.
func (g *ManifestStorageGuard) judge(sm *storedManifest, key string, enc ObjectEncryption) error {
	refusal := &UnauthenticatedManifestError{UploadID: sm.uploadID, Location: sm.location, Manifest: sm.enc,
		Data: enc, DataKey: key, Err: sm.err}
	switch {
	case sm.err != nil:
	case !sm.found:
		refusal.Err = errors.New("no manifest object for it was found")
	case sm.enc.KMS() && sm.enc.KMSKeyID == enc.KMSKeyID:
		return nil
	case sm.written.Before(g.since):
		g.notes = append(g.notes, fmt.Sprintf("upload %s's data is stored %s, and its plaintext manifest %s is stored %s. "+
			"It was written on %s, before v0.44.0, when CargoShip stored the manifest of a --kms-key-id upload that way, "+
			"so nothing shows whether it replaced an encrypted manifest", sm.uploadID, enc, sm.location, sm.enc,
			sm.written.UTC().Format(time.DateOnly)))
		return nil
	}
	if g.trust {
		g.notes = append(g.notes, "trusted on request: "+refusal.Error())
		return nil
	}
	g.refused = append(g.refused, refusal)
	return refusal
}

// versionOf returns the upload data object key is stored under, or the upload
// read when it is under none.
func (g *ManifestStorageGuard) versionOf(key string) string {
	for _, base := range UploadsPrefixes(g.prefix) {
		if rest, ok := strings.CutPrefix(key, base); ok {
			if id, _, ok := strings.Cut(rest, "/"); ok && id != "" {
				return id
			}
		}
	}
	return g.uploadID
}

// manifestOf finds upload id's manifest object the way a read finds it: an
// encrypted one first, then a plaintext one, at the current location before
// the legacy one (see DownloadFromS3WithSource).
func (g *ManifestStorageGuard) manifestOf(ctx context.Context, id string) *storedManifest {
	if sm, ok := g.versions[id]; ok {
		return sm
	}
	sm := &storedManifest{uploadID: id, verdicts: map[ObjectEncryption]error{}}
	g.versions[id] = sm
	for _, names := range [][]string{
		{EncryptedManifestFileNameGZ, EncryptedManifestFileName},
		{ManifestFileNameGZ, ManifestFileName},
	} {
		for _, base := range UploadsPrefixes(g.prefix) {
			for _, name := range names {
				key := base + id + "/" + name
				out, err := g.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(g.bucket), Key: aws.String(key)})
				if isNotFound(err) {
					continue
				}
				sm.location = "s3://" + g.bucket + "/" + key
				if err != nil {
					sm.err = fmt.Errorf("HEAD %s: %w", sm.location, err)
					return sm
				}
				sm.found = true
				sm.encrypted = names[0] == EncryptedManifestFileNameGZ
				sm.enc = ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
				sm.written = aws.ToTime(out.LastModified)
				return sm
			}
		}
	}
	return sm
}
