package pricing

import (
	"errors"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// ErrRegionNotListed is a region the Price List has no S3 prices for: its
// queries return no products at all.
var ErrRegionNotListed = errors.New("the AWS Price List lists no S3 prices for the region")

// ErrNotListed is a price the Price List doesn't list: no product, or none
// matching, for the price's query, or no query for it at all (GLACIER's and
// DEEP_ARCHIVE's GETs).
var ErrNotListed = errors.New("the AWS Price List doesn't list this price")

// Failure is what the AWS Price List said to a lookup that failed
// (ClassifyFailure).
type Failure int

// What the Price List said to a lookup that failed.
const (
	// FailureNoAnswer is no answer to the query: no response (no
	// credentials to sign with, no network, a timeout, a cancelled
	// context), one that throttles or fails the request (a 5xx or 429), or
	// one that doesn't take the credentials it was signed with (expired or
	// not recognized), so the query was never answered on its merits. A
	// later lookup may get an answer.
	FailureNoAnswer Failure = iota
	// FailureRefused is a refusal: the credentials are denied
	// pricing:GetProducts. Every other lookup with them gets it too.
	FailureRefused
	// FailureAnswered is any other answer: a region or price it doesn't
	// list, or a request it rejects (a query it doesn't know, a bad
	// parameter). A later lookup gets it too.
	FailureAnswered
)

// String names f.
func (f Failure) String() string {
	switch f {
	case FailureNoAnswer:
		return "no answer"
	case FailureRefused:
		return "refused"
	default:
		return "answered"
	}
}

// ClassifyFailure says what the Price List said to a lookup that failed with
// err: no answer, a refusal, or any other answer (Failure). It is the one
// classification FallbackReason's reasons and a save's adoption (#1472)
// both take a failure's from.
func ClassifyFailure(err error) Failure {
	if errors.Is(err, ErrRegionNotListed) || errors.Is(err, ErrNotListed) {
		return FailureAnswered
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return FailureNoAnswer
	}
	switch {
	case strings.Contains(apiErr.ErrorCode(), "AccessDenied"):
		return FailureRefused
	case credentialsNotTaken(apiErr), throttledOrFailed(err, apiErr):
		return FailureNoAnswer
	default:
		return FailureAnswered
	}
}

// credentialsNotTaken reports whether apiErr says the request's credentials
// were expired or not recognized, or its signature incomplete or missing.
// AWS didn't answer the query itself, and the same lookup with fresh
// credentials gets a price (the #1768 review, rounds 7 and 8).
func credentialsNotTaken(apiErr smithy.APIError) bool {
	switch apiErr.ErrorCode() {
	case "ExpiredToken", "ExpiredTokenException", "RequestExpired",
		"UnrecognizedClientException", "InvalidClientTokenId",
		"InvalidSignatureException", "IncompleteSignatureException", "MissingAuthenticationTokenException":
		return true
	default:
		return false
	}
}

// throttledOrFailed reports whether err, an API error the Price List
// returned, throttles or fails the request: a 5xx or 429, or one of the
// codes the SDK retries as throttling or a timeout.
func throttledOrFailed(err error, apiErr smithy.APIError) bool {
	var resp *awshttp.ResponseError
	if errors.As(err, &resp) && (resp.HTTPStatusCode() >= http.StatusInternalServerError || resp.HTTPStatusCode() == http.StatusTooManyRequests) {
		return true
	}
	_, throttled := retry.DefaultThrottleErrorCodes[apiErr.ErrorCode()]
	_, retried := retry.DefaultRetryableErrorCodes[apiErr.ErrorCode()]
	return throttled || retried
}

// FallbackReason says why err, from a Price List lookup, left a price on the
// fallback table (#1391), by what the Price List said (ClassifyFailure):
//   - no answer: ReasonUnreachable with no response, ReasonCredentials for
//     credentials it didn't take, ReasonThrottled for a request it
//     throttled or failed;
//   - a refusal: ReasonNoPermission;
//   - any other answer: ReasonUnsupportedRegion and ReasonNotListed for the
//     region and listing errors above, ReasonRejected for a request it
//     rejects.
func FallbackReason(err error) pricingfallback.Reason {
	var apiErr smithy.APIError
	response := errors.As(err, &apiErr)
	switch ClassifyFailure(err) {
	case FailureRefused:
		return pricingfallback.ReasonNoPermission
	case FailureNoAnswer:
		switch {
		case !response:
			return pricingfallback.ReasonUnreachable
		case credentialsNotTaken(apiErr):
			return pricingfallback.ReasonCredentials
		default:
			return pricingfallback.ReasonThrottled
		}
	}
	switch {
	case errors.Is(err, ErrRegionNotListed):
		return pricingfallback.ReasonUnsupportedRegion
	case errors.Is(err, ErrNotListed):
		return pricingfallback.ReasonNotListed
	default:
		return pricingfallback.ReasonRejected
	}
}
