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
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// #3166 review round 13: the nested look of delete and dataset prune read a
// nested root's manifest by the prefix and upload ID it rebuilt from the
// root's key, and the read normalized that prefix, so it read another key
// than the one listed when the root's key had a slash the prefix drops,
// /p/... or p//uploads/<id>/, at p/.... The wrong key answered NoSuchKey,
// which counted as a manifest gone since the listing, and a later
// release's manifest went unjudged, and was deleted. ReadListedManifest
// reads the key listed, and says why a read failed, for the way on.
//
// Round 14, rule I: the nested look is default-deny. Round 15, rule J, in
// place of rule I's pre-floor clause: a manifest is judged only when this
// release reads it whole, marked with the format floor, within its bounds
// and past every check. One a release before v0.58.0 wrote is known by no
// more than the marker it lacks, which a later format may lack too, so it
// is not judged either (ListedPreFloor). Every failure is classified once
// (ListedFault), and each class has its own way on: later, access, state,
// transient, or not judged.

// ListedFault is why ReadListedManifest didn't read a manifest object
// whole, as the way on from it depends on it.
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
	// ListedKeyDisabled is a KMS key the object is encrypted under that is
	// disabled (DisabledException), as KMS, or S3 for an object encrypted
	// under it, answers: enabling it is the way on.
	ListedKeyDisabled
	// ListedKeyPendingDeletion is such a key pending deletion
	// (KMSInvalidStateException that says so): cancelling its deletion, and
	// enabling it, is the way on.
	ListedKeyPendingDeletion
	// ListedKeyUnavailable is such a key KMS can't use now: unavailable
	// (KeyUnavailableException), or in another state that may pass, as a
	// disconnected custom key store's. Retrying is the way on.
	ListedKeyUnavailable
	// ListedArchived is an object in an archive storage class that isn't
	// restored (InvalidObjectState): restoring it is the way on.
	ListedArchived
	// ListedLater is an object a later release wrote (floor.ErrNewer): a
	// later floor, a format feature or a major version this release doesn't
	// know, or a sealed envelope of an algorithm or an identity binding it
	// doesn't know. Upgrading is the way on, and nothing deletes past it.
	ListedLater
	// ListedPreFloor is an object that reads as a manifest a release before
	// v0.58.0 wrote: a manifest with no format floor that decodes whole, or
	// an unbound sealed final one whose envelope is whole. It is not judged,
	// as a later format may lack the marker too.
	ListedPreFloor
	// ListedNotJudged is any other object this release can't judge, which
	// may be a later release's: of a manifest's name it reads none from,
	// not gzip or not JSON, over one of its bounds, not sealed for its
	// upload, a sealed one no release wrote, a plaintext one that claims
	// manifest encryption with no sealed one beside it
	// (ErrManifestDowngrade), or one whose read failed otherwise than as
	// the faults above say.
	ListedNotJudged
)

// ListedManifestError is ReadListedManifest's error for a manifest object it
// didn't read whole: its key in its bucket, why (Fault), and the read's
// error, which names the object, its key shown on one line (termsafe.Line).
// A later release's (ListedLater) wraps the format floor's refusal; a
// pre-floor one's (ListedPreFloor) states its fact alone (floor.Fact), and
// is no floor refusal (floor.Refused), as it isn't judged.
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
// Every failure is a *ListedManifestError, classified once (ListedFault):
// a later release's wraps the format floor's refusal (floor.ErrNewer). A GET
// that answers no such key is ListedGone only when a HEAD of the key answers
// so too.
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
	if err == nil {
		return m, nil
	}
	e := &ListedManifestError{Bucket: bucket, Key: key, Fault: ListedNotJudged,
		Err: fmt.Errorf("manifest %s exists but could not be read: %w", url, err)}
	switch f := kmsCodeFault(err); {
	case errors.Is(err, floor.ErrNewer):
		e.Fault, e.Err = ListedLater, fmt.Errorf("manifest %s: %w", url, err)
	case errors.Is(err, floor.ErrBelow):
		e.Fault, e.Err = ListedPreFloor, fmt.Errorf("manifest %s: %s", url, floor.Fact(err))
	case f != 0:
		e.Fault = f
	case strings.Contains(name, ".encrypted.") && passingFailure(err):
		e.Fault = ListedPassing
	}
	return nil, e
}

// kmsCodeFault is the fault err's error code names when it is KMS's, as KMS
// answers or as S3 passes it on for an object under a KMS key, with "KMS."
// before it, whatever the HTTP status: a denial (ListedKMSDenied), a throttle
// or a failure KMS may not repeat (kmsPassingCode, ListedPassing), or a key in
// a state it can't be used in (keyStateFault); 0 for any other. #3166 review
// round 16: S3 answers a GET it couldn't decrypt for KMS's throttle with a
// 4xx status and KMS.ThrottlingException, which a retry may read, and which
// its status alone (passingFailure) left unjudged.
func kmsCodeFault(err error) ListedFault {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return 0
	}
	switch code := strings.TrimPrefix(apiErr.ErrorCode(), "KMS."); {
	case code == "AccessDeniedException":
		return ListedKMSDenied
	case kmsPassingCode(code):
		return ListedPassing
	}
	return keyStateFault(err)
}

// keyStateFault is the fault of err when it is KMS's answer, or S3's for an
// object encrypted under a KMS key, that the key is in a state it can't be
// used in (ListedKeyDisabled, ListedKeyPendingDeletion or
// ListedKeyUnavailable), and 0 otherwise. S3 gives KMS's code with "KMS."
// before it. KMSInvalidStateException is a key pending deletion only when
// its message says so; otherwise it is one in a state that may pass, as a
// disconnected custom key store's, or a replica still being created.
func keyStateFault(err error) ListedFault {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return 0
	}
	switch strings.TrimPrefix(apiErr.ErrorCode(), "KMS.") {
	case "DisabledException":
		return ListedKeyDisabled
	case "KeyUnavailableException":
		return ListedKeyUnavailable
	case "KMSInvalidStateException":
		m := strings.ToLower(apiErr.ErrorMessage())
		if strings.Contains(m, "pending deletion") || strings.Contains(m, "pendingdeletion") ||
			strings.Contains(m, "pending replica deletion") || strings.Contains(m, "pendingreplicadeletion") {
			return ListedKeyPendingDeletion
		}
		return ListedKeyUnavailable
	}
	return 0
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
		if data, err = openListed(ctx, kmsClient, data, id, partial); err != nil {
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
// envelope, partial or final, holds, decrypted with kmsClient under id,
// decompressed when the sealed plaintext is gzipped, as a final manifest's
// is. The format floor's refusal of the envelope
// (encryption.DecryptManifestBytesWithKey) is returned as it is: of one a
// later release wrote, and of an unbound final one, which a release before
// v0.30.0 wrote, once the envelope decoded whole. An unbound partial one is
// one no release wrote (#3166 review round 15): sealed partial manifests
// came in v0.43.0, bound from the first.
func openListed(ctx context.Context, kmsClient encryption.KMSClient, data []byte,
	id encryption.ManifestIdentity, partial bool) ([]byte, error) {
	if kmsClient == nil {
		return nil, fmt.Errorf("a KMS client is required to decrypt it")
	}
	var sealed encryption.EncryptedManifest
	if err := json.Unmarshal(data, &sealed); err != nil {
		return nil, fmt.Errorf("parse the envelope: %w", err)
	}
	if partial && sealed.BindingVersion == 0 {
		return nil, fmt.Errorf("a sealed partial manifest that records no identity binding, which no release writes: " +
			"each since v0.43.0, which first sealed one, binds it")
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
// v0.30.0 wrote by (ListedPreFloor), as the format floor refuses it before
// it is opened.
func wholeEnvelope(e *encryption.EncryptedManifest) bool {
	for _, f := range []string{e.EncryptedDEK, e.IV, e.EncryptedData} {
		if _, err := base64.StdEncoding.DecodeString(f); f == "" || err != nil {
			return false
		}
	}
	return true
}

// parseListedJSON is FromJSON of data, a manifest's JSON, but for its
// refusal as pre-floor (floor.ErrBelow) of data that isn't a manifest such
// a release wrote: one that doesn't decode as a manifest whole, which
// FromJSON refuses as pre-floor by its header alone (checkFormatHeader), or
// that records no format version or upload ID, as JSON's null, {} and an
// object of other fields decode to. That is no floor refusal, so no
// pre-floor fact is given of it (ListedPreFloor): #3166 review round 15.
func parseListedJSON(data []byte) (*Manifest, error) {
	m, err := FromJSON(data)
	var form *recordedFormError // #3168: it records the floor, and a form no release since it records
	if !errors.Is(err, floor.ErrBelow) || errors.As(err, &form) {
		return m, err
	}
	var whole Manifest
	why := ""
	switch derr := json.Unmarshal(data, (*rawManifest)(&whole)); { // its fields alone: FromJSON refused it

	case derr != nil:
		why = "doesn't decode as a manifest whole: " + derr.Error()
	case whole.Version == "" || whole.UploadID == "":
		why = "records no format version or upload ID, which every release's manifest records"
	default:
		return nil, err
	}
	return nil, fmt.Errorf("it records no format floor, as a release before %s wrote, but it %s", floor.Release, why)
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
// object other than that there is none, is a failure: an archived object
// (ListedArchived); KMS's answer for the key the object is encrypted under,
// by its code before its status (kmsCodeFault, #3166 review round 16); a
// denial (ListedGetDenied); one that may pass (ListedPassing); or another
// answer, which leaves the object unjudged (ListedNotJudged).
func requestFault(err error) ListedFault {
	if _, _, archived := archivedObject(err); archived {
		return ListedArchived
	}
	switch f := kmsCodeFault(err); {
	case f != 0:
		return f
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
