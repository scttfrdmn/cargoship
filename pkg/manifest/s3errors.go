package manifest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// isNotFound reports whether err is S3's "no such object".
func isNotFound(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

// IsNotFound reports whether err (from a manifest download) means the object
// doesn't exist, as opposed to existing but being unreadable (#919).
func IsNotFound(err error) bool { return isNotFound(err) }

// IsAccessDenied reports whether err is S3 refusing a request for want of
// permission (isAccessDenied), as a policy that scopes s3:ListBucket to a
// prefix refuses a listing outside it.
func IsAccessDenied(err error) bool { return isAccessDenied(err) }

// archivedReadError is a restore's error for a GetObject of an archived object
// that isn't restored (#2047): where the object is, and what to do. S3's raw
// InvalidObjectState said neither, and download, which checks no chunk before
// it reads, failed with it alone. It unwraps to S3's error, so archivedObject,
// isAccessDenied and isNotFound still see it.
type archivedReadError struct {
	msg string
	err error
}

// Error implements error.
func (e *archivedReadError) Error() string { return e.msg }

// Unwrap returns S3's error.
func (e *archivedReadError) Unwrap() error { return e.err }

// asArchivedRead returns err as an archivedReadError when it is S3's answer
// to a GetObject of an archived object that isn't restored (archivedObject),
// and err otherwise, nil included.
func asArchivedRead(err error) error {
	class, tier, archived := archivedObject(err)
	if !archived {
		return err
	}
	where, tiering := archivedWhere(class, tier)
	thaw := ""
	if tiering {
		thaw = " and moves it back to the Frequent Access tier"
	}
	return &archivedReadError{
		msg: fmt.Sprintf("the object is in %s and can't be read until it is restored; "+
			"run cargoship restore first, which requests the retrieval%s", where, thaw),
		err: err,
	}
}

// archivedReads is a restore's S3 client: c, with each GetObject of an
// archived object that isn't restored answered with an archivedReadError.
// It wraps each key's answer, not getStoredObject's, so an archived object at
// an alternate key still reads as one there, and a denial at the key still
// comes first (ReadAtAlternates).
type archivedReads struct{ c S3Downloader }

// GetObject implements S3Downloader.
func (r archivedReads) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := r.c.GetObject(ctx, in, opts...)
	return out, asArchivedRead(err)
}

// isAccessDenied reports whether err is S3 refusing the request, as it does a
// List or a Get from a write-only identity.
//
// S3 answers other requests 403 too: a GetObject of an archived object that
// has not been restored is 403 InvalidObjectState, and that is no refusal
// (review round 2 of #1691; counted as one, ReadAtAlternates passed an
// archived alternate over). So an error with an S3 error code is a denial only
// for AccessDenied or Forbidden, the code the SDK gives a HEAD's bodyless 403,
// and the 403 status alone counts only for an error that carries no code.
func isAccessDenied(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() != "" {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden":
			return true
		}
		return false
	}
	if _, _, archived := archivedObject(err); archived {
		return false
	}
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusForbidden
}

// passingFailure reports whether err, a failed request's, is one S3 or the
// network may not repeat (#2404 review round 4, nit a): S3 answering 5xx or
// 429, or with an error code it gives a request it throttles or couldn't
// serve (SlowDown, InternalError, ServiceUnavailable, ...), or no answer at
// all: a timeout, a reset or refused connection, a DNS lookup that failed, a
// TLS record damaged on the way. The SDK has retried it already. Any other
// answer of S3 is its answer to the request, which a retry gets again: its
// 400 to a HEAD without its key of an object under SSE-C, its 403. A
// cancelled request isn't one either. Nor, since round 5's nit 4, are a 501
// or a 505, which S3 gives a request it can't serve however often it is
// sent, or, since round 6's nit 3, any other TLS failure (tlsFailure).
func passingFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() != 0 {
		switch code := respErr.HTTPStatusCode(); code {
		case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported:
			return false
		default:
			return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests
		}
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "SlowDown", "Throttling", "ThrottlingException", "RequestLimitExceeded", "TooManyRequestsException",
			"RequestThrottled", "InternalError", "ServiceUnavailable", "RequestTimeout":
			return true
		}
		return false
	}
	if tlsFailure(err) {
		return false
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr)
}

// tlsFailure reports whether err is TLS's: a certificate that doesn't verify
// (one no trusted authority signed, for another host, or invalid, as an
// expired one), an alert either end sent, or an answer that isn't TLS at
// all, as an endpoint that speaks plain HTTP gives. The request's *url.Error
// is a net.Error, but each is the same when the request is sent again (#2404
// review round 5, nit 4; round 6, nit 3).
//
// crypto/tls gives each alert it sends as a *net.OpError whose Op is "local
// error", and each it receives as one whose Op is "remote error", the
// alert's text its Err: those of a handshake that fails (handshake_failure,
// protocol_version, ...), and of a record that isn't one (unexpected_message,
// decode_error, ...). All of those repeat. One for a record whose MAC didn't
// verify (bad_record_mac) doesn't: the record was damaged on the way, which
// a retry may not repeat (round 7, nit 3).
func tlsFailure(err error) bool {
	var (
		verify   *tls.CertificateVerificationError
		unknown  x509.UnknownAuthorityError
		hostname x509.HostnameError
		invalid  x509.CertificateInvalidError
		header   tls.RecordHeaderError
		alert    tls.AlertError
		op       *net.OpError
	)
	if errors.As(err, &op) && (op.Op == "remote error" || op.Op == "local error") {
		return op.Err == nil || op.Err.Error() != badRecordMAC
	}
	return errors.As(err, &verify) || errors.As(err, &unknown) || errors.As(err, &hostname) ||
		errors.As(err, &invalid) || errors.As(err, &header) || errors.As(err, &alert)
}

// badRecordMAC is crypto/tls's text of its bad_record_mac alert.
const badRecordMAC = "tls: bad record MAC"

// isKMSAccessDenied reports whether err is KMS refusing a request for want of
// permission, as it refuses a Decrypt to a caller without kms:Decrypt on the
// key (#1937 review). KMS's other errors, InvalidCiphertextException
// included, are not denials.
func isKMSAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDeniedException"
}

// isKMSNotFound reports whether err is KMS finding no key or alias by the
// name a request gives it (#2582 review round 4, R3-N1).
func isKMSNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NotFoundException"
}

// kmsPassingFailure is passingFailure for a KMS request (#2582 review round
// 3, N2): KMS answers one it throttles with 400 ThrottlingException, and one
// it couldn't serve with KMSInternalException or DependencyTimeoutException,
// which a retry may not get again.
func kmsPassingFailure(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && kmsPassingCode(apiErr.ErrorCode()) {
		return true
	}
	return passingFailure(err)
}

// kmsPassingCode reports whether code is KMS's error code for a request it
// throttles or couldn't serve, which a retry may not get again
// (kmsPassingFailure).
func kmsPassingCode(code string) bool {
	switch code {
	case "ThrottlingException", "KMSInternalException", "DependencyTimeoutException":
		return true
	}
	return false
}
