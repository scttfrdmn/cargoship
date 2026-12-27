package cost

// Reservations at the budget gate (#2880). The gate checked a budget against
// this process's own read of the store, and an upload's spend was recorded
// only once it was stored, so two uploads that gated against one budget at
// once both passed and together took it over. A gate now reserves what it
// projects: it reads the store's reservations, then the ledger, checks the
// budget with the live reservations of the other gates counted, and writes
// its own beside them with a compare-and-swap of the reservations. A gate
// that loses the swap to another does it all again, so of two that race,
// the second counts the first.
//
// A reservation goes only once nothing it reserved is left uncounted: when
// the upload's record counts what it stored, or the upload stored nothing
// (BudgetHold.End). A run that stops after it started storing, and records
// nothing, leaves its reservation, which then errs high: it isn't renewed,
// and lasts LeftReservationTTL, unless a resume of its upload replaces it
// or `budget release` removes it. A run that dies without ending its hold
// leaves its reservation to expire, ReservationTTL after its last renewal.
//
// The reservations are a document of their own, beside the ledger: an S3
// store's <prefix>accrual/v1/reservations.json, under the accrual/* the
// store's credentials already need, and a local store's
// budgets.reservations.json, beside budgets.accrual.json. A cargoship before
// v0.56.0 reads and writes neither, so it doesn't drop them, rewrite them or
// fail on them; it doesn't count them or reserve either, so the cap holds
// across processes of v0.56.0 and later only.
//
// Each reservation is judged on its own (judgeReservations): an expired one
// is left out, and dropped by the next write; one a later release wrote,
// with a storage class this build doesn't price, is counted high; only a
// live one that can't be counted at all refuses, naming it. A storage class
// a later release adds is counted high here, at the highest storage price
// and the longest minimum storage duration this build knows; a class that
// must be counted otherwise needs reservationFormat bumped.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

const (
	// ReservationTTL is how long a gate's reservation lives past its last
	// renewal. A hold renews it every reservationRenewEvery while its upload
	// runs, so only a run that died, or that couldn't reach the store for
	// that long, lets it lapse; another gate then no longer counts it.
	ReservationTTL = 15 * time.Minute

	// LeftReservationTTL is how long a reservation lasts once its run has
	// left it (BudgetHold.End): the run stored data and no record counts it.
	// It is the time cargoship offers to resume an interrupted upload for
	// (pkg/resume's detector stops at 7 days), so the reservation counts the
	// upload for as long as a resume of it, which replaces the reservation
	// and records the upload, is the way on. Past that it no longer blocks
	// the budget; the gate that drops it says so.
	LeftReservationTTL = 7 * 24 * time.Hour

	// reservationRenewEvery is how often a hold renews its reservation: a
	// third of ReservationTTL, so two renewals can fail before it lapses.
	reservationRenewEvery = ReservationTTL / 3

	// reservationFormat is the newest format of the reservations document,
	// the highest this build reads; one above it is a newer cargoship's,
	// which this one neither reads nor writes. A change an older build
	// would count low, as a storage class it would count otherwise than
	// high, bumps it.
	reservationFormat = 1

	// reservationAttempts bounds a gate's, a renewal's or a release's
	// compare-and-swap attempts against other writers.
	reservationAttempts = 10

	// reservationCallBound bounds each read and write a renewal or a
	// release makes, which run after the command's own context may have
	// ended (a signal), so they can't hold the process.
	reservationCallBound = 30 * time.Second
)

// budgetReservation is one gate's hold on the cost budgets it checked: the
// loads it let through, as the gate priced them, until the upload's record
// counts them.
type budgetReservation struct {
	// ID is the hold's: random, made by the gate.
	ID string `json:"id"`
	// Holder is the Manager's that made it: random, one per Manager, which
	// a process gates with one at a time. A later gate of the same Manager
	// replaces it while its run holds it (a ghostship cycle after one whose
	// release failed), but not once the run has left it (Left).
	Holder string `json:"holder"`
	// Project is the project whose budget it was checked against; "" for
	// none. The global budget counts every project's.
	Project string `json:"project,omitempty"`
	// UploadID is the upload's, once known: given at the gate by a resume,
	// and set once the run starts storing (BudgetHold.Writing) otherwise. A
	// gate for the same upload, a resume of a run that died or left it,
	// replaces it.
	UploadID string `json:"upload_id,omitempty"`
	// Host is the host that made it, to tell a stuck one by.
	Host string `json:"host,omitempty"`
	// Loads are the uploads it let through: each in each class it can land
	// in, as the gate priced it (CheckWindowBudgets' loads).
	Loads [][]reservedUpload `json:"loads"`
	// Made is when it was first written, and Expires when it lapses unless
	// renewed, both in the store's time.
	Made    time.Time `json:"made"`
	Expires time.Time `json:"expires"`
	// Left is when its run ended having stored data no record counts
	// (BudgetHold.End), zero while its run holds it. A left reservation
	// isn't renewed, and expires LeftReservationTTL after Left.
	Left time.Time `json:"left,omitzero"`

	// raw is the reservation as it was read, which a write puts back as it
	// was, so another release's fields aren't dropped; nil for one this
	// process made.
	raw json.RawMessage
	// bad is why it can't be read or used, as read; nil for one that can.
	bad error
	// counted is its loads as the gate counts them (judgeReservations).
	counted [][]NewUpload
	// high is set when a load of it is counted high (countable).
	high bool
}

// MarshalJSON writes r as it was read, when it was, so a field a later
// release added stays, and otherwise as its fields are.
func (r budgetReservation) MarshalJSON() ([]byte, error) {
	if r.raw != nil {
		return r.raw, nil
	}
	type fields budgetReservation // its fields, without this method
	return json.Marshal(fields(r))
}

// name is how r is named in a message: its upload's id, or its own.
func (r budgetReservation) name() string {
	if r.UploadID != "" {
		return fmt.Sprintf("upload %s's reservation", r.UploadID)
	}
	if r.ID != "" {
		return fmt.Sprintf("reservation %s", r.ID)
	}
	return "a reservation with no id"
}

// reservedUpload is a NewUpload as a reservation stores it.
type reservedUpload struct {
	Class       config.StorageClass           `json:"class"`
	Bytes       int64                         `json:"bytes"`
	Objects     int64                         `json:"objects,omitempty"`
	Small       *pricingfallback.SmallObjects `json:"small,omitempty"`
	Rate        AccrualRate                   `json:"rate"`
	OneTime     pricelist.Amount              `json:"one_time"`
	StoredSince time.Time                     `json:"stored_since,omitzero"`
}

// reservedOf is u as a reservation stores it. It is a conversion, so a field
// added to NewUpload doesn't build until reservedUpload has it too, and the
// reservation format is looked at (reservationFormat).
func reservedOf(u NewUpload) reservedUpload { return reservedUpload(u) }

// upload is u as the gate prices it.
func (u reservedUpload) upload() NewUpload { return NewUpload(u) }

// countable is u, of a reservation made at made, as the gate counts it, and
// whether it is counted high. A load in a storage class this build doesn't
// price, a later release's, is counted in the class with the longest
// minimum storage duration; one with no storage price is counted at the
// table's highest, as is an archive class's 8 KB an object, or
// Intelligent-Tiering's monitoring, without its own. Either errs high. A
// load that can't be counted at all, a negative or non-finite size or
// price, is an error.
func (u reservedUpload) countable(made time.Time) (NewUpload, bool, error) {
	r := u.Rate
	for _, v := range []float64{r.List, r.Net, r.StandardList, r.StandardNet, r.MonitoringList, r.MonitoringNet} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return NewUpload{}, false, fmt.Errorf("a rate of %v isn't a price", v)
		}
	}
	switch {
	case u.Bytes < 0 || u.Objects < 0:
		return NewUpload{}, false, fmt.Errorf("a negative size: %d bytes, %d objects", u.Bytes, u.Objects)
	case !isAmount(u.OneTime):
		return NewUpload{}, false, fmt.Errorf("its one-time cost %+v isn't a cost", u.OneTime)
	}
	n, high := u.upload(), false
	if !slices.Contains(pricingfallback.Classes(), n.Class) {
		n.Class, high = longestMinimumClass(), true
	}
	if n.Rate.List <= 0 {
		price, _ := pricingfallback.StoragePriceErringHigh(u.Class)
		n.Rate.List, n.Rate.Net, n.Rate.Source, high = price, price, RateHighest, true
	}
	if n.Rate.StandardList <= 0 && hasStandardOverhead(n.Class) {
		price, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
		n.Rate.StandardList, n.Rate.StandardNet, high = price, price, true
	}
	if n.Rate.MonitoringList <= 0 && pricingfallback.MonitoringCost(n.Class, 1, 1<<20) > 0 {
		fee := pricingfallback.IntelligentTieringMonitoringFee
		n.Rate.MonitoringList, n.Rate.MonitoringNet, high = fee, fee, true
	}
	if _, err := n.entry(made); err != nil {
		return NewUpload{}, false, err
	}
	return n, high, nil
}

// longestMinimumClass is the class this build prices whose minimum storage
// duration is the longest: what a class it doesn't price is counted in.
func longestMinimumClass() config.StorageClass {
	best := config.StorageClassStandard
	for _, c := range pricingfallback.Classes() {
		if pricingfallback.MinStorageDays(c) > pricingfallback.MinStorageDays(best) {
			best = c
		}
	}
	return best
}

// live reports whether r still holds at now, the store's time.
func (r budgetReservation) live(now time.Time) bool { return now.Before(r.Expires) }

// validate reports why r can't be counted, its loads aside (countable): no
// id or holder, or an expiry not after it was made, or before it was left.
func (r budgetReservation) validate() error {
	switch {
	case r.ID == "":
		return errors.New("it has no id")
	case r.Holder == "":
		return errors.New("it names no holder")
	case r.Made.IsZero() || !r.Expires.After(r.Made):
		return fmt.Errorf("it expires at %s, not after it was made, at %s", r.Expires.UTC().Format(time.RFC3339), r.Made.UTC().Format(time.RFC3339))
	case !r.Left.IsZero() && r.Left.Before(r.Made):
		return fmt.Errorf("it was left at %s, before it was made, at %s", r.Left.UTC().Format(time.RFC3339), r.Made.UTC().Format(time.RFC3339))
	}
	return nil
}

// judgeReservations is, of rs at now, the store's time, those the gate
// counts, each with its loads as the gate counts them, and the notes the
// gate gives of them: a left reservation that expired, which counts no
// longer, and a reservation counted high. Each is judged on its own: an
// expired one is left out, whatever it holds, and so is dropped by the
// write that follows. A live one that can't be counted at all is an
// error naming it.
func judgeReservations(rs []budgetReservation, now time.Time) ([]budgetReservation, []string, error) {
	var live []budgetReservation
	var notes []string
	seen := map[string]bool{}
	for _, r := range rs {
		if !r.Expires.IsZero() && !r.live(now) {
			if r.bad == nil && !r.Left.IsZero() {
				notes = append(notes, fmt.Sprintf("%s, left at %s by a run that stored data no record counts, expired at %s, "+
					"so the cost budget no longer counts it: what that run stored, if it is still in S3, is counted by no record",
					r.name(), r.Left.UTC().Format(time.RFC3339), r.Expires.UTC().Format(time.RFC3339)))
			}
			continue
		}
		err := r.bad
		if err == nil && seen[r.ID] {
			err = errors.New("its id is another reservation's too")
		}
		if err == nil {
			r.counted = make([][]NewUpload, 0, len(r.Loads))
			for i, alts := range r.Loads {
				if len(alts) == 0 {
					err = fmt.Errorf("its load %d is in no class", i)
					break
				}
				us := make([]NewUpload, 0, len(alts))
				for _, u := range alts {
					n, high, cerr := u.countable(r.Made)
					if cerr != nil {
						err = fmt.Errorf("its load %d in %s: %w", i, u.Class, cerr)
						break
					}
					us, r.high = append(us, n), r.high || high
				}
				if err != nil {
					break
				}
				r.counted = append(r.counted, us)
			}
		}
		if err != nil {
			until := "it has no expiry this cargoship can read"
			if !r.Expires.IsZero() {
				until = "it doesn't expire until " + r.Expires.UTC().Format(time.RFC3339)
			}
			return nil, nil, fmt.Errorf("%s can't be counted: %w; %s, so the gate can't leave it out. "+
				"`cargoship budget release %s` removes it", r.name(), err, until, cmp.Or(r.UploadID, r.ID, "<id>"))
		}
		seen[r.ID] = true
		if r.high {
			notes = append(notes, fmt.Sprintf("%s holds a load in a storage class this cargoship doesn't price, or without its prices, "+
				"so it is counted high: at the highest storage price and the longest minimum storage duration this cargoship knows", r.name()))
		}
		live = append(live, r)
	}
	return live, notes, nil
}

// reservedIn is, of reserved, those a budget counts: the global budget,
// every project's; a project's, its own.
func reservedIn(reserved []budgetReservation, project string, global bool) []budgetReservation {
	var in []budgetReservation
	for _, r := range reserved {
		if global || r.Project == project {
			in = append(in, r)
		}
	}
	return in
}

// reservationDoc is the reservations document.
type reservationDoc struct {
	Format       int                 `json:"format"`
	Reservations []budgetReservation `json:"reservations,omitempty"`
}

// reservationsDocError is the error for a reservations document, where, that
// can't be used: a newer format's, or else one matching ErrBudgetStoreCorrupt,
// which says what deleting it costs.
func reservationsDocError(where string, err error) error {
	if errors.Is(err, errAccrualNewerFormat) {
		return fmt.Errorf("budget gate reservations %s: %w", where, err)
	}
	return fmt.Errorf("%w: budget gate reservations %s: %v (cargoship will not overwrite it. It holds only the reservations of "+
		"uploads in flight, and of those whose runs stopped before a record counted what they stored, so once no budget-checked "+
		"upload is running against the store it can be deleted; those stopped uploads are then counted by no record until they are resumed)",
		ErrBudgetStoreCorrupt, where, err)
}

// decodeReservationDoc parses a reservations document, of format 1 to
// reservationFormat. A reservation that can't be read or validated is kept,
// as read, with why (budgetReservation.bad), for judgeReservations to
// judge: only a document that can't be read at all is an error.
func decodeReservationDoc(data []byte) (reservationDoc, error) {
	var probe struct {
		Format *int `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return reservationDoc{}, err
	}
	switch {
	case probe.Format == nil || *probe.Format < 1:
		return reservationDoc{}, errors.New(`it has no "format"`)
	case *probe.Format > reservationFormat:
		return reservationDoc{}, fmt.Errorf("%w: format %d, and this cargoship reads format %d", errAccrualNewerFormat, *probe.Format, reservationFormat)
	}
	var raw struct {
		Format       int               `json:"format"`
		Reservations []json.RawMessage `json:"reservations"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return reservationDoc{}, err
	}
	d := reservationDoc{Format: raw.Format}
	for _, entry := range raw.Reservations {
		d.Reservations = append(d.Reservations, decodeReservation(entry))
	}
	return d, nil
}

// decodeReservation is one reservation of a document, as read: one that
// can't be read or validated says why (bad), with what of its id, upload
// and expiry can be read, to name it by and to tell whether it expired.
func decodeReservation(entry json.RawMessage) budgetReservation {
	var r budgetReservation
	if err := json.Unmarshal(entry, &r); err != nil {
		var named struct {
			ID       string `json:"id"`
			UploadID string `json:"upload_id"`
			Expires  string `json:"expires"`
		}
		_ = json.Unmarshal(entry, &named) // what of it can be read
		r = budgetReservation{ID: named.ID, UploadID: named.UploadID, bad: err}
		if t, terr := time.Parse(time.RFC3339Nano, named.Expires); terr == nil {
			r.Expires = t
		}
	} else if err := r.validate(); err != nil {
		r.bad = err
	}
	r.raw = slices.Clone(entry)
	return r
}

// encodeReservationDoc renders d, its reservations sorted by id, so an
// unchanged document is the same bytes.
func encodeReservationDoc(d reservationDoc) ([]byte, error) {
	d.Format = reservationFormat
	d.Reservations = slices.Clone(d.Reservations)
	slices.SortStableFunc(d.Reservations, func(a, b budgetReservation) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return json.MarshalIndent(d, "", "  ")
}

// reservationRead is one read of the reservations: what they are, the token
// to write them back against, and the store's time at the read (an S3
// response's Date), zero when the store doesn't give one.
type reservationRead struct {
	doc   reservationDoc
	token Token
	now   time.Time
}

// reservationStore keeps a budget store's reservations. A save is a
// compare-and-swap against the token of the read it was made from: it fails
// with ErrBudgetStoreConflict if the reservations changed since.
type reservationStore interface {
	loadReservations(ctx context.Context) (reservationRead, error)
	saveReservations(ctx context.Context, d reservationDoc, tok Token) error
	// where names the document, for an error.
	where() string
}

// reservationStorer is a BudgetStore that keeps the gate's reservations.
type reservationStorer interface {
	reservationStore() reservationStore
}

// reservationStoreFor is store's reservations, or nil for a store that
// keeps none (a test's): its gate then reserves nothing.
func reservationStoreFor(store BudgetStore) reservationStore {
	if s, ok := store.(reservationStorer); ok {
		return s.reservationStore()
	}
	return nil
}

// newReservationID is a random id for a hold or a Manager.
func newReservationID() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read doesn't fail (Go 1.24)
	return hex.EncodeToString(b[:])
}

// holderID is m's holder id, made the first time it is asked for.
func (m *Manager) holderID() string {
	m.holderOnce.Do(func() { m.holder = newReservationID() })
	return m.holder
}

// storeNow is the store's time as m's accrual book reckons it: the time a
// reservation is made and expires by where the store's read gave none.
func (m *Manager) storeNow() time.Time {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.storeNowLocked()
}

// ReserveWindowBudgets is the budget gate CheckWindowBudgets is, made a cap
// across processes (#2880). It checks loads for projectID with the live
// reservations other gates hold counted, and, when they pass and a cost
// budget applies, reserves them, returning the hold. The caller ends the
// hold (BudgetHold.End) as its command returns; until then the hold renews
// its reservation. uploadID is the upload's when the gate knows it, as a
// resume does: a reservation another gate made for the same upload, by a
// run that died or left it, is replaced, not counted. An earlier
// reservation of m's that its run still holds is replaced too.
//
// It re-reads the store after it reads the reservations, so a run whose
// record it doesn't see still has its reservation counted: a run records,
// then releases. A store that keeps no reservations (a test's) is checked
// as CheckWindowBudgets checks it, with no hold. With no cost budget to
// check there is no hold either. Reservations that can't be read or
// written refuse, as a *BudgetUnenforceableError, as a ledger that can't be
// used does; so does a live reservation that can't be counted at all.
func (m *Manager) ReserveWindowBudgets(projectID, uploadID string, loads ...[]NewUpload) (*BudgetHold, error) {
	rs := reservationStoreFor(m.store)
	if rs == nil || !m.WindowBudgetsApply(projectID) {
		return nil, m.CheckWindowBudgets(projectID, loads...)
	}
	ctx := m.storeContext()
	reserved := make([][]reservedUpload, 0, len(loads))
	for _, alts := range loads {
		rl := make([]reservedUpload, 0, len(alts))
		for _, u := range alts {
			rl = append(rl, reservedOf(u))
		}
		if len(rl) > 0 {
			reserved = append(reserved, rl)
		}
	}
	host, _ := os.Hostname()
	mine := budgetReservation{ID: newReservationID(), Holder: m.holderID(), Project: projectID, UploadID: uploadID, Host: host, Loads: reserved}
	for attempt := 0; ; attempt++ {
		r, err := rs.loadReservations(ctx)
		if err != nil {
			// The ledger's own error (budgets read from the mirror while S3
			// can't be reached, say), or a refusal without the reservations
			// counted, says more than this one.
			if cerr := m.CheckWindowBudgets(projectID, loads...); cerr != nil {
				return nil, cerr
			}
			return nil, &BudgetUnenforceableError{Err: fmt.Errorf("read the budget gate's reservations: %w", err)}
		}
		// After the reservations: a run records, then releases, so a run
		// whose reservation this read missed has its record in the next.
		if err := m.Reload(); err != nil {
			return nil, fmt.Errorf("budget gate: re-read the budget store: %w", err)
		}
		if !m.WindowBudgetsApply(projectID) {
			return nil, m.CheckWindowBudgets(projectID, loads...) // removed since
		}
		now := r.now
		if now.IsZero() {
			now = m.storeNow()
		}
		live, notes, err := judgeReservations(r.doc.Reservations, now)
		if err != nil {
			return nil, &BudgetUnenforceableError{Err: reservationsDocError(rs.where(), err)}
		}
		keep := slices.DeleteFunc(live, func(r budgetReservation) bool { return mine.replaces(r) })
		if err := m.checkWindowBudgets(projectID, keep, loads); err != nil {
			return nil, err
		}
		mine.Made, mine.Expires = now, now.Add(ReservationTTL)
		err = rs.saveReservations(ctx, reservationDoc{Reservations: append(keep, mine)}, r.token)
		if err == nil {
			h := &BudgetHold{store: rs, ctx: ctx, now: m.storeNow, logger: m.logger.Warn, res: mine, renewEvery: reservationRenewEvery,
				notes: notes}
			h.start()
			return h, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return nil, &BudgetUnenforceableError{Err: fmt.Errorf("write the budget gate's reservation: %w", err)}
		}
		waitReservation(ctx, attempt)
	}
}

// replaces reports whether mine, a gate's new reservation, replaces r: an
// earlier one of its holder's that its run still holds, or one of its
// upload's, whose run died or left it.
func (mine budgetReservation) replaces(r budgetReservation) bool {
	return r.Holder == mine.Holder && r.Left.IsZero() || mine.UploadID != "" && r.UploadID == mine.UploadID
}

// waitReservation backs off before attempt+1, as a merged save does, cut
// short when ctx ends.
func waitReservation(ctx context.Context, attempt int) {
	t := time.NewTimer(mergeSaveDelay(attempt))
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// storeContext is the context m's store makes its requests under: an S3
// store's, the one it was opened under, or context.Background().
func (m *Manager) storeContext() context.Context {
	if s, ok := m.store.(*s3Store); ok && s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// BudgetHold is a gate's reservation of what it let through (#2880), from
// ReserveWindowBudgets. It renews the reservation until it ends (End). A
// nil hold, a gate that reserved nothing, ends as a no-op.
type BudgetHold struct {
	store reservationStore
	// ctx is the store's context: the renewals and the release run under
	// it, without its cancellation, each bounded by reservationCallBound.
	ctx context.Context
	// now is the store's time where a read gives none.
	now func() time.Time
	// logger warns of a renewal that failed.
	logger func(msg string, args ...any)
	// renewEvery is how often it renews; a test's may be shorter.
	renewEvery time.Duration
	// notes are what the gate says of the reservations it counted (Notes).
	notes []string

	mu  sync.Mutex
	res budgetReservation
	// writing is how many runs it reserves for started storing (Writing)
	// with no record yet counting what they stored (Recorded).
	writing  int
	released bool
	stop     chan struct{}
	done     chan struct{}
}

// start renews h every renewEvery until it ends.
func (h *BudgetHold) start() {
	h.stop, h.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(h.done)
		t := time.NewTicker(h.renewEvery)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				if err := h.renew(); err != nil {
					h.logger("budget gate: this upload's reservation couldn't be renewed; once it expires another gate doesn't count it",
						"expires", h.Expires().UTC().Format(time.RFC3339), "error", err)
				}
			}
		}
	}()
}

// Notes is what the gate said of the reservations it counted, for its
// output: a left reservation that expired, and one counted high. nil for a
// nil h.
func (h *BudgetHold) Notes() []string {
	if h == nil {
		return nil
	}
	return h.notes
}

// Expires is when h's reservation lapses unless renewed; zero for a nil h.
func (h *BudgetHold) Expires() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.res.Expires
}

// ID is h's reservation's own id, which `budget release` takes; "" for a
// nil h.
func (h *BudgetHold) ID() string {
	if h == nil {
		return ""
	}
	return h.res.ID
}

// UploadID is the upload h's reservation names; "" for none, or a nil h.
func (h *BudgetHold) UploadID() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.res.UploadID
}

// Writing marks a run of the upload uploadID, which the pipeline made, as
// about to store data: from now on h ends by leaving its reservation (End)
// unless a record counts what the run stored (Recorded). It names the
// reservation for uploadID ("" keeps the name it has) and writes it at
// once, so a resume of the upload, should this run die or stop, replaces
// it, as does a resume's gate. A nil h does nothing.
func (h *BudgetHold) Writing(uploadID string) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.writing++
	named := uploadID != "" && uploadID != h.res.UploadID
	if named {
		h.res.UploadID = uploadID
	}
	h.mu.Unlock()
	if !named {
		return nil
	}
	return h.renew()
}

// Recorded marks that a record counts what one run h's Writing started
// stored. A nil h does nothing.
func (h *BudgetHold) Recorded() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writing = max(h.writing-1, 0)
}

// End ends h as the command, or the cycle, that gated returns. When no run
// started storing (Writing), or a record counts what each stored
// (Recorded), the reservation goes (Release). Otherwise a run stored data
// that no record counts, whether it was stopped, failed, or its record
// did: the reservation is left (#2880 review), erring high. It is no
// longer renewed, and lasts LeftReservationTTL, unless a resume of its
// upload replaces it or `budget release` removes it; End returns true.
// A nil h does nothing.
func (h *BudgetHold) End() (left bool, err error) {
	if h == nil {
		return false, nil
	}
	h.mu.Lock()
	writing, ended := h.writing, h.released
	h.mu.Unlock()
	switch {
	case ended:
		return false, nil
	case writing == 0:
		return false, h.Release()
	}
	return true, h.leave()
}

// renew writes h's reservation again, expiring ReservationTTL from the
// store's time, and drops the expired reservations of runs that held
// them. One another gate dropped as expired, a renewal that came too late,
// is put back: the upload is running, so a later gate must count it. A
// left reservation of h's upload, which h's run resumes, is replaced.
func (h *BudgetHold) renew() error {
	return h.rewrite(func(keep []budgetReservation, now time.Time) []budgetReservation {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.released {
			return keep
		}
		if id := h.res.UploadID; id != "" {
			keep = slices.DeleteFunc(keep, func(r budgetReservation) bool { return r.UploadID == id && !r.Left.IsZero() })
		}
		h.res.Expires = now.Add(ReservationTTL)
		return append(keep, h.res)
	})
}

// leave stops h's renewals and leaves its reservation, marked left at the
// store's time and expiring LeftReservationTTL after it (End).
func (h *BudgetHold) leave() error {
	if !h.stopRenewing() {
		return nil
	}
	err := h.rewrite(func(keep []budgetReservation, now time.Time) []budgetReservation {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.res.Left, h.res.Expires = now, now.Add(LeftReservationTTL)
		return append(keep, h.res)
	})
	if err != nil {
		return fmt.Errorf("leave this upload's budget reservation for its resume (it expires by %s instead, and other gates count it until then): %w",
			h.Expires().UTC().Format(time.RFC3339), err)
	}
	return nil
}

// stopRenewing marks h ended and stops its renewals, reporting whether it
// was the first to.
func (h *BudgetHold) stopRenewing() bool {
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return false
	}
	h.released = true
	h.mu.Unlock()
	close(h.stop)
	<-h.done
	return true
}

// callContext is a context for one of h's reads or writes: h's, without its
// cancellation, bounded by reservationCallBound.
func (h *BudgetHold) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(h.ctx), reservationCallBound)
}

// Release removes h's reservation and stops its renewals, whatever its runs
// stored: End releases it only once nothing is left uncounted. It is safe
// to call more than once, and on a nil h. When it fails, the reservation
// stays until it expires (Expires), and the error says so.
func (h *BudgetHold) Release() error {
	if h == nil || !h.stopRenewing() {
		return nil
	}
	err := h.rewrite(func(keep []budgetReservation, _ time.Time) []budgetReservation { return keep })
	if err != nil {
		return fmt.Errorf("release this upload's budget reservation (it expires by %s, and until then other gates count it): %w",
			h.Expires().UTC().Format(time.RFC3339), err)
	}
	return nil
}

// rewrite writes the reservations without h's, and without the expired
// ones of runs that held them, with what with adds, against the read it
// made them from, again from a fresh read when another writer got in
// first. A left reservation that expired is left for a gate to drop, which
// says so (judgeReservations). Every other reservation is written back as
// it was read.
func (h *BudgetHold) rewrite(with func(keep []budgetReservation, now time.Time) []budgetReservation) error {
	ctx, cancel := h.callContext()
	defer cancel()
	h.mu.Lock()
	id := h.res.ID
	h.mu.Unlock()
	for attempt := 0; ; attempt++ {
		r, err := h.store.loadReservations(ctx)
		if err != nil {
			return fmt.Errorf("read %s: %w", h.store.where(), err)
		}
		now := r.now
		if now.IsZero() {
			now = h.now()
		}
		var keep []budgetReservation
		for _, res := range r.doc.Reservations {
			if res.ID == id || !res.Expires.IsZero() && !res.live(now) && res.Left.IsZero() {
				continue
			}
			keep = append(keep, res)
		}
		keep = with(keep, now)
		if slices.EqualFunc(keep, r.doc.Reservations, func(a, b budgetReservation) bool {
			return a.ID == b.ID && a.Expires.Equal(b.Expires) && a.UploadID == b.UploadID && a.Left.Equal(b.Left)
		}) {
			return nil // nothing to write
		}
		err = h.store.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return fmt.Errorf("write %s: %w", h.store.where(), err)
		}
		waitReservation(ctx, attempt)
	}
}

// ReleasedReservation is a reservation ReleaseReservations removed.
type ReleasedReservation struct {
	// ID is the reservation's, and UploadID its upload's ("" for none).
	ID, UploadID string
	// Project is the project it was checked against ("" for none), and
	// Host the host whose gate made it.
	Project, Host string
	// Left is when its run left it (zero while a run held it), and
	// Expires when it would have expired.
	Left, Expires time.Time
}

// ReleaseReservations removes, from the budget gate's reservations, those
// whose upload or own id is id (#2880 review): the reservation a run left
// when it stopped before a record counted what it stored, once that data
// is deleted or counted otherwise, or one that can't be counted. Removing
// one a running upload holds lets other gates leave that upload out until
// its next renewal puts it back. A store that keeps no reservations has
// none to remove.
func (m *Manager) ReleaseReservations(id string) ([]ReleasedReservation, error) {
	rs := reservationStoreFor(m.store)
	if rs == nil || id == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.storeContext()), reservationCallBound)
	defer cancel()
	for attempt := 0; ; attempt++ {
		r, err := rs.loadReservations(ctx)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rs.where(), err)
		}
		var keep []budgetReservation
		var gone []ReleasedReservation
		for _, res := range r.doc.Reservations {
			if res.ID == id || res.UploadID == id {
				gone = append(gone, ReleasedReservation{ID: res.ID, UploadID: res.UploadID, Project: res.Project, Host: res.Host,
					Left: res.Left, Expires: res.Expires})
				continue
			}
			keep = append(keep, res)
		}
		if len(gone) == 0 {
			return nil, nil
		}
		err = rs.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
		if err == nil {
			return gone, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return nil, fmt.Errorf("write %s: %w", rs.where(), err)
		}
		waitReservation(ctx, attempt)
	}
}
