package manifest

import (
	"errors"
	"net/http"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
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

// isKMSAccessDenied reports whether err is KMS refusing a request for want of
// permission, as it refuses a Decrypt to a caller without kms:Decrypt on the
// key (#1937 review). KMS's other errors, InvalidCiphertextException
// included, are not denials.
func isKMSAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDeniedException"
}
