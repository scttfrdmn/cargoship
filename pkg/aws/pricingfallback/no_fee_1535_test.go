package pricingfallback

import (
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestFallback_IntelligentTieringRetrievalIsNoFee pins #1535: the restore
// pre-flight priced an INTELLIGENT_TIERING object in an archive tier at $0, and
// said only that its retrieval was "priced from CargoShip's built-in table". $0
// is S3's price: the AWS Price List lists no INTELLIGENT_TIERING retrieval or
// restore fee (pkg/aws/pricing/testdata, recorded 2026-12-04). The note now
// says so, with that date.
func TestFallback_IntelligentTieringRetrievalIsNoFee(t *testing.T) {
	const want = "INTELLIGENT_TIERING retrieval: no fee, verified 2026-12-04"
	f := Fallback{Class: config.StorageClassIntelligentTiering, Component: ComponentRetrieval, Reason: ReasonNotRead}
	msg := f.Message(time.Now(), true)
	if !strings.Contains(msg, want) || strings.Contains(msg, "priced from CargoShip's built-in table") {
		t.Errorf("Message = %q, want it to say %q, not that it was priced from the table", msg, want)
	}
	if got := f.Describe(); !strings.HasPrefix(got, want) {
		t.Errorf("Describe = %q, want it to start %q", got, want)
	}

	// Every other retrieval, and INTELLIGENT_TIERING's other components, are
	// still the table's prices, and still say so.
	for _, other := range []Fallback{
		{Class: config.StorageClassGlacier, Component: ComponentRetrieval, Reason: ReasonNotRead},
		{Class: config.StorageClassGlacierIR, Component: ComponentRetrieval, Reason: ReasonNotRead},
		{Class: config.StorageClassIntelligentTiering, Component: ComponentStorage, Reason: ReasonOffline},
		{Class: config.StorageClassIntelligentTiering, Component: ComponentMonitoring, Reason: ReasonNotRead},
	} {
		if got := other.Message(time.Now(), true); !strings.Contains(got, "priced from CargoShip's built-in table") {
			t.Errorf("%s: Message = %q, want the table warning", other.what(), got)
		}
	}
}

// TestRetrievalPrices_IntelligentTieringIsFree: whatever the tier, the table
// prices an INTELLIGENT_TIERING retrieval and its restore requests at $0, and
// it needs no GLACIER-style restore copy.
func TestRetrievalPrices_IntelligentTieringIsFree(t *testing.T) {
	for _, tier := range []string{"Expedited", "Standard", "Bulk", ""} {
		if got := RetrievalPricePerGB(config.StorageClassIntelligentTiering, tier); got != 0 {
			t.Errorf("RetrievalPricePerGB(INTELLIGENT_TIERING, %q) = %v, want 0", tier, got)
		}
		if got := RestoreRequestPrice(config.StorageClassIntelligentTiering, tier); got != 0 {
			t.Errorf("RestoreRequestPrice(INTELLIGENT_TIERING, %q) = %v, want 0", tier, got)
		}
	}
	if NeedsRestore(config.StorageClassIntelligentTiering) {
		t.Error("NeedsRestore(INTELLIGENT_TIERING) = true, want false")
	}
	if v, ok := NoRetrievalFee(config.StorageClassIntelligentTiering); !ok || v != "2026-12-04" {
		t.Errorf("NoRetrievalFee(INTELLIGENT_TIERING) = %q, %v; want 2026-12-04, true", v, ok)
	}
	if _, err := time.Parse(time.DateOnly, IntelligentTieringNoRetrievalFeeOn); err != nil {
		t.Errorf("IntelligentTieringNoRetrievalFeeOn: %v", err)
	}
	// Only a class checked for a fee is said to have none.
	for _, class := range []config.StorageClass{config.StorageClassStandard, config.StorageClassGlacier, config.StorageClassDeepArchive} {
		if _, ok := NoRetrievalFee(class); ok || NoFeeNote(class) != "" {
			t.Errorf("NoRetrievalFee(%s) is true, want false", class)
		}
	}
}
