package pricingfallback

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestVerifiedOn: the table is dated (#1391), the date is real and not in the
// future of the day it was set, and AgeDays counts whole days from it.
func TestVerifiedOn(t *testing.T) {
	v, err := time.Parse(time.DateOnly, VerifiedOn)
	if err != nil {
		t.Fatalf("VerifiedOn %q: %v", VerifiedOn, err)
	}
	if got := AgeDays(v); got != 0 {
		t.Errorf("AgeDays(VerifiedOn) = %d, want 0", got)
	}
	if got := AgeDays(v.Add(90*24*time.Hour + time.Hour)); got != 90 {
		t.Errorf("AgeDays(+90d1h) = %d, want 90", got)
	}
	if got := AgeDays(v.Add(-48 * time.Hour)); got != 0 {
		t.Errorf("AgeDays before VerifiedOn = %d, want 0", got)
	}
	if MaxAgeDays != 90 {
		t.Errorf("MaxAgeDays = %d, want 90 (scripts/ci/check-pricing-fallback-age.sh reads it)", MaxAgeDays)
	}
}

// TestNotifier_OncePerClassComponentAndReason: a warning names the class, the
// component, the reason and the table's age, and is printed once per class,
// component and reason, however many lookups fall back. The first warning for
// a reason carries its error. #1445: it was once per class and reason, so
// GLACIER's requests, priced from the table after its storage, got no line,
// and the one line named only storage.
func TestNotifier_OncePerClassComponentAndReason(t *testing.T) {
	var buf bytes.Buffer
	now := func() time.Time { return verifiedOn.Add(10 * 24 * time.Hour) }
	n := NewNotifier(&buf, now)
	boom := errors.New("dial tcp: i/o timeout")
	for i := 0; i < 5; i++ {
		n.Warn(Fallback{Class: config.StorageClassGlacier, Component: ComponentStorage, Reason: ReasonUnreachable, Err: boom})
		n.Warn(Fallback{Class: config.StorageClassGlacier, Component: ComponentRequests, Reason: ReasonUnreachable, Err: boom})
		n.Warn(Fallback{Class: config.StorageClassStandard, Component: ComponentStorage, Reason: ReasonUnreachable, Err: boom})
		n.Warn(Fallback{Component: ComponentEgress, Reason: ReasonNotListed})
		n.Warn(Fallback{Class: config.StorageClassIntelligentTiering, Component: ComponentMonitoring, Reason: ReasonNotRead})
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	want := []string{
		"⚠️  pricing: GLACIER storage priced from CargoShip's built-in table (verified " + VerifiedOn + ", 10 days old): the AWS Price List API couldn't be reached (dial tcp: i/o timeout)",
		"⚠️  pricing: GLACIER requests priced from CargoShip's built-in table (verified " + VerifiedOn + ", 10 days old): the AWS Price List API couldn't be reached",
		"⚠️  pricing: STANDARD storage priced from CargoShip's built-in table (verified " + VerifiedOn + ", 10 days old): the AWS Price List API couldn't be reached",
		"⚠️  pricing: internet egress priced from CargoShip's built-in table (verified " + VerifiedOn + ", 10 days old): the AWS Price List doesn't list this price",
		"⚠️  pricing: INTELLIGENT_TIERING monitoring priced from CargoShip's built-in table (verified " + VerifiedOn + ", 10 days old): CargoShip doesn't read this price from the AWS Price List; the table's fee is unverified",
	}
	if len(lines) != len(want) {
		t.Fatalf("%d warnings, want %d:\n%s", len(lines), len(want), buf.String())
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("warning %d:\n got %s\nwant %s", i, lines[i], want[i])
		}
	}
}

// TestFallback_Reasons: each reason says why.
func TestFallback_Reasons(t *testing.T) {
	for reason, want := range map[Reason]string{
		ReasonOffline:           "--offline-pricing is set",
		ReasonNotLive:           "this command doesn't read live prices",
		ReasonNoPermission:      "pricing:GetProducts isn't allowed",
		ReasonUnreachable:       "couldn't be reached",
		ReasonThrottled:         "throttled or failed the request",
		ReasonCredentials:       "credentials were expired or not recognized",
		ReasonRejected:          "rejected the request",
		ReasonUnsupportedRegion: "has no S3 prices for xx-nowhere-1",
		ReasonNotListed:         "doesn't list this price",
		ReasonNotRead:           "doesn't read this price",
	} {
		f := Fallback{Class: config.StorageClassStandard, Component: ComponentStorage, Region: "xx-nowhere-1", Reason: reason}
		if got := f.Describe(); !strings.Contains(got, want) || !strings.HasPrefix(got, "STANDARD storage: ") {
			t.Errorf("%s: Describe = %q, want it to say %q", reason, got, want)
		}
	}
}

// TestSetWarningOutput: Warn goes where SetWarningOutput points it, with
// nothing printed yet, until restored.
func TestSetWarningOutput(t *testing.T) {
	var a bytes.Buffer
	restore := SetWarningOutput(&a)
	f := Fallback{Class: config.StorageClassStandard, Component: ComponentStorage, Reason: ReasonOffline}
	Warn(f)
	Warn(f)
	restore()
	if got := strings.Count(a.String(), "\n"); got != 1 {
		t.Errorf("%d warnings, want 1:\n%s", got, a.String())
	}
}

// TestSources: AnyTable is true once any price is the table's.
func TestSources(t *testing.T) {
	s := Sources{}
	s.Set(ComponentStorage, "STANDARD", SourceLive)
	if s.AnyTable() {
		t.Error("AnyTable with only live prices")
	}
	o := Sources{}
	o.Set(ComponentEgress, EgressKey, SourceTable)
	s.Merge(o)
	if !s.AnyTable() || s[ComponentEgress][EgressKey] != SourceTable {
		t.Errorf("after Merge: %v", s)
	}
	if got := len(Components()); got != 5 {
		t.Errorf("%d components, want 5", got)
	}
}
