package pricingfallback

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// VerifiedOn is the table's verified_on date (UTC, YYYY-MM-DD): the day its
// prices were last checked against the AWS Price List (#1391). On 2026-12-03
// every storage, request, restore and egress price here was checked against
// the us-east-1 Price Lists recorded that day (pkg/aws/pricing/testdata), except
// the INTELLIGENT_TIERING monitoring fee, which none of them lists.
// INTELLIGENT_TIERING's free retrieval was checked on its own day,
// IntelligentTieringNoRetrievalFeeOn (#1535).
//
// scripts/ci/check-pricing-fallback-age.sh fails CI once it is more than
// MaxAgeDays old: re-check the table against a fresh recording, then move it.
const VerifiedOn = "2026-12-03"

// MaxAgeDays is how old VerifiedOn may get before CI fails.
const MaxAgeDays = 90

// verifiedOn is VerifiedOn parsed.
var verifiedOn = func() time.Time {
	t, err := time.Parse(time.DateOnly, VerifiedOn)
	if err != nil {
		panic(fmt.Sprintf("pricingfallback: VerifiedOn %q is not YYYY-MM-DD: %v", VerifiedOn, err))
	}
	return t
}()

// AgeDays returns how many whole days old the table is at now.
func AgeDays(now time.Time) int {
	days := int(now.UTC().Sub(verifiedOn).Hours() / 24)
	return max(days, 0)
}

// Component names a part of the bill a price is for. The same names are the
// components a contract discount applies to.
type Component string

// The components of an S3 bill CargoShip prices.
const (
	ComponentStorage    Component = "storage"
	ComponentRequests   Component = "requests"
	ComponentRetrieval  Component = "retrieval"
	ComponentEgress     Component = "egress"
	ComponentMonitoring Component = "monitoring"
)

// Components returns every component, in a fixed order.
func Components() []Component {
	return []Component{ComponentStorage, ComponentRequests, ComponentRetrieval, ComponentEgress, ComponentMonitoring}
}

// Reason says why a price came from the table rather than the AWS Price List.
type Reason string

// Why a price came from the table.
const (
	// ReasonOffline: the run asked for it (estimate --offline-pricing).
	ReasonOffline Reason = "offline-pricing"
	// ReasonNotLive: the command doesn't read live prices.
	ReasonNotLive Reason = "not-live"
	// ReasonNoPermission: the Price List API refused the request.
	ReasonNoPermission Reason = "no-permission"
	// ReasonUnreachable: the Price List API couldn't be reached or signed for
	// (no credentials, no network, a timeout).
	ReasonUnreachable Reason = "unreachable"
	// ReasonThrottled: the Price List API throttled the request, or failed
	// it (a 5xx).
	ReasonThrottled Reason = "throttled"
	// ReasonCredentials: AWS didn't take the credentials the request was
	// signed with (expired, or not recognized).
	ReasonCredentials Reason = "credentials"
	// ReasonRejected: the Price List API rejected the request with an error
	// other than a refusal, throttling or credentials it didn't take (a
	// query it doesn't know, a bad parameter).
	ReasonRejected Reason = "rejected"
	// ReasonUnsupportedRegion: the Price List has no prices for the region.
	ReasonUnsupportedRegion Reason = "unsupported-region"
	// ReasonNotListed: the Price List doesn't list this price.
	ReasonNotListed Reason = "not-listed"
	// ReasonNotRead: CargoShip doesn't read this price from the Price List
	// (restore and monitoring prices).
	ReasonNotRead Reason = "not-read"
)

// text is how a warning says the reason.
func (r Reason) text(region string) string {
	switch r {
	case ReasonOffline:
		return "--offline-pricing is set"
	case ReasonNotLive:
		return "this command doesn't read live prices"
	case ReasonNoPermission:
		return "the AWS Price List API refused the request (pricing:GetProducts isn't allowed)"
	case ReasonUnreachable:
		return "the AWS Price List API couldn't be reached"
	case ReasonThrottled:
		return "the AWS Price List API throttled or failed the request"
	case ReasonCredentials:
		return "the AWS credentials were expired or not recognized"
	case ReasonRejected:
		return "the AWS Price List API rejected the request"
	case ReasonUnsupportedRegion:
		return fmt.Sprintf("the AWS Price List has no S3 prices for %s", region)
	case ReasonNotListed:
		return "the AWS Price List doesn't list this price"
	case ReasonNotRead:
		return "CargoShip doesn't read this price from the AWS Price List"
	default:
		return string(r)
	}
}

// Fallback is one price taken from the table: the class (empty for internet
// egress, which has none), the component, why, and for the reasons that come
// from an error, the error.
type Fallback struct {
	Class     config.StorageClass
	Component Component
	Region    string
	Reason    Reason
	Err       error
}

// key is what a warning is printed once per run for: the class, the component
// and the reason, so a class whose prices fall back for two reasons says both,
// and each component from the table is named. Keyed on the class and reason
// alone, "STANDARD storage" was said and STANDARD's requests, from the table
// too, were not (#1445).
func (f Fallback) key() string {
	class := string(f.Class)
	if f.Component == ComponentEgress {
		class = "egress"
	}
	return class + "/" + string(f.Component) + "/" + string(f.Reason)
}

// what names the price: "GLACIER requests", "internet egress".
func (f Fallback) what() string {
	if f.Component == ComponentEgress {
		return "internet egress"
	}
	return fmt.Sprintf("%s %s", f.Class, f.Component)
}

// noFee is NoFeeNote for f's class when f is a retrieval S3 doesn't bill, and
// "" otherwise.
func (f Fallback) noFee() string {
	if f.Component != ComponentRetrieval {
		return ""
	}
	return NoFeeNote(f.Class)
}

// NoFeeNote says that S3 bills nothing to retrieve objects of storageClass, and
// when the AWS Price List was checked, for a class NoRetrievalFee reports:
// "no fee, verified 2026-12-04". It is "" for any other class (#1535).
func NoFeeNote(storageClass config.StorageClass) string {
	verified, ok := NoRetrievalFee(storageClass)
	if !ok {
		return ""
	}
	return "no fee, verified " + verified
}

// Describe says which price f is and why it is the table's: "DEEP_ARCHIVE
// storage: the AWS Price List API refused the request (...)". A retrieval S3
// doesn't bill says so instead: "INTELLIGENT_TIERING retrieval: no fee,
// verified 2026-12-04 against the AWS Price List" (#1535).
func (f Fallback) Describe() string {
	if note := f.noFee(); note != "" {
		return f.what() + ": " + note + " against the AWS Price List"
	}
	s := f.what() + ": " + f.Reason.text(f.Region)
	if f.Err != nil {
		s += fmt.Sprintf(" (%v)", f.Err)
	}
	return s
}

// Message is the warning for f at now. detail adds the error, which the first
// warning for a reason carries and later ones leave out. For a retrieval S3
// doesn't bill it is a note, not a warning: the table's $0 is S3's price,
// checked against the AWS Price List on the day it gives (#1535).
func (f Fallback) Message(now time.Time, detail bool) string {
	if note := f.noFee(); note != "" {
		return fmt.Sprintf("ℹ️  pricing: %s: %s against the AWS Price List; S3 bills no retrieval for it, a restore from its archive tiers included",
			f.what(), note)
	}
	msg := fmt.Sprintf("⚠️  pricing: %s priced from CargoShip's built-in table (verified %s, %d days old): %s",
		f.what(), VerifiedOn, AgeDays(now), f.Reason.text(f.Region))
	if detail && f.Err != nil {
		msg += fmt.Sprintf(" (%v)", f.Err)
	}
	if f.Component == ComponentMonitoring {
		msg += "; the table's fee is unverified"
	}
	return msg
}

// Notifier prints a warning for each price taken from the table, once per run
// per class, component and reason, not per lookup (#1391, #1445).
type Notifier struct {
	mu       sync.Mutex
	w        io.Writer
	now      func() time.Time
	seen     map[string]bool
	detailed map[Reason]bool
}

// NewNotifier returns a Notifier writing to w, or, when w is nil, to
// termsafe.Stderr as it is at each warning: the default, made before main
// filters stderr (#2815).
func NewNotifier(w io.Writer, now func() time.Time) *Notifier {
	return &Notifier{w: w, now: now, seen: map[string]bool{}, detailed: map[Reason]bool{}}
}

// Warn prints f's warning, unless one for its class, component and reason was
// printed.
func (n *Notifier) Warn(f Fallback) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.seen[f.key()] {
		return
	}
	n.seen[f.key()] = true
	detail := !n.detailed[f.Reason]
	n.detailed[f.Reason] = true
	w := n.w
	if w == nil {
		w = termsafe.Stderr()
	}
	_, _ = fmt.Fprintln(w, f.Message(n.now(), detail))
}

// Where a price came from, as `cost pricing` and the JSON price_sources say.
const (
	// SourceLive is the AWS Price List API.
	SourceLive = "aws_pricing_api"
	// SourceTable is this table.
	SourceTable = "fallback_pricing"
	// SourceCustom is a price the user configured.
	SourceCustom = "custom_pricing"
)

// EgressKey is the key internet egress is recorded under in Sources: it has
// no storage class.
const EgressKey = "internet"

// Sources records where each price an estimate used came from: component, then
// the price's key (a storage class; "CLASS PUT" or "CLASS GET" for requests;
// EgressKey for egress), then SourceLive, SourceTable or SourceCustom. It is
// the price_sources of the JSON output (#1312, #1391).
type Sources map[Component]map[string]string

// Set records source for key's component price.
func (s Sources) Set(c Component, key, source string) {
	if s[c] == nil {
		s[c] = map[string]string{}
	}
	s[c][key] = source
}

// AnyTable reports whether any price came from the table.
func (s Sources) AnyTable() bool {
	for _, keys := range s {
		for _, src := range keys {
			if src == SourceTable {
				return true
			}
		}
	}
	return false
}

// Merge copies o's sources into s.
func (s Sources) Merge(o Sources) {
	for c, keys := range o {
		for k, src := range keys {
			s.Set(c, k, src)
		}
	}
}

var (
	defaultMu       sync.Mutex
	defaultNotifier = NewNotifier(nil, time.Now)
)

// Warn prints f's warning on stderr, once per run per class, component and
// reason.
func Warn(f Fallback) {
	defaultMu.Lock()
	n := defaultNotifier
	defaultMu.Unlock()
	n.Warn(f)
}

// SetWarningOutput points Warn at w, with nothing yet printed, and returns a
// function that restores the previous output. Tests use it.
func SetWarningOutput(w io.Writer) (restore func()) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	prev := defaultNotifier
	defaultNotifier = NewNotifier(w, time.Now)
	return func() {
		defaultMu.Lock()
		defer defaultMu.Unlock()
		defaultNotifier = prev
	}
}
