package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

const (
	// PartialManifestFileNameGZ is the plaintext partial manifest a running
	// upload saves for resume (#157).
	PartialManifestFileNameGZ = "manifest.partial.json.gz"
	// PartialEncryptedManifestFileNameGZ is the partial manifest of an upload
	// with --encrypt-manifest (#913). It used to be written in plaintext, so an
	// interrupted encrypted upload left its full file list readable in S3.
	PartialEncryptedManifestFileNameGZ = "manifest.partial.encrypted.json.gz"
)

// partialIdentity binds an encrypted partial manifest to its upload, distinctly
// from the final manifest's identity, so neither can be substituted for the other.
func partialIdentity(uploadID string) encryption.ManifestIdentity {
	return encryption.ManifestIdentity{UploadID: uploadID + "#partial"}
}

// EncryptedPartialBytes returns m as an encrypted partial manifest object
// (gzip of the encrypted-manifest wrapper), sealed under kmsKeyID (#913).
func (m *Manifest) EncryptedPartialBytes(ctx context.Context, kmsClient encryption.KMSClient, kmsKeyID string) ([]byte, error) {
	if kmsClient == nil || kmsKeyID == "" {
		return nil, fmt.Errorf("encrypt partial manifest: a KMS client and key are required")
	}
	if err := checkWriteCounts(partialWhat, m.UploadID, len(m.Files), len(m.Chunks)); err != nil {
		return nil, err
	}
	plain, err := m.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("serialize partial manifest: %w", err)
	}
	if err := checkWriteJSON(partialWhat, m.UploadID, len(plain)); err != nil {
		return nil, err
	}
	return sealPartialJSON(ctx, kmsClient, kmsKeyID, m.UploadID, plain)
}

// partialWhat names a partial manifest in a write-limit error (#1035).
const partialWhat = "partial manifest"

// sealPartialJSON is EncryptedPartialBytes for a manifest already serialised
// with ToJSON.
func sealPartialJSON(ctx context.Context, kmsClient encryption.KMSClient, kmsKeyID, uploadID string, plain []byte) ([]byte, error) {
	if kmsClient == nil || kmsKeyID == "" {
		return nil, fmt.Errorf("encrypt partial manifest: a KMS client and key are required")
	}
	sealed, err := encryption.NewKMSEncryptor(kmsClient, kmsKeyID).EncryptManifest(ctx, plain, partialIdentity(uploadID))
	if err != nil {
		return nil, fmt.Errorf("encrypt partial manifest: %w", err)
	}
	wrapper, err := json.Marshal(sealed)
	if err != nil {
		return nil, fmt.Errorf("marshal encrypted partial manifest: %w", err)
	}
	if err := checkWriteJSON(partialWhat, uploadID, len(wrapper)); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(wrapper); err != nil {
		return nil, fmt.Errorf("compress encrypted partial manifest: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("compress encrypted partial manifest: %w", err)
	}
	if err := checkWriteObject(partialWhat, uploadID, buf.Len()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecryptPartialManifest parses an object written by EncryptedPartialBytes for
// uploadID.
func DecryptPartialManifest(ctx context.Context, kmsClient encryption.KMSClient, data []byte, uploadID string) (*Manifest, error) {
	m, _, err := DecryptPartialManifestWithKey(ctx, kmsClient, data, uploadID)
	return m, err
}

// DecryptPartialManifestWithKey is DecryptPartialManifest, also returning the
// KMS key that unwrapped the partial's data key (#2364), as
// encryption.DecryptManifestBytesWithKey reports it: "" when KMS didn't
// report it and the envelope names no one key.
func DecryptPartialManifestWithKey(ctx context.Context, kmsClient encryption.KMSClient, data []byte,
	uploadID string) (*Manifest, string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decompress encrypted partial manifest: %w", err)
	}
	defer func() { _ = zr.Close() }()
	wrapper, err := readAllLimited(zr, MaxManifestJSONBytes, "decompressed encrypted partial manifest")
	if err != nil {
		return nil, "", err
	}
	var sealed encryption.EncryptedManifest
	if err := json.Unmarshal(wrapper, &sealed); err != nil {
		return nil, "", fmt.Errorf("parse encrypted partial manifest: %w", err)
	}
	plain, keyID, err := encryption.DecryptManifestBytesWithKey(ctx, kmsClient, &sealed, partialIdentity(uploadID))
	if err != nil {
		return nil, "", floor.PartialManifestRefusal(fmt.Errorf("decrypt partial manifest: %w", err))
	}
	m, err := parseManifestJSON(plain)
	if err != nil {
		return nil, "", floor.PartialManifestRefusal(err)
	}
	return m, keyID, nil
}

// parsePartialCompressed is FromJSONCompressed of data, a partial manifest:
// the format floor's refusal of one a release before v0.58.0 wrote gives a
// partial manifest's way on (floor.PartialManifestRefusal, #3166 review
// round 10), as the interrupted upload it records has no final manifest to
// restore.
func parsePartialCompressed(data []byte) (*Manifest, error) {
	m, err := FromJSONCompressed(data)
	if err != nil {
		return nil, floor.PartialManifestRefusal(err)
	}
	return m, nil
}

// DownloadPartialManifestFromS3WithDecryption loads the partial manifest of an
// upload that used --encrypt-manifest. It reads the encrypted partial, and falls
// back to the plaintext one only when no encrypted partial exists (one written
// before #913). A partial that exists but can't be decrypted is an error, never
// a silent fallback.
func DownloadPartialManifestFromS3WithDecryption(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix, uploadID string) (*Manifest, error) {
	data, err := downloadUploadObject(ctx, s3Client, bucket, prefix, uploadID, PartialEncryptedManifestFileNameGZ)
	if err == nil {
		m, err := DecryptPartialManifest(ctx, kmsClient, data, uploadID)
		if err != nil {
			return nil, err
		}
		markMoved(ctx, s3Client, bucket, prefix, m)
		return m, nil
	}
	if !isNotFound(err) {
		return nil, fmt.Errorf("download encrypted partial manifest: %w", err)
	}
	return DownloadPartialManifestFromS3(ctx, s3Client, bucket, prefix, uploadID)
}

// DownloadRootedPartialManifest is DownloadPartialManifestFromS3WithDecryption
// under rootedUploadsPrefix(prefix), where a release before v0.44.0 stored
// the partial manifest of an upload to s3://b//p it was interrupted in
// (#2132). delete reads it there, as it reads one under p/uploads/, for an
// interrupted upload that may build on the one it deletes (#1625, #2141). It
// is a not-found at a bucket root, which no release stored that way.
func DownloadRootedPartialManifest(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket, prefix,
	uploadID string) (*Manifest, error) {
	return DownloadRootedPartialManifestUnder(ctx, s3Client, kmsClient, bucket, prefix, rootedUploadsPrefix(prefix), uploadID)
}

// DownloadRootedPartialManifestUnder is DownloadRootedPartialManifest under
// base, one of RootedUploadsPrefixes(prefix): "/p//uploads/" is where a sync
// before v0.44.0 stored the partial manifest of an upload to s3://b//p/ it
// was interrupted in (#2545). It is a not-found for a base "".
func DownloadRootedPartialManifestUnder(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient, bucket,
	prefix, base, uploadID string) (*Manifest, error) {
	if base == "" {
		return nil, fmt.Errorf("no partial manifest of upload %s under s3://%s//: %w", uploadID, bucket,
			&types.NoSuchKey{Message: aws.String("no rooted uploads prefix at a bucket root")})
	}
	root := base + uploadID + "/"
	data, err := downloadS3Object(ctx, s3Client, bucket, root+PartialEncryptedManifestFileNameGZ)
	var m *Manifest
	switch {
	case err == nil:
		if m, err = DecryptPartialManifest(ctx, kmsClient, data, uploadID); err != nil {
			return nil, err
		}
	case !isNotFound(err):
		return nil, fmt.Errorf("download encrypted partial manifest: %w", err)
	default:
		if data, err = downloadS3Object(ctx, s3Client, bucket, root+PartialManifestFileNameGZ); err != nil {
			return nil, fmt.Errorf("failed to download partial manifest from S3: %w", err)
		}
		if m, err = parsePartialCompressed(data); err != nil {
			return nil, err
		}
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, nil
}

// encryptedPartialsSince is when every --encrypt-manifest upload's partial
// manifest was stored encrypted: the release of v0.43.0 (#913). Until then
// each was stored in plaintext.
var encryptedPartialsSince = time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)

// DownloadPartialManifestSealedUnder loads the partial manifest of upload
// uploadID, an --encrypt-manifest upload under KMS key keyID, to resume it
// (#2364). The partial records what the interrupted run stored, which the
// resume skips and its final manifest names, sealed under keyID.
// DownloadPartialManifestFromS3WithDecryption reads one under any key the
// caller can decrypt with, and a plaintext one where there is no encrypted
// one, which resumes used to trust. Anyone who may write to the bucket and
// seal a partial under a second key the writer may decrypt with could store
// one in its place, as could anyone at all with a plaintext one, steering
// what the resume skips and what its manifest names.
//
// So here an encrypted partial sealed under another key than keyID is refused
// (*PartialManifestKeyError), as is one whose key KMS didn't report. keyID is
// compared as encryption.SameKey compares keys. An alias is resolved to the
// key it points at now (encryption.ResolveKey), which is the key the
// interrupted run sealed under unless the alias has been re-pointed since. A
// plaintext partial, read only when there is no encrypted one, is refused
// when S3 dates it since v0.43.0, when every --encrypt-manifest upload's
// partial was encrypted (ErrManifestDowngrade). An earlier one is the
// partial of a run of an earlier release, read as it was.
func DownloadPartialManifestSealedUnder(ctx context.Context, s3Client *s3.Client, kmsClient encryption.KMSClient,
	bucket, prefix, uploadID, keyID string) (*Manifest, error) {
	data, key, _, err := downloadPartialObject(ctx, s3Client, bucket, prefix, uploadID, PartialEncryptedManifestFileNameGZ)
	switch {
	case err == nil:
		m, sealed, err := DecryptPartialManifestWithKey(ctx, kmsClient, data, uploadID)
		if err != nil {
			return nil, err
		}
		if err := judgePartialKey(ctx, kmsClient, uploadID, "s3://"+bucket+"/"+key, sealed, keyID); err != nil {
			return nil, err
		}
		markMoved(ctx, s3Client, bucket, prefix, m)
		return m, nil
	case !isNotFound(err):
		return nil, fmt.Errorf("download encrypted partial manifest: %w", err)
	}
	data, key, stored, err := downloadPartialObject(ctx, s3Client, bucket, prefix, uploadID, PartialManifestFileNameGZ)
	if err != nil {
		return nil, fmt.Errorf("failed to download partial manifest from S3: %w", err)
	}
	// #2403 review item 2: one S3 gives no date for is refused too. It was
	// taken for one stored before v0.43.0, and read.
	if stored.IsZero() || !stored.Before(encryptedPartialsSince) {
		when := "stored " + stored.UTC().Format(time.RFC3339)
		if stored.IsZero() {
			when = "which S3 gave no date for (no Last-Modified), so whether it was stored before v0.43.0 can't be told"
		}
		return nil, fmt.Errorf("%w: upload %s was started with --encrypt-manifest, but its partial manifest, which records "+
			"what its interrupted run stored, is a plaintext one, s3://%s/%s, %s. Every --encrypt-manifest upload's "+
			"partial manifest has been encrypted since v0.43.0 (#913), and nothing authenticates a plaintext one: anyone who "+
			"may write to the bucket can store one, steering which files the resume skips and what its manifest names, so "+
			"it is not trusted. If a release before v0.43.0 ran the interrupted upload, start the upload again as a new one "+
			"(without --resume), and remove its resume state with `cargoship resume clean %s`",
			ErrManifestDowngrade, uploadID, bucket, key, when, shellarg.Quote(uploadID))
	}
	m, err := parsePartialCompressed(data)
	if err != nil {
		return nil, err
	}
	markMoved(ctx, s3Client, bucket, prefix, m)
	return m, nil
}

// downloadPartialObject reads object name of upload uploadID as
// downloadUploadObject does, also returning the key it read and when S3 says
// the object was stored.
func downloadPartialObject(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID,
	name string) ([]byte, string, time.Time, error) {
	var err error
	for _, key := range uploadKeyCandidates(prefix, uploadID, name) {
		var data []byte
		var stored time.Time
		if data, _, stored, err = downloadS3ObjectStored(ctx, s3Client, bucket, key); err == nil || !isNotFound(err) {
			return data, key, stored, err
		}
	}
	return nil, "", time.Time{}, err
}

// judgePartialKey refuses the partial manifest of upload uploadID, read from
// location, unless KMS key sealed, which unwrapped its data key, is keyID,
// the upload's own (DownloadPartialManifestSealedUnder).
func judgePartialKey(ctx context.Context, kmsClient encryption.KMSClient, uploadID, location, sealed, keyID string) error {
	if encryption.SameKey(sealed, keyID) {
		return nil
	}
	e := &PartialManifestKeyError{UploadID: uploadID, Location: location, Key: sealed, Want: keyID}
	if sealed == "" {
		return e
	}
	resolved, err := encryption.ResolveKey(ctx, kmsClient, keyID, partialIdentity(uploadID))
	if err != nil {
		return fmt.Errorf("check upload %s's partial manifest %s, sealed under KMS key %s, against the upload's key: %w",
			uploadID, location, sealed, err)
	}
	if encryption.SameKey(sealed, resolved) {
		return nil
	}
	if resolved != keyID {
		e.WantResolved = resolved
	}
	return e
}

// PartialManifestKeyError is a resume's refusal of the partial manifest of
// upload UploadID, read from Location, sealed under KMS key Key rather than
// the upload's own, Want (DownloadPartialManifestSealedUnder, #2364). Key is
// "" when KMS didn't report it and the envelope names no one key.
// WantResolved is the key Want points at now, when Want is an alias.
type PartialManifestKeyError struct {
	UploadID, Location, Key, Want, WantResolved string
}

// Error says which key the partial manifest is sealed under, the upload's,
// and why that is refused.
func (e *PartialManifestKeyError) Error() string {
	want := e.Want
	if e.WantResolved != "" {
		want += " (now key " + e.WantResolved + ")"
	}
	const why = "Anyone who may write to the bucket and seal a partial manifest under a KMS key you may decrypt with " +
		"can store one in its place, steering which files the resume skips and what its manifest names"
	if e.Key == "" {
		return fmt.Sprintf("upload %s's partial manifest %s, which records what its interrupted run stored, was read, but "+
			"KMS didn't report which key unwrapped its data key, and its envelope names no one key KMS checked. Nothing "+
			"shows it is sealed under the upload's key, %s. %s, so it is not trusted; resume it through AWS KMS, which "+
			"reports the key", e.UploadID, e.Location, want, why)
	}
	way := "resume it under the key it was started with, or start the upload again as a new one"
	if e.WantResolved != "" {
		way = "if " + e.Want + " pointed at " + e.Key + " when the upload was started, point it there again while the " +
			"upload resumes, or start the upload again as a new one"
	}
	return fmt.Sprintf("upload %s's partial manifest %s, which records what its interrupted run stored, is sealed under "+
		"KMS key %s, not under the upload's key, %s. %s, so it is not trusted; %s", e.UploadID, e.Location, e.Key, want,
		why, way)
}

// Unwrap returns ErrManifestKeyNotTrusted and ErrManifestDowngrade, as a
// ManifestKeyError does.
func (e *PartialManifestKeyError) Unwrap() []error {
	return []error{ErrManifestKeyNotTrusted, ErrManifestDowngrade}
}
