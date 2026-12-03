package pricing

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestFallbackReason: a lookup's error says why its price is the table's.
func TestFallbackReason(t *testing.T) {
	tests := []struct {
		err  error
		want pricingfallback.Reason
	}{
		{fmt.Errorf("get products: %w", &smithy.GenericAPIError{Code: "AccessDeniedException"}), pricingfallback.ReasonNoPermission},
		{fmt.Errorf("%w: eu-nowhere-1", ErrRegionNotListed), pricingfallback.ReasonUnsupportedRegion},
		{fmt.Errorf("%w: no usable price in 0 products", ErrNotListed), pricingfallback.ReasonNotListed},
		{errors.New("get identity: failed to refresh cached credentials, no EC2 IMDS role found"), pricingfallback.ReasonUnreachable},
		{&smithy.GenericAPIError{Code: "ThrottlingException"}, pricingfallback.ReasonUnreachable},
	}
	for _, tt := range tests {
		if got := FallbackReason(tt.err); got != tt.want {
			t.Errorf("FallbackReason(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
}
