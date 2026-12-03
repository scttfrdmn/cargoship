package pricing

import (
	"errors"
	"strings"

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

// FallbackReason says why err, from a Price List lookup, left a price on the
// fallback table (#1391): a refused request is ReasonNoPermission, the region
// and listing errors above are ReasonUnsupportedRegion and ReasonNotListed,
// and anything else (no credentials, no network, a timeout) is
// ReasonUnreachable.
func FallbackReason(err error) pricingfallback.Reason {
	switch {
	case errors.Is(err, ErrRegionNotListed):
		return pricingfallback.ReasonUnsupportedRegion
	case errors.Is(err, ErrNotListed):
		return pricingfallback.ReasonNotListed
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && strings.Contains(apiErr.ErrorCode(), "AccessDenied") {
		return pricingfallback.ReasonNoPermission
	}
	return pricingfallback.ReasonUnreachable
}
