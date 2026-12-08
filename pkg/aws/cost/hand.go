package cost

// Changes of the accrual ledger by hand (#2036): `budget entry close`,
// `budget entry reattribute`, and `budget reconcile --attribute`. Each is
// recorded as made by hand, with when it was made and why (AccrualHand), so
// any later reader, reconcile included, tells it from a listing's.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// MaxHandNote is the longest note a change by hand records, in characters.
const MaxHandNote = 500

// validateNote reports why note can't be a change by hand's: empty (or only
// spaces), longer than MaxHandNote characters, not UTF-8, or holding a
// character that isn't printable (a newline, a tab, a control character),
// which a report would print as it is.
func validateNote(note string) error {
	switch n := utf8.RuneCountInString(note); {
	case strings.TrimSpace(note) == "":
		return errors.New("its note is empty: say why the change was made")
	case !utf8.ValidString(note):
		return errors.New("its note isn't UTF-8")
	case n > MaxHandNote:
		return fmt.Errorf("its note is %d characters, more than %d", n, MaxHandNote)
	case strings.IndexFunc(note, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0:
		return errors.New("its note holds a character that isn't printable (a newline, a tab or a control character)")
	}
	return nil
}

// validate reports why h can't be a change by hand: no time it was made, or
// a note validateNote refuses. What its op may be, and what else it must
// say, is the close's or the entry's (validateHandClose, validateHand).
func (h AccrualHand) validate() error {
	if h.At.IsZero() {
		return errors.New("the change by hand says no time it was made")
	}
	return validateNote(h.Note)
}

// transfers reports whether c is a re-attribute's close: the entry's data is
// another project's from c's At, where its continuation stands for it, so c
// books no early deletion (timeline).
func (c AccrualClose) transfers() bool {
	return c.Reason == CloseHand && c.Hand.Op == HandReattribute
}

// validateHand reports why c's Hand doesn't fit it: a close of reason hand
// is a whole close by hand of op close, or of op reattribute naming its
// continuation, with no From; a close of any other reason has no Hand.
func (c AccrualClose) validateHand() error {
	h := c.Hand
	if c.Reason != CloseHand {
		if h != (AccrualHand{}) {
			return fmt.Errorf("a close of reason %q says it was made by hand", c.Reason)
		}
		return nil
	}
	switch {
	case h.Op != HandClose && h.Op != HandReattribute:
		return fmt.Errorf("a close by hand of op %q: a close is by %q or %q", h.Op, HandClose, HandReattribute)
	case !c.Whole:
		return errors.New("a close by hand is a whole close")
	case !h.From.IsZero():
		return errors.New("a close says when it took data over, which only a continuation does")
	case h.Op == HandClose && h.Entry != "":
		return fmt.Errorf("a close by hand names a continuation (%q), which only a re-attribute's has", h.Entry)
	case h.Op == HandReattribute && h.Entry == "":
		return errors.New("a re-attribute's close names no continuation")
	}
	return h.validate()
}

// validateHand reports why e's Hand doesn't fit it. An entry of origin
// AccrualByHand is a continuation (HandReattribute), naming the entry it
// continues and when it took that entry's data over (From), no earlier than
// its Start, with its accrual from no earlier than then; or an attribution
// (HandAttribute), which names neither and, standing for no legacy record,
// has no raw bytes. Neither books requests: a continuation's were its
// entry's, and an attribution's data was stored by something the ledger has
// no record of. An entry of any other origin has no Hand.
func (e *AccrualEntry) validateHand() error {
	h := e.Hand
	if e.Origin != AccrualByHand {
		if h != (AccrualHand{}) {
			return fmt.Errorf("a %s entry says it was opened by hand", e.Origin)
		}
		return nil
	}
	switch h.Op {
	case HandReattribute:
		switch {
		case h.Entry == "":
			return errors.New("a continuation names no entry it continues")
		case h.From.IsZero():
			return errors.New("a continuation says no time it took its entry's data over")
		case h.From.Before(e.Start):
			return fmt.Errorf("a continuation took its entry's data over at %s, before its start (%s)",
				h.From.UTC().Format(time.RFC3339), e.Start.UTC().Format(time.RFC3339))
		case e.AccrueFrom.Before(h.From):
			return fmt.Errorf("a continuation accrues from %s, before it took its entry's data over (%s), which its entry counts",
				e.AccrueFrom.UTC().Format(time.RFC3339), h.From.UTC().Format(time.RFC3339))
		}
	case HandAttribute:
		switch {
		case h.Entry != "":
			return fmt.Errorf("an attribution names an entry (%q), which only a continuation does", h.Entry)
		case !h.From.IsZero():
			return errors.New("an attribution says when it took data over, which only a continuation does")
		case e.RawBytes != 0:
			return fmt.Errorf("an attribution of %d raw bytes: it stands for no legacy record, so it counts none", e.RawBytes)
		}
	default:
		return fmt.Errorf("an entry by hand of op %q: an entry is opened by %q or %q", h.Op, HandReattribute, HandAttribute)
	}
	if e.OneTime != (pricelist.Amount{}) {
		return fmt.Errorf("an entry by hand books no requests, but this one books %+v", e.OneTime)
	}
	return h.validate()
}

// settledSince is where e's accrual began: its Start, or, for a
// continuation, when it took its entry's data over (Hand.From). Its
// project's digest holds what it accrued from then to its AccrueFrom.
func (e *AccrualEntry) settledSince() time.Time {
	if e.Origin == AccrualByHand && e.Hand.Op == HandReattribute && e.Hand.From.After(e.Start) {
		return e.Hand.From
	}
	return e.Start
}

// sameHand reports whether a and b are the same change by hand, their times
// compared as instants.
func sameHand(a, b AccrualHand) bool {
	return a.Op == b.Op && a.Note == b.Note && a.Entry == b.Entry && a.At.Equal(b.At) && a.From.Equal(b.From)
}

// HandOp is what a change by hand did (AccrualHand.Op).
type HandOp string

// The changes by hand.
const (
	// HandClose is `budget entry close`: the entry no longer stands for its
	// data from the close's time. It is a whole close, and books the rest of
	// the minimum as early deletion, as any close does.
	HandClose HandOp = "close"
	// HandReattribute is `budget entry reattribute`: from the close's time,
	// the entry's data is another project's. It is a close of the entry that
	// books no early deletion, and a continuation of it in the other project
	// (an entry of origin AccrualByHand), which keeps its Start, so its
	// minimum still counts from the upload.
	HandReattribute HandOp = "reattribute"
	// HandAttribute is `budget reconcile --attribute`: data no project's
	// budget counted, since whose it is couldn't be told, opened in a project
	// from a time the operator gives.
	HandAttribute HandOp = "attribute"
)

// AccrualHand is a change by hand (#2036), on the close or the entry it
// wrote.
type AccrualHand struct {
	// Op is what it did.
	Op HandOp `json:"op"`
	// At is when the command ran: the store's time, or, for an attribution,
	// the reconcile's snapshot. The time the change takes effect is the
	// close's At, or the entry's Start (an attribution) or From (a
	// continuation).
	At time.Time `json:"at"`
	// Note is why, as the operator gave it.
	Note string `json:"note"`
	// Entry is, on a re-attribute's close, the continuation it continues as;
	// on a continuation, the entry it continues. Empty otherwise.
	Entry string `json:"entry,omitempty"`
	// From is, on a continuation, when it took its entry's data over: that
	// entry's close. It accrues from then (AccrueFrom), and its entry until
	// then. Zero otherwise.
	From time.Time `json:"from,omitzero"`
}

// ErrHandChange is a change by hand that can't be made (HandRequest): no
// entry matches, or more than one does, or it isn't open, or the time, the
// note or the projects can't be used. It is the operator's mistake, so
// `budget entry` exits 2 on it, having written nothing.
var ErrHandChange = errors.New("budget entry")

// HandRequest is a change of an accrual entry by hand (#2036): `budget entry
// close` or `budget entry reattribute`.
type HandRequest struct {
	// Op is HandClose or HandReattribute.
	Op HandOp
	// Project is the project whose entry it is; To, for a re-attribute, the
	// project its data is from At on. To may have no budget set.
	Project, To string
	// UploadID, Location and Class name the entry: its upload, its location
	// (an s3:// location, in any form ParseLocation reads), or NoLocation for
	// one recorded with none, and its class, as S3 lists it.
	UploadID   string
	Location   string
	NoLocation bool
	Class      string
	// Entry is the entry's id, in full or its first 12 characters, as a
	// report prints it: needed only when more than one open entry matches.
	Entry string
	// At is when the change takes effect, no later than now.
	At time.Time
	// Note is why it is made (validateNote).
	Note string
}

// HandReport is what a change by hand did, or would do.
type HandReport struct {
	Op       HandOp `json:"op"`
	Project  string `json:"project"`
	To       string `json:"to,omitempty"`
	UploadID string `json:"upload_id"`
	// Location is the entry's, s3://bucket[/prefix]; empty for one recorded
	// with none. Class is its class, as S3 lists it.
	Location string `json:"location"`
	Class    string `json:"class"`
	// EntryID is the entry closed.
	EntryID string `json:"entry_id"`
	// At is when the change takes effect; Ran, when the command ran, the
	// store's time, which the change records (AccrualHand.At).
	At   time.Time `json:"at"`
	Ran  time.Time `json:"ran"`
	Note string    `json:"note"`
	// Bytes and Objects are what the entry stored at At, which its close
	// ends, and, for a re-attribute, its continuation stores from then.
	Bytes   int64 `json:"bytes"`
	Objects int64 `json:"objects"`
	// CloseID is the entry's close; ContinuationID, a re-attribute's
	// continuation in To.
	CloseID        string `json:"close_id"`
	ContinuationID string `json:"continuation_id,omitempty"`
	// EarlyDeletion is what the close books at At for the rest of the
	// entry's minimum: none for a re-attribute, whose continuation keeps it.
	EarlyDeletion pricelist.Amount `json:"early_deletion,omitzero"`
	// Closed and Opened are whether the ledger held the close, and the
	// continuation, already: a change made before, which writes nothing
	// again, or a re-attribute whose continuation was written but whose
	// close wasn't, which writes its close.
	Closed bool `json:"already_closed,omitempty"`
	Opened bool `json:"already_opened,omitempty"`
	// Totals is each project's budget window total, before and after.
	Totals []HandTotal `json:"totals"`
	// Apply is whether the ledger was to be written; Written whether it was.
	Apply   bool `json:"apply"`
	Written bool `json:"written"`
}

// HandTotal is a project's cost budget window's projected total (the gate's,
// with no upload) before and after a change by hand, at list and net.
type HandTotal struct {
	Project string `json:"project"`
	// Window is the budget's window: its type, and its bounds (none for a
	// lifetime window, or a project with no budget, which is lifetime).
	Window      WindowType       `json:"window"`
	WindowStart time.Time        `json:"window_start,omitzero"`
	WindowEnd   time.Time        `json:"window_end,omitzero"`
	Before      pricelist.Amount `json:"before"`
	After       pricelist.Amount `json:"after"`
	// Budget is the project's cost budget, net; 0 for none. Over is whether
	// After is over it.
	Budget float64 `json:"budget,omitempty"`
	Over   bool    `json:"over,omitempty"`
}

// handID is the id of what a change by hand writes: a hash of what it is,
// the entry it changes and when it takes effect, so a retried or repeated
// command writes the same close, and continuation, and never a second.
func handID(op, entry string, at time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"hand", op, entry, at.UTC().Format(time.RFC3339Nano)}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// refuseHand is ErrHandChange, for why.
func refuseHand(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrHandChange, fmt.Sprintf(format, args...))
}

// validate reports why r can't be planned at now, as ErrHandChange.
func (r HandRequest) validate(now time.Time) error {
	switch {
	case r.Op != HandClose && r.Op != HandReattribute:
		return fmt.Errorf("budget entry: a change by hand of op %q", r.Op)
	case r.Project == "":
		return refuseHand("no project names the entry")
	case r.Op == HandReattribute && r.To == "":
		return refuseHand("--to names no project to re-attribute the entry to")
	case r.Op == HandReattribute && r.To == r.Project:
		return refuseHand("--to %q is the entry's own project", r.To)
	case r.UploadID == "":
		return refuseHand("--upload names no upload")
	case r.Class == "":
		return refuseHand("--class names no storage class")
	case r.NoLocation && r.Location != "":
		return refuseHand("--no-location and --location %q both name where the entry is recorded", r.Location)
	case !r.NoLocation && r.Location == "":
		return refuseHand("--location names no location: give the entry's, or --no-location for one recorded with none")
	case r.At.IsZero():
		return refuseHand("--at gives no time")
	case r.At.After(now):
		return refuseHand("--at %s is after now (%s, the budget store's time)", r.At.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if err := validateNote(r.Note); err != nil {
		return refuseHand("--note: %v", err)
	}
	if !r.NoLocation {
		key, err := canonicalLocation(r.Location)
		switch {
		case err != nil:
			return refuseHand("--location: %v", err)
		case key == "":
			return refuseHand("--location %q names no location", r.Location)
		}
	}
	return nil
}

// handPhase is how much of a change by hand a plan makes (planHand).
type handPhase int

const (
	// handAll is the whole change: a close's, or a dry run's.
	handAll handPhase = iota
	// handOpen is a re-attribute's first save: its continuation alone.
	handOpen
	// handFinish is its second: the entry's close, once its continuation is
	// in the ledger.
	handFinish
)

// planHand returns l with req made at now (the store's time, which it
// records), as far as phase, the report of it, and whether anything changed;
// or why it can't be made, as ErrHandChange. It changes nothing in l.
//
// A re-attribute is two saves, since its entry and its continuation are in
// different projects, which an S3 store writes as different objects, one
// after the other: its continuation first (handOpen), then its entry's
// close (handFinish). A crash between them leaves both open, which counts
// the data twice, from At, and errs high, never low; a plan of the same
// request again finds the continuation, and writes only the close.
func planHand(l AccrualLedger, req HandRequest, now time.Time, phase handPhase) (AccrualLedger, HandReport, bool, error) {
	if err := req.validate(now); err != nil {
		return AccrualLedger{}, HandReport{}, false, err
	}
	key := ""
	if !req.NoLocation {
		key, _ = canonicalLocation(req.Location) // validate parsed it
	}
	class := normClass(req.Class)
	at := req.At.UTC()
	rep := HandReport{Op: req.Op, Project: req.Project, To: req.To, UploadID: req.UploadID, Location: key, Class: class,
		At: at, Ran: now.UTC(), Note: req.Note, Totals: []HandTotal{}}
	i, err := handTarget(l, req, key, class, at)
	if err != nil {
		return AccrualLedger{}, HandReport{}, false, err
	}
	out := l.clone()
	x := &out.Entries[i]
	closeID := handID(string(req.Op), x.ID, at)
	rep.EntryID, rep.CloseID = x.ID, closeID
	was := *x
	was.Closes = slices.DeleteFunc(slices.Clone(x.Closes), func(c AccrualClose) bool { return c.ID == closeID })
	rep.Closed = len(was.Closes) < len(x.Closes)
	rep.Bytes, rep.Objects, _ = was.openSize()
	if !rep.Closed {
		if err := handTimeFits(&was, req, at); err != nil {
			return AccrualLedger{}, HandReport{}, false, err
		}
	}

	var y *AccrualEntry // a re-attribute's continuation, as the ledger holds it
	yID := ""
	if req.Op == HandReattribute {
		yID = handID("continuation", x.ID, at)
		rep.ContinuationID = yID
	}
	for j := range out.Entries {
		e := &out.Entries[j]
		if e.Origin != AccrualByHand || e.Hand.Op != HandReattribute || e.Hand.Entry != x.ID {
			continue
		}
		switch {
		case e.ID == yID && e.Project == req.To:
			y = e
		case !rep.Closed:
			return AccrualLedger{}, HandReport{}, false, refuseHand("a re-attribute of entry %q to project %q from %s is half done: "+
				"its continuation %q is written, but the entry's close isn't, so both count its data from then, which errs high; "+
				"run budget entry reattribute again with --to %q --at %s to finish it",
				x.ID, e.Project, e.Hand.From.UTC().Format(time.RFC3339), e.ID, e.Project, e.Hand.From.UTC().Format(time.RFC3339))
		case e.ID == yID:
			return AccrualLedger{}, HandReport{}, false, refuseHand("entry %q was re-attributed from %s to project %q already, not %q",
				x.ID, at.Format(time.RFC3339), e.Project, req.To)
		}
	}
	rep.Opened = y != nil || req.Op == HandReattribute && out.Digests[req.To].dropped(yID)
	switch {
	case req.Op == HandReattribute && rep.Closed && !rep.Opened:
		return AccrualLedger{}, HandReport{}, false, fmt.Errorf("budget entry: entry %q is closed by its re-attribute, but its continuation %q isn't in the ledger", x.ID, yID)
	case phase == handFinish && req.Op == HandReattribute && !rep.Opened:
		return AccrualLedger{}, HandReport{}, false, fmt.Errorf("budget entry: the continuation %q of entry %q isn't in the ledger, so its close isn't written", yID, x.ID)
	}

	changed := false
	if req.Op == HandReattribute && !rep.Opened && phase != handFinish {
		out.Entries = append(out.Entries, continuation(was, req, yID, at, now))
		x = &out.Entries[i] // the append may have moved it
		changed = true
	}
	if !rep.Closed && phase != handOpen {
		x.Closes = append(x.Closes, AccrualClose{
			ID: closeID, At: at, Whole: true, Reason: CloseHand,
			Hand: AccrualHand{Op: req.Op, At: now.UTC(), Note: req.Note, Entry: yID},
		})
		x.dropRepricingsPastClose() // a re-pricing at or after it prices nothing of x; a continuation keeps it
		changed = true
	}
	if req.Op == HandClose {
		rep.EarlyDeletion = x.earlyDeletionAt(at)
	}
	if changed {
		if err := out.Validate(); err != nil {
			return AccrualLedger{}, HandReport{}, false, fmt.Errorf("budget entry: %w", err)
		}
	}
	return out, rep, changed, nil
}

// handTarget is the index in l of the entry req names, open or closed by req
// already (its close's id), or why none can be changed, as ErrHandChange.
func handTarget(l AccrualLedger, req HandRequest, key, class string, at time.Time) (int, error) {
	where := fmt.Sprintf("under %q", key)
	if req.NoLocation {
		where = "with no location"
	}
	sel := fmt.Sprintf("upload %q, %s, in %q", req.UploadID, where, class)
	in := func(e *AccrualEntry) bool {
		if e.Project != req.Project || e.UploadID != req.UploadID || e.listedClass() != class {
			return false
		}
		if req.NoLocation {
			return e.Location == ""
		}
		k, err := canonicalLocation(e.Location)
		return err == nil && k == key
	}
	usable := func(e *AccrualEntry) bool {
		_, _, open := e.openSize()
		return open || slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return c.ID == handID(string(req.Op), e.ID, at) })
	}
	live := l.live()
	if req.Entry != "" {
		var named []int
		for _, i := range live {
			e := &l.Entries[i]
			if e.Project == req.Project && (e.ID == req.Entry || len(req.Entry) >= 12 && strings.HasPrefix(e.ID, req.Entry)) {
				named = append(named, i)
			}
		}
		switch {
		case len(named) == 0:
			return 0, refuseHand("project %q has no entry %q in the ledger (an entry closed and settled into its project's digest isn't in it to change)",
				req.Project, req.Entry)
		case len(named) > 1:
			var ids []string
			for _, i := range named {
				ids = append(ids, l.Entries[i].ID)
			}
			return 0, refuseHand("--entry %q is the start of more than one of project %q's entries (%s); give more of its id",
				req.Entry, req.Project, strings.Join(quoted(ids), ", "))
		}
		e := &l.Entries[named[0]]
		switch {
		case e.Origin == AccrualCarried:
			return 0, refuseHand("entry %q is a carried entry: it stands for the totals of records trimmed from the legacy ledger, not an upload's data", e.ID)
		case !in(e):
			loc := cmp.Or(e.Location, "no location")
			return 0, refuseHand("entry %q is upload %q's, under %q, in %q, not the entry of %s", e.ID, e.UploadID, loc, e.listedClass(), sel)
		case !usable(e):
			return 0, refuseHand("%s", notOpen(e))
		}
		return named[0], nil
	}
	var matched, open []int
	for _, i := range live {
		e := &l.Entries[i]
		if e.Origin == AccrualCarried || !in(e) {
			continue
		}
		matched = append(matched, i)
		if usable(e) {
			open = append(open, i)
		}
	}
	switch {
	case len(open) == 1:
		return open[0], nil
	case len(open) > 1:
		var each []string
		for _, i := range open {
			e := &l.Entries[i]
			bytes, objects, _ := e.openSize()
			each = append(each, fmt.Sprintf("%q (%d bytes in %d objects, recorded %s)", e.ID, bytes, objects, e.Start.UTC().Format(time.RFC3339)))
		}
		return 0, refuseHand("%d open entries of project %q match %s: %s; name one with --entry ID", len(open), req.Project, sel, strings.Join(each, ", "))
	case len(matched) > 0:
		var why []string
		for _, i := range matched {
			why = append(why, notOpen(&l.Entries[i]))
		}
		return 0, refuseHand("%s", strings.Join(why, "; "))
	}
	return 0, refuseHand("no entry of project %q matches %s (an entry closed and settled into its project's digest isn't in the ledger to change)",
		req.Project, sel)
}

// notOpen says why e, closed, can't be changed by hand: when it was closed,
// and by what.
func notOpen(e *AccrualEntry) string {
	end, _ := e.ClosedAt()
	by := "a close"
	for _, c := range e.orderedCloses() {
		if c.Whole || !c.At.After(end) {
			by = fmt.Sprintf("a close of reason %q", c.Reason)
			if c.By != "" {
				by += fmt.Sprintf(" by %q", c.By)
			}
			if c.Reason == CloseHand {
				by += fmt.Sprintf(" (%s: %q)", c.Hand.Op, c.Hand.Note)
			}
		}
	}
	return fmt.Sprintf("entry %q isn't open: it was closed at %s, by %s", e.ID, end.UTC().Format(time.RFC3339), by)
}

// handTimeFits reports why at can't be when req changes e, which is open,
// as ErrHandChange: it is a carried entry, or a provisional adoption to be
// re-attributed; or at is before e was recorded, before it took its data
// over, for a continuation, before its settled accrual (AccrueFrom, where
// its project's digest holds its storage, so a close
// dated before it would be taken there without saying so), or before its
// latest close, whose listing measured what it left.
func handTimeFits(e *AccrualEntry, req HandRequest, at time.Time) error {
	switch {
	case e.Origin == AccrualCarried:
		return refuseHand("entry %q is a carried entry: it stands for the totals of records trimmed from the legacy ledger, not an upload's data", e.ID)
	case req.Op == HandReattribute && e.Provisional != nil:
		return refuseHand("entry %q is a provisional adoption, priced as the AWS Price List couldn't price it: the first save the Price List "+
			"prices it for re-prices it from its start, so it can't be continued in another project until then", e.ID)
	case at.Before(e.Start):
		return refuseHand("--at %s is before entry %q was recorded (%s)", at.Format(time.RFC3339), e.ID, e.Start.UTC().Format(time.RFC3339))
	case at.Before(e.settledSince()):
		return refuseHand("--at %s is before entry %q took its data over from entry %q (%s)", at.Format(time.RFC3339), e.ID, e.Hand.Entry,
			e.settledSince().UTC().Format(time.RFC3339))
	case at.Before(e.accrueFrom()):
		return refuseHand("--at %s is before %s, to which the ledger has settled entry %q's accrual into project %q's digest: a close dated "+
			"before it would be taken there; give a time at or after it", at.Format(time.RFC3339), e.accrueFrom().UTC().Format(time.RFC3339), e.ID, e.Project)
	}
	for _, c := range e.Closes {
		if at.Before(c.At) {
			return refuseHand("--at %s is before entry %q's close %q at %s (%s), whose listing measured what it left: a close by hand dated before it "+
				"would apply before it; give a time at or after it", at.Format(time.RFC3339), e.ID, c.ID, c.At.UTC().Format(time.RFC3339), c.Reason)
		}
	}
	return nil
}

// continuation is x's continuation in req.To from at (HandReattribute),
// with id: x's Start and minimum, so its minimum still counts from the
// upload; its upload, location, class, region and cohort; what it stores at
// at, on x's basis (stored bytes where x was measured, raw bytes where x
// was priced on them, so it is priced, and reconciled, as x was); the rate
// in force at at, and x's re-pricings after it; accruing from at, and
// booking no requests, which x booked.
func continuation(x AccrualEntry, req HandRequest, id string, at, now time.Time) AccrualEntry {
	bytes, objects, _ := x.openSize()
	y := AccrualEntry{
		ID: id, Project: req.To, UploadID: x.UploadID, Location: x.Location,
		Class: x.Class, RecordedClass: x.RecordedClass, Region: x.Region,
		Objects: objects, Rate: *x.rateAt(at), MinDays: x.MinDays,
		Start: x.Start, AccrueFrom: at, Origin: AccrualByHand,
		Hand: AccrualHand{Op: HandReattribute, At: now.UTC(), Note: req.Note, Entry: x.ID, From: at},
	}
	y.Rate.Discounts = slices.Clone(y.Rate.Discounts)
	if x.measured() {
		y.StoredBytes = bytes
	} else {
		y.RawBytes = bytes
	}
	if x.Chunks != nil {
		c := *x.Chunks
		y.Chunks = &c
	}
	for _, r := range x.orderedRepricings() {
		if r.At.After(at) {
			r.ID = handID("reprice", id, r.At)
			r.Rate.Discounts = slices.Clone(r.Rate.Discounts)
			y.Repricings = append(y.Repricings, r)
		}
	}
	return y
}

// ChangeEntry makes req, a change of an accrual entry by hand (#2036), at
// the store's time. Without apply it plans it against the ledger as last
// read, and writes nothing. With apply it writes it as every planned save
// is written (savePlannedLocked), the plan made again on each fresh read of
// the store, so a refusal holds against what another writer saved in
// between. A close is one save; a re-attribute two (planHand), and when the
// second fails the error says what the first wrote. A change the ledger
// holds already writes nothing again. The report gives each project's
// budget window total before and after.
func (m *Manager) ChangeEntry(ctx context.Context, req HandRequest, apply bool) (HandReport, error) {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return HandReport{}, fmt.Errorf("the accrual ledger can't be changed: %w", err)
	}
	now := b.storeNowLocked()
	before := b.view.clone()
	planned, rep, _, err := planHand(before, req, now, handAll)
	if err != nil {
		return HandReport{}, err
	}
	projects := []string{req.Project}
	if req.Op == HandReattribute {
		projects = append(projects, req.To)
	}
	if !apply {
		rep.Totals = m.handTotals(before, planned, now, projects)
		return rep, nil
	}
	phases := []handPhase{handAll}
	if req.Op == HandReattribute {
		phases = []handPhase{handOpen, handFinish}
	}
	wrote, opened := false, false
	for k, phase := range phases {
		w, _, err := b.savePlannedLocked(ctx, func(l AccrualLedger) (AccrualLedger, bool, error) {
			out, got, changed, err := planHand(l, req, now, phase)
			if err == nil {
				rep = got // the plan of the read last written, or found with nothing to write
				if phase == handOpen {
					opened = got.Opened
				}
			}
			return out, changed, err
		})
		if err != nil {
			if k > 0 && wrote {
				return HandReport{}, fmt.Errorf("budget entry: the continuation %q of entry %q was written in project %q, but the entry's close wasn't, "+
					"so both count its data from %s, which errs high; run the same command again to finish it: %v",
					rep.ContinuationID, rep.EntryID, req.To, rep.At.Format(time.RFC3339), err)
			}
			return HandReport{}, err
		}
		wrote = wrote || w
	}
	if req.Op == HandReattribute {
		rep.Opened = opened // whether the continuation was there before this command wrote it
	}
	rep.Apply, rep.Written = true, wrote
	rep.Totals = m.handTotals(before, b.view, now, projects)
	return rep, nil
}

// handTotals is each of projects' budget window totals in before and after
// at now: the window of its cost budget (lifetime for none), projected as
// the gate projects it with no upload.
func (m *Manager) handTotals(before, after AccrualLedger, now time.Time, projects []string) []HandTotal {
	out := make([]HandTotal, 0, len(projects))
	for _, p := range projects {
		pb := m.config.ProjectBudgets[p]
		w, _ := WindowOf(pb.BudgetPeriod, now)
		t := HandTotal{Project: p, Window: w.Type, WindowStart: w.Start, WindowEnd: w.End,
			Before: windowTotal(before, w, p, now), After: windowTotal(after, w, p, now), Budget: pb.MaxBudget}
		t.Over = t.Budget > 0 && t.After.NetCost > t.Budget
		out = append(out, t)
	}
	return out
}

// windowTotal is project's total in w at now in l, as the gate projects it
// with no upload (ProjectWindow), from w's start when it hasn't started; for
// a window that has ended, or one that can't be projected, what it accrued.
func windowTotal(l AccrualLedger, w Window, project string, now time.Time) pricelist.Amount {
	at := now
	if !w.Start.IsZero() && at.Before(w.Start) {
		at = w.Start
	}
	if !w.End.IsZero() && !at.Before(w.End) {
		return l.accruedIn(w, project, false, now)
	}
	p, err := l.ProjectWindow(w, project, false, at)
	if err != nil {
		return l.accruedIn(w, project, false, now)
	}
	return p.WithoutUpload()
}

// AccrualSighting is when an --apply reconcile first listed an upload's data
// under a location, in a class, that no project's budget counted (#2036):
// the snapshot of its listings. --attribute's TIME is no later than it, so
// attributed data is counted from no later than it was first seen uncounted.
type AccrualSighting struct {
	UploadID string `json:"upload_id"`
	// Location is where it was listed, s3://bucket[/prefix]
	// (canonicalLocation).
	Location string `json:"location"`
	// Class is its class, as S3 lists it (normClass).
	Class string `json:"class"`
	// At is the snapshot that first listed it, uncounted.
	At time.Time `json:"at"`
}

// compareSightings orders first sightings as the ledger sorts them: by
// location, upload and class. 0 is two of the same data.
func compareSightings(a, b AccrualSighting) int {
	return cmp.Or(strings.Compare(a.Location, b.Location), strings.Compare(a.UploadID, b.UploadID), strings.Compare(a.Class, b.Class))
}

// validate reports why s isn't a first sighting.
func (s AccrualSighting) validate() error {
	switch {
	case s.UploadID == "":
		return errors.New("it names no upload")
	case s.Location == "":
		return errors.New("it names no location")
	case s.Class == "":
		return errors.New("it names no class")
	case normClass(s.Class) != s.Class:
		return fmt.Errorf("its class isn't as S3 lists it (%q)", normClass(s.Class))
	case s.At.IsZero():
		return errors.New("it has no time")
	}
	key, err := canonicalLocation(s.Location)
	switch {
	case err != nil:
		return fmt.Errorf("its location: %w", err)
	case key != s.Location:
		return fmt.Errorf("its location isn't in s3://bucket[/prefix] form (%q)", key)
	}
	return nil
}

// validateSightings reports why ss aren't a ledger's first sightings: one
// isn't one, or they aren't sorted by location, upload and class, each once.
func validateSightings(ss []AccrualSighting) error {
	for i, s := range ss {
		if err := s.validate(); err != nil {
			return fmt.Errorf("accrual first sighting of upload %q, under %q, in %q: %w", s.UploadID, s.Location, s.Class, err)
		}
		if i > 0 && compareSightings(ss[i-1], s) >= 0 {
			return fmt.Errorf("accrual first sightings aren't sorted by location, upload and class, each once (upload %q under %q in %q, then upload %q under %q in %q)",
				ss[i-1].UploadID, ss[i-1].Location, ss[i-1].Class, s.UploadID, s.Location, s.Class)
		}
	}
	return nil
}
