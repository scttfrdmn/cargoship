package manifest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// #3166 review round 13: the nested look of delete and dataset prune read a
// nested root's manifest by the prefix and upload ID it rebuilt from the
// root's key, and the read normalized that prefix, so it read another key
// than the one listed: a rooted root's /p/... at p/..., and a pre-#1012
// p//uploads/<id>/ at p/uploads/<id>/. The wrong key answered NoSuchKey,
// which counted as a manifest gone since the listing, and a later
// release's manifest went unjudged, and was deleted. ReadListedManifest
// reads the key listed, and says why a read failed, for the way on.
//
// Round 14, rule I: the nested look is default-deny. What it doesn't
// positively judge, a manifest this release reads whole or a pre-floor one
// that parses whole and lacks the marker, is not judged (ListedNotJudged),
// as a later release's manifest of a name, an encoding or a size this
// release doesn't know may be one.

// ListedFault is why ReadListedManifest couldn't read a manifest object, as
// the way on from it depends on it.
type ListedFault int

const (
	// ListedPassing is a failure that may pass: S3 or KMS throttled the
	// request or couldn't serve it, no answer came, or S3's GET and HEAD of
	// the key disagree. Retrying is the way on.
	ListedPassing ListedFault = iota + 1
	// ListedGone is an object gone since the listing: the GET and then a
	// HEAD of its key each answered that there is none.
	ListedGone
	// ListedGetDenied is S3 refusing the GET, or the HEAD, of the object:
	// s3:GetObject on its key is missing.
	ListedGetDenied
	// ListedKMSDenied is KMS refusing the Decrypt of a sealed manifest's
	// data key: kms:Decrypt on the key that sealed it is missing.
	ListedKMSDenied
	// ListedNotJudged is an object this release can't judge, which may be a
	// later release's: of a manifest's name it reads none from, not gzip or
	// not JSON, over one of its bounds, not sealed for its upload, a
	// plaintext one that claims manifest encryption with no sealed one
	// beside it (ErrManifestDowngrade), one that records no format floor
	// but doesn't decode as a manifest whole, or one whose read failed
	// otherwise than by a denial, a throttle or its being gone.
	ListedNotJudged
)

// ListedManifestError is ReadListedManifest's error for a manifest object it
// couldn't read: its key in its bucket, why (Fault), and the read's error,
// which names the object, its key shown on one line (termsafe.Line).
type ListedManifestError struct {
	Bucket, Key string
	Fault       ListedFault
	Err         error
}

// Error implements error.
func (e *ListedManifestError) Error() string { return e.Err.Error() }

// Unwrap returns the read's error.
func (e *ListedManifestError) Unwrap() error { return e.Err }

// ListedFormat returns the name of the manifest object that name, the last
// segment of a key, is read as: a final manifest, plaintext or sealed,
// gzipped or not, or a partial one, plaintext or sealed, as itself, and a
// compaction's backup of a final one (CompactionBackupSuffix) as that final
// one. It returns "" for any other name, which no manifest of this release
// is read from.
func ListedFormat(name string) string {
	if base, ok := strings.CutSuffix(name, CompactionBackupSuffix); ok && isFinalName(base) {
		return base
	}
	if isFinalName(name) || name == PartialManifestFileNameGZ || name == PartialEncryptedManifestFileNameGZ {
		return name
	}
	return ""
}

// isFinalName reports whether name is a final manifest's.
func isFinalName(name string) bool {
	switch name {
	case ManifestFileName, ManifestFileNameGZ, EncryptedManifestFileName, EncryptedManifestFileNameGZ:
		return true
	}
	return false
}

// ShownURL is the s3:// URL of key in bucket, the key shown on one line
// (termsafe.Line), as a message names an object a listing found.
func ShownURL(bucket, key string) string { return "s3://" + bucket + "/" + termsafe.Line(key) }

// ReadListedManifest reads the manifest object at key in bucket, of upload
// uploadID, as a listing found it: at that key, never at one rebuilt from a
// prefix and the upload ID, read as its name says (ListedFormat). A sealed
// one is opened bound to uploadID (CSH-SEC-004). sealedBeside says whether
// the listing found a sealed final manifest beside it, without which a
// plaintext final one that claims manifest encryption is refused as planted
// (ErrManifestDowngrade). One that records another upload ID is read all the
// same, as a copy's is.
//
// It returns the format floor's refusal of what another release wrote as
// it is (floor.Refused): of a later release's (floor.ErrNewer), and of one a
// release before v0.58.0 wrote (floor.ErrBelow) only once it decoded whole,
// or its sealed envelope did. Every other failure is a *ListedManifestError.
// A GET that answers no such key is ListedGone only when a HEAD of the key
// answers so too.
func ReadListedManifest(ctx context.Context, s3Client S3ObjectReader, kmsClient encryption.KMSClient, bucket, key,
	uploadID string, sealedBeside bool) (*Manifest, error) {
	url := ShownURL(bucket, key)
	name := ListedFormat(path.Base(key))
	if name == "" {
		return nil, &ListedManifestError{Bucket: bucket, Key: key, Fault: ListedNotJudged,
			Err: fmt.Errorf("%s is named as a manifest is, but by no name this release reads one from", url)}
	}
	data, err := getListed(ctx, s3Client, bucket, key)
	if err != nil {
		return nil, err
	}
	m, err := parseListedObject(ctx, kmsClient, name, data, uploadID)
	if err == nil && isFinalName(name) && !strings.Contains(name, ".encrypted.") && !sealedBeside {
		if claim := manifestEncryptionClaim(m); claim != "" {
			err = fmt.Errorf("%w: it is plaintext but records %s, and upload %s has no encrypted manifest beside it. "+
				"cargoship never writes that, so the encrypted manifest may have been deleted and this one planted; it "+
				"is not trusted", ErrManifestDowngrade, claim, termsafe.Line(uploadID))
		}
	}
	switch {
	case err == nil:
		return m, nil
	case floor.Refused(err):
		return nil, fmt.Errorf("manifest %s: %w", url, err)
	}
	fault := ListedNotJudged
	switch {
	case isKMSAccessDenied(err):
		fault = ListedKMSDenied
	case strings.Contains(name, ".encrypted.") && kmsPassingFailure(err):
		fault = ListedPassing
	}
	return nil, &ListedManifestError{Bucket: bucket, Key: key, Fault: fault,
		Err: fmt.Errorf("manifest %s exists but could not be read: %w", url, err)}
}

// parseListedObject is the manifest data, the object of a manifest name
// read (ListedFormat), holds, opened and decoded: a sealed one's envelope
// opened with kmsClient bound to uploadID, a gzipped one's JSON
// decompressed, each bounded as a manifest is (CSH-SEC-003), and its JSON
// decoded by parseListedJSON. A partial one's refusal as pre-floor gives a
// partial manifest's way on (floor.PartialManifestRefusal).
func parseListedObject(ctx context.Context, kmsClient encryption.KMSClient, name string, data []byte,
	uploadID string) (*Manifest, error) {
	partial := name == PartialManifestFileNameGZ || name == PartialEncryptedManifestFileNameGZ
	var err error
	if strings.HasSuffix(name, ".gz") {
		if data, err = gunzipListed(data); err != nil {
			return nil, err
		}
	}
	if strings.Contains(name, ".encrypted.") {
		id := encryption.ManifestIdentity{UploadID: uploadID}
		if partial {
			id = partialIdentity(uploadID)
		}
		if data, err = openListed(ctx, kmsClient, data, id); err != nil {
			if partial {
				return nil, floor.PartialManifestRefusal(err)
			}
			return nil, err
		}
	}
	m, err := parseListedJSON(data)
	if partial && err != nil {
		return nil, floor.PartialManifestRefusal(err)
	}
	return m, err
}

// gunzipListed is data, gzipped, decompressed, bounded as a manifest's JSON
// is (MaxManifestJSONBytes).
func gunzipListed(data []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	defer func() { _ = zr.Close() }()
	return readAllLimited(zr, MaxManifestJSONBytes, "decompressed manifest")
}

// openListed returns the manifest JSON that data, a sealed manifest's
// envelope, holds, decrypted with kmsClient under id, decompressed when the
// sealed plaintext is gzipped, as a final manifest's is. The format floor's
// refusal of the envelope (encryption.DecryptManifestBytesWithKey) is
// returned as it is: of an unbound one, which a release before v0.30.0
// wrote, once the envelope decoded, and of one a later release wrote.
func openListed(ctx context.Context, kmsClient encryption.KMSClient, data []byte,
	id encryption.ManifestIdentity) ([]byte, error) {
	if kmsClient == nil {
		return nil, fmt.Errorf("a KMS client is required to decrypt it")
	}
	var sealed encryption.EncryptedManifest
	if err := json.Unmarshal(data, &sealed); err != nil {
		return nil, fmt.Errorf("parse the envelope: %w", err)
	}
	plain, _, err := encryption.DecryptManifestBytesWithKey(ctx, kmsClient, &sealed, id)
	if errors.Is(err, floor.ErrBelow) && !wholeEnvelope(&sealed) {
		return nil, fmt.Errorf("it records no identity binding, as a release before v0.30.0 wrote, but isn't a whole "+
			"envelope: %v", floor.Fact(err))
	}
	if err != nil {
		return nil, err
	}
	if len(plain) >= 2 && plain[0] == 0x1f && plain[1] == 0x8b {
		return gunzipListed(plain)
	}
	return plain, nil
}

// wholeEnvelope reports whether e, a sealed manifest's envelope, holds a
// data key, an IV and the sealed data, each base64 as a writer stores it:
// what the nested look takes an unbound envelope as one a release before
// v0.30.0 wrote by (#3166 review round 14, rule I), as the format floor
// refuses it before it is opened.
func wholeEnvelope(e *encryption.EncryptedManifest) bool {
	for _, f := range []string{e.EncryptedDEK, e.IV, e.EncryptedData} {
		if _, err := base64.StdEncoding.DecodeString(f); f == "" || err != nil {
			return false
		}
	}
	return true
}

// parseListedJSON is FromJSON of data, a manifest's JSON, but for its
// refusal as pre-floor (floor.ErrBelow) of data that doesn't decode as a
// manifest whole: FromJSON refuses that as pre-floor by its header alone
// (checkFormatHeader), where the nested look takes only a manifest it
// parsed whole that lacks the marker as one a release before v0.58.0 wrote
// (#3166 review round 14, rule I). That is no floor refusal.
func parseListedJSON(data []byte) (*Manifest, error) {
	m, err := FromJSON(data)
	if !errors.Is(err, floor.ErrBelow) {
		return m, err
	}
	if derr := json.Unmarshal(data, new(Manifest)); derr != nil {
		return nil, fmt.Errorf("it records no format floor, as a release before %s wrote, but doesn't decode as a "+
			"manifest whole: %v", floor.Release, derr)
	}
	return nil, err
}

// getListed reads the object at key in bucket whole, bounded as a manifest
// object is (CSH-SEC-003), for ReadListedManifest, whose error it returns
// for a read that fails.
func getListed(ctx context.Context, s3Client S3ObjectReader, bucket, key string) ([]byte, error) {
	url := ShownURL(bucket, key)
	fail := func(fault ListedFault, err error) error {
		return &ListedManifestError{Bucket: bucket, Key: key, Fault: fault, Err: err}
	}
	out, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case err == nil:
	case isNotFound(err):
		return nil, goneListed(ctx, s3Client, bucket, key, err)
	default:
		return nil, fail(requestFault(err), fmt.Errorf("download manifest %s: %w", url, err))
	}
	defer func() { _ = out.Body.Close() }()
	if err := checkContentLength(out.ContentLength, MaxManifestObjectBytes, "manifest object "+url); err != nil {
		return nil, fail(ListedNotJudged, err)
	}
	data, err := io.ReadAll(io.LimitReader(out.Body, MaxManifestObjectBytes+1))
	switch {
	case err != nil && (passingFailure(err) || errors.Is(err, io.ErrUnexpectedEOF)):
		return nil, fail(ListedPassing, fmt.Errorf("download manifest %s: %w", url, err))
	case err != nil:
		return nil, fail(ListedNotJudged, fmt.Errorf("download manifest %s: %w", url, err))
	case int64(len(data)) > MaxManifestObjectBytes:
		return nil, fail(ListedNotJudged, fmt.Errorf("manifest object %s exceeds safety limit of %d bytes (CSH-SEC-003)",
			url, MaxManifestObjectBytes))
	}
	return data, nil
}

// requestFault is why err, S3's answer to a GET or a HEAD of a manifest
// object other than that there is none, is a failure: a denial
// (ListedGetDenied), one that may pass (ListedPassing), or another answer,
// which leaves the object unjudged (ListedNotJudged).
func requestFault(err error) ListedFault {
	switch {
	case isAccessDenied(err):
		return ListedGetDenied
	case passingFailure(err):
		return ListedPassing
	}
	return ListedNotJudged
}

// goneListed is the error of a GET of key in bucket that answered no such
// key, getErr, once a HEAD of the key is asked too: ListedGone when it
// answers so as well, and otherwise what it answered, as S3 gives one
// answer to a caller without s3:ListBucket and another to one with it.
func goneListed(ctx context.Context, s3Client S3ObjectReader, bucket, key string, getErr error) error {
	url := ShownURL(bucket, key)
	_, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	e := &ListedManifestError{Bucket: bucket, Key: key}
	switch {
	case err == nil:
		e.Fault, e.Err = ListedPassing, fmt.Errorf("download manifest %s: S3 answered its GET that there is no such "+
			"object, and its HEAD that there is: %w", url, getErr)
	case isNotFound(err):
		e.Fault, e.Err = ListedGone, fmt.Errorf("download manifest %s: gone since the listing: %w", url, getErr)
	case isAccessDenied(err):
		e.Fault, e.Err = ListedGetDenied, fmt.Errorf("download manifest %s: S3 answered its GET that there is no "+
			"such object, and refused its HEAD: %w", url, err)
	default:
		e.Fault, e.Err = requestFault(err), fmt.Errorf("download manifest %s: S3 answered its GET that there is no "+
			"such object, and its HEAD failed: %w", url, err)
	}
	return e
}
