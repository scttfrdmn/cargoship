package cost

// Reservations at the budget gate (#2880). The gate checked a budget against
// this process's own read of the store, and an upload's spend was recorded
// only once it was stored, so two uploads that gated against one budget at
// once both passed and together took it over. A gate now reserves what it
// projects: it reads the store's reservations, then the ledger, checks the
// budget with the live reservations of the other gates counted, and writes
// its own beside them with a compare-and-swap of the reservations. A gate
// that loses the swap to another does it all again, so of two that race,
// the second counts the first. The upload's record counts it once it is
// stored, and the hold is released after the record; a run that dies leaves
// its reservation to expire, ReservationTTL after its last renewal.
//
// The reservations are a document of their own, beside the ledger: an S3
// store's <prefix>accrual/v1/reservations.json, under the accrual/* the
// store's credentials already need, and a local store's
// budgets.reservations.json, beside budgets.accrual.json. A cargoship before
// v0.56.0 reads and writes neither, so it doesn't drop them, rewrite them or
// fail on them; it doesn't count them or reserve either, so the cap holds
// across processes of v0.56.0 and later only.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

	// reservationRenewEvery is how often a hold renews its reservation: a
	// third of ReservationTTL, so two renewals can fail before it lapses.
	reservationRenewEvery = ReservationTTL / 3

	// reservationFormat is the newest format of the reservations document,
	// the highest this build reads; one above it is a newer cargoship's,
	// which this one neither reads nor writes.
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
	// replaces it (a ghostship cycle after one whose release failed).
	Holder string `json:"holder"`
	// Project is the project whose budget it was checked against; "" for
	// none. The global budget counts every project's.
	Project string `json:"project,omitempty"`
	// UploadID is the upload's, once known: given at the gate by a resume,
	// and set once the pipeline makes it (BudgetHold.Attach) otherwise. A
	// gate for the same upload, a resume of a run that died, replaces it.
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

// uploads is r's loads as the gate prices them.
func (r budgetReservation) uploads() [][]NewUpload {
	out := make([][]NewUpload, 0, len(r.Loads))
	for _, alts := range r.Loads {
		us := make([]NewUpload, 0, len(alts))
		for _, u := range alts {
			us = append(us, u.upload())
		}
		out = append(out, us)
	}
	return out
}

// live reports whether r still holds at now, the store's time.
func (r budgetReservation) live(now time.Time) bool { return now.Before(r.Expires) }

// validate reports why r can't be counted: no id or holder, an expiry not
// after it was made, or a load that can't be priced.
func (r budgetReservation) validate() error {
	switch {
	case r.ID == "":
		return errors.New("it has no id")
	case r.Holder == "":
		return errors.New("it names no holder")
	case r.Made.IsZero() || !r.Expires.After(r.Made):
		return fmt.Errorf("it expires at %s, not after it was made, at %s", r.Expires.UTC().Format(time.RFC3339), r.Made.UTC().Format(time.RFC3339))
	}
	for i, alts := range r.Loads {
		if len(alts) == 0 {
			return fmt.Errorf("its load %d is in no class", i)
		}
		for _, u := range alts {
			if _, err := u.upload().entry(r.Made); err != nil {
				return fmt.Errorf("its load %d in %s: %w", i, u.Class, err)
			}
		}
	}
	return nil
}

// reservedIn is, of reserved, the loads a budget counts: the global
// budget's, every project's; a project's, its own.
func reservedIn(reserved []budgetReservation, project string, global bool) [][]NewUpload {
	var loads [][]NewUpload
	for _, r := range reserved {
		if global || r.Project == project {
			loads = append(loads, r.uploads()...)
		}
	}
	return loads
}

// reservationDoc is the reservations document.
type reservationDoc struct {
	Format       int                 `json:"format"`
	Reservations []budgetReservation `json:"reservations,omitempty"`
}

// reservationsDocError is the error for a reservations document, where, that
// can't be used: a newer format's, or else one matching ErrBudgetStoreCorrupt,
// which says what deleting it costs, since only reservations are in it.
func reservationsDocError(where string, err error) error {
	if errors.Is(err, errAccrualNewerFormat) {
		return fmt.Errorf("budget gate reservations %s: %w", where, err)
	}
	return fmt.Errorf("%w: budget gate reservations %s: %v (cargoship will not overwrite it; it holds only the reservations of uploads "+
		"in flight, so once no budget-checked upload is running against the store it can be deleted)", ErrBudgetStoreCorrupt, where, err)
}

// decodeReservationDoc parses a reservations document, of format 1 to
// reservationFormat, refusing one whose reservations validate refuses, or
// that holds an id twice.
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
	var d reservationDoc
	if err := json.Unmarshal(data, &d); err != nil {
		return reservationDoc{}, err
	}
	seen := map[string]bool{}
	for _, r := range d.Reservations {
		if err := r.validate(); err != nil {
			return reservationDoc{}, fmt.Errorf("reservation %q: %w", r.ID, err)
		}
		if seen[r.ID] {
			return reservationDoc{}, fmt.Errorf("reservation %q is in it twice", r.ID)
		}
		seen[r.ID] = true
	}
	return d, nil
}

// encodeReservationDoc renders d, its reservations sorted by id, so an
// unchanged document is the same bytes.
func encodeReservationDoc(d reservationDoc) ([]byte, error) {
	d.Format = reservationFormat
	d.Reservations = slices.Clone(d.Reservations)
	slices.SortFunc(d.Reservations, func(a, b budgetReservation) int {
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
// budget applies, reserves them, returning the hold. The caller releases
// the hold (BudgetHold.Release) once the upload's record is made, or the
// upload failed or was stopped; until then the hold renews its reservation.
// uploadID is the upload's when the gate knows it, as a resume does: a
// reservation another gate made for the same upload, a run that died, is
// replaced, not counted. Any earlier reservation of m's is replaced too.
//
// It re-reads the store after it reads the reservations, so a run whose
// record it doesn't see still has its reservation counted: a run records,
// then releases. A store that keeps no reservations (a test's) is checked
// as CheckWindowBudgets checks it, with no hold. With no cost budget to
// check there is no hold either. Reservations that can't be read or
// written refuse, as a *BudgetUnenforceableError, as a ledger that can't be
// used does.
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
		keep := keptReservations(r.doc.Reservations, now, mine)
		if err := m.checkWindowBudgets(projectID, keep, loads); err != nil {
			return nil, err
		}
		mine.Made, mine.Expires = now, now.Add(ReservationTTL)
		err = rs.saveReservations(ctx, reservationDoc{Reservations: append(keep, mine)}, r.token)
		if err == nil {
			h := &BudgetHold{store: rs, ctx: ctx, now: m.storeNow, logger: m.logger.Warn, res: mine, renewEvery: reservationRenewEvery}
			h.start()
			return h, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return nil, &BudgetUnenforceableError{Err: fmt.Errorf("write the budget gate's reservation: %w", err)}
		}
		waitReservation(ctx, attempt)
	}
}

// keptReservations is, of rs, those another gate holds at now, the store's
// time, that mine doesn't replace: not expired, and neither mine, an
// earlier one of its holder's, nor one of its upload.
func keptReservations(rs []budgetReservation, now time.Time, mine budgetReservation) []budgetReservation {
	var keep []budgetReservation
	for _, r := range rs {
		switch {
		case !r.live(now), r.ID == mine.ID, r.Holder == mine.Holder, mine.UploadID != "" && r.UploadID == mine.UploadID:
			continue
		}
		keep = append(keep, r)
	}
	return keep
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
// ReserveWindowBudgets. It renews the reservation until Release. A nil
// hold, a gate that reserved nothing, is released as a no-op.
type BudgetHold struct {
	store reservationStore
	// ctx is the store's context: the renewals and the release run under
	// it, without its cancellation, each bounded by reservationCallBound.
	ctx context.Context
	// now is the store's time where a read gives none.
	now func() time.Time
	// logger warns of a renewal that failed.
	logger func(msg string, args ...any)
	// renewEvery is how often it renews; a test's may be longer.
	renewEvery time.Duration

	mu       sync.Mutex
	res      budgetReservation
	released bool
	stop     chan struct{}
	done     chan struct{}
}

// start renews h every renewEvery until Release.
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

// Expires is when h's reservation lapses unless renewed; zero for a nil h.
func (h *BudgetHold) Expires() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.res.Expires
}

// Attach names the upload h's reservation is for, once the pipeline has
// made its id, so a resume of it, should this run die, replaces the
// reservation instead of counting it with its own. It writes it at once.
// A nil h, or an empty id, does nothing.
func (h *BudgetHold) Attach(uploadID string) error {
	if h == nil || uploadID == "" {
		return nil
	}
	h.mu.Lock()
	h.res.UploadID = uploadID
	h.mu.Unlock()
	return h.renew()
}

// callContext is a context for one of h's reads or writes: h's, without its
// cancellation, bounded by reservationCallBound.
func (h *BudgetHold) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(h.ctx), reservationCallBound)
}

// renew writes h's reservation again, expiring ReservationTTL from the
// store's time, and drops the reservations that have expired. One another
// gate dropped as expired, a renewal that came too late, is put back:
// the upload is running, so a later gate must count it.
func (h *BudgetHold) renew() error {
	return h.rewrite(func(keep []budgetReservation, now time.Time) []budgetReservation {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.released {
			return keep
		}
		h.res.Expires = now.Add(ReservationTTL)
		return append(keep, h.res)
	})
}

// Release removes h's reservation, once its upload's record is made, or
// the upload failed or was stopped, and stops its renewals. It is safe to
// call more than once, and on a nil h. When it fails, the reservation stays
// until it expires (Expires), and the error says so.
func (h *BudgetHold) Release() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return nil
	}
	h.released = true
	h.mu.Unlock()
	close(h.stop)
	<-h.done
	err := h.rewrite(func(keep []budgetReservation, _ time.Time) []budgetReservation { return keep })
	if err != nil {
		return fmt.Errorf("release this upload's budget reservation (it expires by %s, and until then other gates count it): %w",
			h.Expires().UTC().Format(time.RFC3339), err)
	}
	return nil
}

// rewrite writes the reservations without h's and the expired ones, with
// what with adds, against the read it made them from, again from a fresh
// read when another writer got in first.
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
			if res.ID != id && res.live(now) {
				keep = append(keep, res)
			}
		}
		keep = with(keep, now)
		if slices.EqualFunc(keep, r.doc.Reservations, func(a, b budgetReservation) bool {
			return a.ID == b.ID && a.Expires.Equal(b.Expires) && a.UploadID == b.UploadID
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
