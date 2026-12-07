package pricing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// responseError is the error the SDK returns for a response with status and
// an error body of code.
func responseError(status int, code string) error {
	return fmt.Errorf("get products: %w", &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      &smithy.GenericAPIError{Code: code},
	}})
}

// failures is a failed lookup's error of each kind, with the reason its
// price is the table's for, and the words its warning says that in (the
// #1768 review, round 6: a NotFoundException, the Price List's answer to a
// query it rejects, was taken for a Price List that couldn't be reached, and
// said so; round 7: expired or unrecognized credentials were taken for a
// request the Price List rejected, for good).
var failures = []struct {
	name string
	err  error
	kind string // ClassifyFailure's, as Failure.String names it
	why  pricingfallback.Reason
	says string
}{
	{"no credentials", errors.New("get identity: failed to refresh cached credentials, no EC2 IMDS role found"),
		"no answer", pricingfallback.ReasonUnreachable, "the AWS Price List API couldn't be reached"},
	{"no network", errors.New("dial tcp 54.239.0.1:443: i/o timeout"),
		"no answer", pricingfallback.ReasonUnreachable, "the AWS Price List API couldn't be reached"},
	{"a cancel", fmt.Errorf("get products: %w", context.Canceled),
		"no answer", pricingfallback.ReasonUnreachable, "the AWS Price List API couldn't be reached"},
	{"throttled", &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"},
		"no answer", "throttled", "the AWS Price List API throttled or failed the request"},
	{"a request timeout", &smithy.GenericAPIError{Code: "RequestTimeoutException"},
		"no answer", "throttled", "the AWS Price List API throttled or failed the request"},
	{"a 5xx", responseError(503, "ServiceUnavailableException"),
		"no answer", "throttled", "the AWS Price List API throttled or failed the request"},
	{"a 429", responseError(429, "TooManyRequests"),
		"no answer", "throttled", "the AWS Price List API throttled or failed the request"},
	{"denied", fmt.Errorf("get products: %w", &smithy.GenericAPIError{Code: "AccessDeniedException"}),
		"refused", pricingfallback.ReasonNoPermission, "the AWS Price List API refused the request (pricing:GetProducts isn't allowed)"},
	{"a region it doesn't list", fmt.Errorf("%w: eu-nowhere-1", ErrRegionNotListed),
		"answered", pricingfallback.ReasonUnsupportedRegion, "the AWS Price List has no S3 prices for eu-nowhere-1"},
	{"a price it doesn't list", fmt.Errorf("%w: no usable price in 0 products", ErrNotListed),
		"answered", pricingfallback.ReasonNotListed, "the AWS Price List doesn't list this price"},
	{"a query it rejects", responseError(400, "NotFoundException"),
		"answered", "rejected", "the AWS Price List API rejected the request"},
	{"a bad parameter", &smithy.GenericAPIError{Code: "InvalidParameterException"},
		"answered", "rejected", "the AWS Price List API rejected the request"},
	// Credentials AWS doesn't take: the request was never answered on its
	// merits, and fresh credentials get a price (round 7).
	{"an expired token", responseError(400, "ExpiredToken"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"an expired token exception", &smithy.GenericAPIError{Code: "ExpiredTokenException"},
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"an expired request", responseError(400, "RequestExpired"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"an unrecognized client", responseError(403, "UnrecognizedClientException"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"an invalid key id", responseError(403, "InvalidClientTokenId"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"an invalid signature", fmt.Errorf("get products: %w", &smithy.GenericAPIError{Code: "InvalidSignatureException"}),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	// Round 8.
	{"an incomplete signature", responseError(400, "IncompleteSignatureException"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
	{"no authentication token", responseError(403, "MissingAuthenticationTokenException"),
		"no answer", "credentials", "the AWS credentials were expired or not recognized"},
}

// TestFallbackReason: a lookup's error says why its price is the table's.
func TestFallbackReason(t *testing.T) {
	for _, tt := range failures {
		if got := FallbackReason(tt.err); got != tt.why {
			t.Errorf("%s: FallbackReason(%v) = %q, want %q", tt.name, tt.err, got, tt.why)
		}
	}
}

// TestFallbackReason_Warning: the warning for each kind of failure says what
// the Price List did, with the error.
func TestFallbackReason_Warning(t *testing.T) {
	now := time.Now()
	for _, tt := range failures {
		f := pricingfallback.Fallback{Class: config.StorageClassStandard, Component: pricingfallback.ComponentStorage, Region: "eu-nowhere-1", Reason: FallbackReason(tt.err), Err: tt.err}
		got := f.Message(now, true)
		want := "): " + tt.says + " (" + tt.err.Error() + ")"
		if !strings.HasSuffix(got, want) {
			t.Errorf("%s: the warning\n  %s\nwant it to end\n  %s", tt.name, got, want)
		}
	}
}

// TestClassifyFailure: what the Price List said to a lookup that failed. No
// answer may come later; a refusal and any other answer won't change.
func TestClassifyFailure(t *testing.T) {
	for _, tt := range failures {
		if got := ClassifyFailure(tt.err).String(); got != tt.kind {
			t.Errorf("%s: ClassifyFailure(%v) = %s, want %s", tt.name, tt.err, got, tt.kind)
		}
	}
}
