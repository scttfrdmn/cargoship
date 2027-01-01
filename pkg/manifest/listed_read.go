package manifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/floor"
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

// ListedFault is why ReadListedManifest couldn't read a manifest object, as
// the way on from it depends on it.
type ListedFault int

const (
	// ListedPassing is a failure that may pass, or whose kind isn't known: S3
	// or KMS throttled the request or couldn't serve it, no answer came, or
	// either answered otherwise. Retrying is the way on.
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
	// ListedDamaged is an object read whole that isn't a manifest this
	// release parses, for a reason other than the format floor: not gzip,
	// not JSON, not sealed for its upload, over the size bound, or a
	// plaintext one that claims manifest encryption with no sealed one
	// beside it (ErrManifestDowngrade). No grant and no retry reads it.
	ListedDamaged
)

// ListedManifestError is ReadListedManifest's error for a manifest object it
// couldn't read: its key in its bucket, why (Fault), and the read's error,
// which names the object.
type ListedManifestError struct {
	Bucket, Key string
	Fault       ListedFault
	Err         error
}

// Error implements error.
func (e *ListedManifestError) Error() string { return e.Err.Error() }

// Unwrap returns the read's error.
func (e *ListedManifestError) Unwrap() error { return e.Err }

// ListedManifestName reports whether name, the last segment of a key, is
// one ReadListedManifest reads: a final manifest, plaintext or sealed,
// gzipped or not, or a partial one, plaintext or sealed.
func ListedManifestName(name string) bool {
	switch name {
	case ManifestFileName, ManifestFileNameGZ, EncryptedManifestFileName, EncryptedManifestFileNameGZ,
		PartialManifestFileNameGZ, PartialEncryptedManifestFileNameGZ:
		return true
	}
	return false
}

// ReadListedManifest reads the manifest object at key in bucket, of upload
// uploadID, as a listing found it: at that key, never at one rebuilt from a
// prefix and the upload ID. Its name says what it is (ListedManifestName).
// A sealed one is opened bound to uploadID (CSH-SEC-004). sealedBeside says
// whether the listing found a sealed final manifest beside it, without
// which a plaintext final one that claims manifest encryption is refused as
// planted (ErrManifestDowngrade). One that records another upload ID is read
// all the same, as a copy's is.
//
// It returns the format floor's refusal of what another release wrote as
// it is (floor.Refused), and every other failure as a *ListedManifestError.
// A GET that answers no such key is ListedGone only when a HEAD of the key
// answers so too.
func ReadListedManifest(ctx context.Context, s3Client S3ObjectReader, kmsClient encryption.KMSClient, bucket, key,
	uploadID string, sealedBeside bool) (*Manifest, error) {
	name := path.Base(key)
	if !ListedManifestName(name) {
		return nil, &ListedManifestError{Bucket: bucket, Key: key, Fault: ListedDamaged,
			Err: fmt.Errorf("s3://%s/%s is no manifest object by its name", bucket, key)}
	}
	url := "s3://" + bucket + "/" + key
	data, err := getListed(ctx, s3Client, bucket, key)
	if err != nil {
		return nil, err
	}
	var m *Manifest
	sealed := strings.Contains(name, ".encrypted.")
	switch name {
	case ManifestFileName:
		m, err = FromJSON(data)
	case ManifestFileNameGZ:
		m, err = FromJSONCompressed(data)
	case EncryptedManifestFileName, EncryptedManifestFileNameGZ:
		m, _, err = openEncryptedManifest(ctx, kmsClient, data, strings.HasSuffix(name, ".gz"),
			encryption.ManifestIdentity{UploadID: uploadID})
	case PartialManifestFileNameGZ:
		m, err = parsePartialCompressed(data)
	default:
		m, err = DecryptPartialManifest(ctx, kmsClient, data, uploadID)
	}
	if err == nil && !sealed && !sealedBeside && name != PartialManifestFileNameGZ {
		if claim := manifestEncryptionClaim(m); claim != "" {
			err = fmt.Errorf("%w: it is plaintext but records %s, and upload %s has no encrypted manifest beside it. "+
				"cargoship never writes that, so the encrypted manifest may have been deleted and this one planted; it "+
				"is not trusted", ErrManifestDowngrade, claim, uploadID)
		}
	}
	switch {
	case err == nil:
		return m, nil
	case floor.Refused(err):
		return nil, fmt.Errorf("manifest %s: %w", url, err)
	}
	fault := ListedDamaged
	if sealed {
		fault = kmsFault(err)
	}
	return nil, &ListedManifestError{Bucket: bucket, Key: key, Fault: fault,
		Err: fmt.Errorf("manifest %s exists but could not be read: %w", url, err)}
}

// getListed reads the object at key in bucket whole, bounded as a manifest
// object is (CSH-SEC-003), for ReadListedManifest, whose error it returns
// for a read that fails.
func getListed(ctx context.Context, s3Client S3ObjectReader, bucket, key string) ([]byte, error) {
	url := "s3://" + bucket + "/" + key
	fail := func(fault ListedFault, err error) error {
		return &ListedManifestError{Bucket: bucket, Key: key, Fault: fault, Err: err}
	}
	out, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case err == nil:
	case isNotFound(err):
		return nil, goneListed(ctx, s3Client, bucket, key, err)
	case isAccessDenied(err):
		return nil, fail(ListedGetDenied, fmt.Errorf("download manifest %s: %w", url, err))
	default:
		return nil, fail(ListedPassing, fmt.Errorf("download manifest %s: %w", url, err))
	}
	defer func() { _ = out.Body.Close() }()
	if err := checkContentLength(out.ContentLength, MaxManifestObjectBytes, "manifest object "+url); err != nil {
		return nil, fail(ListedDamaged, err)
	}
	data, err := io.ReadAll(io.LimitReader(out.Body, MaxManifestObjectBytes+1))
	if err != nil {
		return nil, fail(ListedPassing, fmt.Errorf("download manifest %s: %w", url, err))
	}
	if int64(len(data)) > MaxManifestObjectBytes {
		return nil, fail(ListedDamaged, fmt.Errorf("manifest object %s exceeds safety limit of %d bytes (CSH-SEC-003)",
			url, MaxManifestObjectBytes))
	}
	return data, nil
}

// goneListed is the error of a GET of key in bucket that answered no such
// key, getErr, once a HEAD of the key is asked too: ListedGone when it
// answers so as well, and otherwise what it answered, as S3 gives one
// answer to a caller without s3:ListBucket and another to one with it.
func goneListed(ctx context.Context, s3Client S3ObjectReader, bucket, key string, getErr error) error {
	url := "s3://" + bucket + "/" + key
	_, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	e := &ListedManifestError{Bucket: bucket, Key: key, Fault: ListedPassing}
	switch {
	case err == nil:
		e.Err = fmt.Errorf("download manifest %s: S3 answered its GET that there is no such object, and its HEAD "+
			"that there is: %w", url, getErr)
	case isNotFound(err):
		e.Fault, e.Err = ListedGone, fmt.Errorf("download manifest %s: gone since the listing: %w", url, getErr)
	case isAccessDenied(err):
		e.Fault, e.Err = ListedGetDenied, fmt.Errorf("download manifest %s: S3 answered its GET that there is no "+
			"such object, and refused its HEAD: %w", url, err)
	default:
		e.Err = fmt.Errorf("download manifest %s: S3 answered its GET that there is no such object, and its HEAD "+
			"failed: %w", url, err)
	}
	return e
}

// kmsFault is why err, the failure to open a sealed manifest object read
// whole, is one: KMS refusing the Decrypt (ListedKMSDenied), KMS failing in
// a way that may pass, or giving another answer than that the data key
// isn't one of its keys' (ListedPassing), or the object not being one
// sealed for its upload (ListedDamaged): not gzip, not JSON, not unwrapped
// by KMS, or not authenticated.
func kmsFault(err error) ListedFault {
	switch {
	case isKMSAccessDenied(err):
		return ListedKMSDenied
	case kmsPassingFailure(err):
		return ListedPassing
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidCiphertextException", "IncorrectKeyException":
			return ListedDamaged
		}
		return ListedPassing
	}
	return ListedDamaged
}
