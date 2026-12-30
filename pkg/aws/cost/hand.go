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

// validateNote reports why note can't be a stored change by hand's: empty
// (only spaces and format characters, which say nothing), not UTF-8, longer
// than MaxHandNote characters, or holding a character that would act on a
// terminal or reorder the line it is printed in (noteRefuses), named by its
// code point. It is the rule each ledger read checks a note by, so it takes
// any other character: a note in any script, with any space separator and
// any format character, such as an emoji's zero-width joiner (#2882). A new
// note is checked by validateNewNote, which takes less.
func validateNote(note string) error {
	switch n := utf8.RuneCountInString(note); {
	case strings.TrimFunc(note, isBlankInNote) == "":
		return errors.New("its note is empty: say why the change was made")
	case !utf8.ValidString(note):
		return errors.New("its note isn't UTF-8")
	case n > MaxHandNote:
		return fmt.Errorf("its note is %d characters, more than %d", n, MaxHandNote)
	}
	if i, r, why := firstInNote(note, noteRefuses); why != "" {
		return fmt.Errorf("its note holds %U, %s, at character %d: a note is a line of text, "+
			"with no control character, line or paragraph separator, or bidirectional override or isolate", r, why, i)
	}
	return nil
}

// validateNewNote reports why note can't be given for a change by hand now:
// validateNote's reasons, or a character unicode.IsPrint doesn't take, a
// space other than U+0020, a format character, a private-use or an
// unassigned one. v0.52.0 to v0.55.0 refuse a note that holds one, and so
// find a ledger that holds it corrupt, and enforce no budget from it, so it
// isn't written until those releases are no longer in use (#2882).
func validateNewNote(note string) error {
	if err := validateNote(note); err != nil {
		return err
	}
	if i, r, why := firstInNote(note, notPrintedByOlderReleases); why != "" {
		return fmt.Errorf("its note holds %U, %s, at character %d, and a cargoship before v0.56.0 would find the budget store's ledger corrupt "+
			"with it: type U+0020 for a space, and leave the other characters out", r, why, i)
	}
	return nil
}

// isBlankInNote reports whether r says nothing in a note: a space, or a
// format character, which prints as nothing.
func isBlankInNote(r rune) bool {
	return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
}

// firstInNote returns the first character of note that refuses names, as
// its place (from 1), itself and what refuses says it is, or a why of ""
// when there is none.
func firstInNote(note string, refuses func(rune) string) (int, rune, string) {
	i := 0
	for _, r := range note {
		i++
		if why := refuses(r); why != "" {
			return i, r, why
		}
	}
	return 0, 0, ""
}

// noteRefuses says what r is when no note may hold it, and "" otherwise: a
// C0 or C1 control or DEL, which a terminal acts on; a line or paragraph
// separator, which breaks the line; or a bidirectional embedding, override
// or isolate, which reorders the text after it (U+202A to U+202E, U+2066 to
// U+2069).
func noteRefuses(r rune) string {
	switch {
	case unicode.Is(unicode.Cc, r):
		return "a control character"
	case r == '\u2028':
		return "a line separator"
	case r == '\u2029':
		return "a paragraph separator"
	case r >= '\u202a' && r <= '\u202e':
		return "a bidirectional embedding or override"
	case r >= '\u2066' && r <= '\u2069':
		return "a bidirectional isolate"
	}
	return ""
}

// notPrintedByOlderReleases says what r is when unicode.IsPrint doesn't
// take it, as v0.52.0 to v0.55.0 refuse a note by, and "" otherwise.
func notPrintedByOlderReleases(r rune) string {
	switch {
	case unicode.IsPrint(r):
		return ""
	case unicode.Is(unicode.Zs, r):
		return "a space other than U+0020"
	case unicode.Is(unicode.Cf, r):
		return "a format character"
	case unicode.Is(unicode.Co, r):
		return "a private-use character"
	case noteRefuses(r) != "":
		return noteRefuses(r)
	}
	return "a character Unicode doesn't assign"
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
// continuation, with no From and nothing of what it continues
// (ContinuesListed); a close of any other reason has no Hand.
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
	case h.ContinuesListed:
		return errors.New("a close says it continues an entry a listing opened, which only a continuation does")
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
// its Start, with its accrual from no earlier than then, and whether a
// listing opened that entry (ContinuesListed); or an attribution
// (HandAttribute), which says none of these and, standing for no legacy
// record, has no raw bytes. Neither books requests: a continuation's were its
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
		case h.ContinuesListed:
			return errors.New("an attribution says it continues an entry a listing opened, which only a continuation does")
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
	return a.Op == b.Op && a.Note == b.Note && a.Entry == b.Entry && a.At.Equal(b.At) && a.From.Equal(b.From) &&
		a.ContinuesListed == b.ContinuesListed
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
	// ContinuesListed is, on a continuation, that a listing opened the entry
	// it continues: a reconcile (openedByAListing) or a balance, or that the
	// entry is itself such a continuation (#3088 review, round 7). It was
	// opened from the same listing, and keeps its record (continuation), so
	// a deletion dated before that listing leaves it as it leaves the entry
	// (openedSince), with or without the entry in the ledger, which
	// settlement drops. A continuation a release before v0.57.0 wrote says
	// nothing of it, and is read by the entry it continues while that is in
	// the ledger (listedIn, round 8). False otherwise. A continuation that says so is
	// format 3 (AccrualEntry.format): a build of format 2 reads it as one of
	// an upload's own entry, and closes it on such a deletion, erring low.
	ContinuesListed bool `json:"continues_listed,omitempty"`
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
	// Note is why it is made (validateNewNote).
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
	// ClosesAt is, for a re-attribute that finishes one whose continuation
	// an earlier run wrote, when the entry is closed where that is after At:
	// its accrual settled, or a close measured it, past At since, or another
	// change closed it then. Both projects count its data from At to then,
	// which errs high (#2058 review, M2). For a close that finishes one an
	// earlier run wrote under way (Closing), and not its close, it is when
	// the entry is closed where its accrual settled, or a close measured it,
	// past At since: its storage is counted to then, which errs high (round
	// 3). Zero otherwise.
	ClosesAt time.Time `json:"closes_at,omitzero"`
	// ClosedOtherwise is whether, for such a re-attribute, another change
	// closed the entry, so there is no close to write: a listing's, a
	// delete's or one by hand, made before its continuation was written or
	// after.
	ClosedOtherwise bool `json:"closed_otherwise,omitempty"`
	// EarlyDeletion is what the close books for the rest of the entry's
	// minimum, at the close (At, or ClosesAt where that is later), and not
	// what another close of the entry books at the same instant: none for a
	// re-attribute, whose continuation keeps it.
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

// continuationID is the id of entry's continuation in project to from at
// (HandReattribute). It names to, so a re-attribute of entry to another
// project from the same time is another entry: two run at once never write
// one id into two projects' shards of an S3 store, which no load could read
// (#2058 review, M1).
func continuationID(entry, to string, at time.Time) string {
	return handID("continuation\x00"+to, entry, at)
}

// handCloseID is the id of the close of entry at at that req writes. A
// re-attribute's names the project, as its continuation's does, so a close
// by a re-attribute to another project is another close.
func handCloseID(req HandRequest, entry string, at time.Time) string {
	if req.Op == HandReattribute {
		return handID(string(req.Op)+"\x00"+req.To, entry, at)
	}
	return handID(string(req.Op), entry, at)
}

// AccrualReattributing is a re-attribute under way (#2058 review, M1): the
// first of its two saves writes it, with the continuation, and the second
// removes it, with the entry's close. An S3 store keeps it in meta.json,
// which every save writes first, with a conditional PUT, before any shard:
// so of two re-attributes of one entry run at once, which write their
// continuations to different shards, the second's first save fails on
// meta.json, reads the first's, and is refused, having written nothing.
type AccrualReattributing struct {
	// Entry is the entry re-attributed, and Project its project.
	Entry   string `json:"entry"`
	Project string `json:"project"`
	// To is the project it is re-attributed to, From (--at) when.
	To   string    `json:"to"`
	From time.Time `json:"from"`
	// Continuation is its continuation's id (continuationID).
	Continuation string `json:"continuation"`
}

// validate reports why r isn't a re-attribute under way.
func (r AccrualReattributing) validate() error {
	switch {
	case r.Entry == "":
		return errors.New("it names no entry")
	case r.Project == "":
		return errors.New("it names no project")
	case r.To == "":
		return errors.New("it names no project to re-attribute it to")
	case r.To == r.Project:
		return errors.New("it re-attributes it to its own project")
	case r.From.IsZero():
		return errors.New("it has no time")
	case r.Continuation == "":
		return errors.New("it names no continuation")
	}
	return nil
}

// compareReattributing orders re-attributes under way as the ledger sorts
// them: by entry, then continuation.
func compareReattributing(a, b AccrualReattributing) int {
	return cmp.Or(strings.Compare(a.Entry, b.Entry), strings.Compare(a.Continuation, b.Continuation))
}

// validateReattributing reports why rs aren't a ledger's re-attributes
// under way: one that isn't one, or rs not sorted, each once. Two of one
// entry are read, so a ledger that holds them is never unreadable: a plan
// refuses each until one is finished.
func validateReattributing(rs []AccrualReattributing) error {
	for i, r := range rs {
		if err := r.validate(); err != nil {
			return fmt.Errorf("a re-attribute under way, of entry %q: %w", r.Entry, err)
		}
		if i > 0 && compareReattributing(rs[i-1], r) >= 0 {
			return errors.New("each re-attribute under way the ledger holds: they aren't sorted by entry and continuation, each once")
		}
	}
	return nil
}

// AccrualClosing is a close by hand under way (#2058 review, round 2): its
// one save writes it with the entry's close, and an S3 store writes
// meta.json, which holds it, first, with a conditional PUT, and the entry's
// shard after. So a re-attribute of the entry, or another close of it, run
// at once, fails its own PUT of meta.json, or reads this one: either way it
// is refused while the entry is open, having written nothing. It stays
// until a later change by hand finds its entry closed or gone
// (doneClosing): a settlement keeps it, as the close's own save settles a
// ledger whose entry it has closed already (round 3). While its entry is
// open, the same close run again finishes it, whatever became of the entry
// since.
type AccrualClosing struct {
	// Entry is the entry closed, and Project its project.
	Entry   string `json:"entry"`
	Project string `json:"project"`
	// At is when it is closed (--at), and Close the close's id
	// (handCloseID).
	At    time.Time `json:"at"`
	Close string    `json:"close"`
}

// validate reports why c isn't a close by hand under way.
func (c AccrualClosing) validate() error {
	switch {
	case c.Entry == "":
		return errors.New("it names no entry")
	case c.Project == "":
		return errors.New("it names no project")
	case c.At.IsZero():
		return errors.New("it has no time")
	case c.Close == "":
		return errors.New("it names no close")
	}
	return nil
}

// compareClosing orders closes by hand under way as the ledger sorts them:
// by entry, then close.
func compareClosing(a, b AccrualClosing) int {
	return cmp.Or(strings.Compare(a.Entry, b.Entry), strings.Compare(a.Close, b.Close))
}

// validateClosing reports why cs aren't a ledger's closes by hand under
// way: one that isn't one, or cs not sorted, each once.
func validateClosing(cs []AccrualClosing) error {
	for i, c := range cs {
		if err := c.validate(); err != nil {
			return fmt.Errorf("a close by hand under way, of entry %q: %w", c.Entry, err)
		}
		if i > 0 && compareClosing(cs[i-1], c) >= 0 {
			return errors.New("each close by hand under way the ledger holds: they aren't sorted by entry and close, each once")
		}
	}
	return nil
}

// openIDs is the ids of l's open entries.
func openIDs(l AccrualLedger) map[string]bool {
	open := map[string]bool{}
	for i := range l.Entries {
		if _, _, ok := l.Entries[i].openSize(); ok {
			open[l.Entries[i].ID] = true
		}
	}
	return open
}

// doneClosing is cs without those whose entry is closed in l, or gone from
// it: their close is written, so nothing is left under way.
func doneClosing(l AccrualLedger, cs []AccrualClosing) []AccrualClosing {
	open := openIDs(l)
	var out []AccrualClosing
	for _, c := range cs {
		if open[c.Entry] {
			out = append(out, c)
		}
	}
	return out
}

// continuationWritten is whether r's continuation was written: it is in
// l's entries, or settled into its project's digest.
func continuationWritten(l AccrualLedger, r AccrualReattributing) bool {
	return slices.ContainsFunc(l.Entries, func(e AccrualEntry) bool { return e.ID == r.Continuation }) || l.Digests[r.To].dropped(r.Continuation)
}

// underWay is why a change by hand of entry x can't be made while another
// re-attribute of it is under way, or half done, or a close of it is under
// way, or "": a re-attribute's first save wrote it under way
// (Reattributing) and not yet its continuation, or wrote its continuation,
// which is open, but not the entry's close; or a close's save wrote it under
// way (Closing) and the entry is open. ours is the change's own
// continuation's id, and ourClose its close's, which are neither; mine is
// whether this change's own first save was made, too. A closed continuation
// is no re-attribute half done (#2058 review, M2), so a stray one, closed by
// hand, refuses nothing; nor is one settled into its project's digest
// (round 2).
func underWay(l AccrualLedger, x, ours, ourClose string, mine bool) string {
	also := ""
	if mine {
		also = fmt.Sprintf("; this re-attribute's first save was made too (its continuation %q), so close one of the two continuations "+
			"by hand first (budget entry close), and then finish the other", ours)
	}
	if open := openIDs(l); open[x] {
		for _, c := range l.Closing {
			if c.Entry == x && c.Close != ourClose {
				at := c.At.UTC().Format(time.RFC3339)
				return fmt.Sprintf("a close by hand of entry %q at %s is under way: its save began, and may not have written the close; "+
					"run budget entry close again with --at %s to finish it", x, at, at)
			}
		}
	}
	for _, r := range l.Reattributing {
		if r.Entry == x && r.Continuation != ours && !continuationWritten(l, r) {
			from := r.From.UTC().Format(time.RFC3339)
			return fmt.Sprintf("a re-attribute of entry %q to project %q from %s is under way: its first save began, and may have written its "+
				"continuation %q, which counts its data from then beside the entry, which errs high; run budget entry reattribute again with "+
				"--to %q --at %s to finish it%s", x, r.To, from, r.Continuation, r.To, from, also)
		}
	}
	for i := range l.Entries {
		e := &l.Entries[i]
		if e.Origin != AccrualByHand || e.Hand.Op != HandReattribute || e.Hand.Entry != x || e.ID == ours {
			continue
		}
		if _, closed := e.ClosedAt(); closed || closedFor(l, x, e.ID) {
			continue // closed since, or finished: the entry's close is written
		}
		from := e.Hand.From.UTC().Format(time.RFC3339)
		return fmt.Sprintf("a re-attribute of entry %q to project %q from %s is half done: "+
			"its continuation %q is written, but the entry's close isn't, so both count its data from then, which errs high; "+
			"run budget entry reattribute again with --to %q --at %s to finish it%s", x, e.Project, from, e.ID, e.Project, from, also)
	}
	return ""
}

// closedFor is whether entry x in l is closed by the re-attribute whose
// continuation is y: one of its closes names y.
func closedFor(l AccrualLedger, x, y string) bool {
	for i := range l.Entries {
		if e := &l.Entries[i]; e.ID == x {
			return slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return c.transfers() && c.Hand.Entry == y })
		}
	}
	return false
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
	if err := validateNewNote(r.Note); err != nil {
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
// after the other: its continuation first, with the re-attribute under way
// (handOpen, AccrualReattributing), then its entry's close, which ends it
// (handFinish). A crash between them leaves both open, which counts the
// data twice, from At, and errs high, never low. Every other change of the
// entry is refused meanwhile (underWay), and a plan of the same request
// again finishes it, whatever became of the entry since: its close is at
// the latest of At, its settled accrual and its latest close (ClosesAt), or,
// where another change closed it, there is nothing to close. A close is one
// save, which writes it under way too (AccrualClosing), so it writes
// meta.json first, as a re-attribute's first save does, and two changes by
// hand of one entry run at once are serialized.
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
	closeID := handCloseID(req, x.ID, at)
	rep.EntryID, rep.CloseID = x.ID, closeID
	was := *x
	was.Closes = slices.DeleteFunc(slices.Clone(x.Closes), func(c AccrualClose) bool { return c.ID == closeID })
	rep.Closed = len(was.Closes) < len(x.Closes)
	rep.Bytes, rep.Objects, _ = was.openSize()
	for _, c := range x.Closes {
		if c.ID == closeID && c.At.After(at) {
			rep.ClosesAt = c.At // a re-attribute finished at the entry's settled point, or its latest close
		}
	}

	yID, mark := "", -1
	if req.Op == HandReattribute {
		yID = continuationID(x.ID, req.To, at)
		rep.ContinuationID = yID
		mark = slices.IndexFunc(out.Reattributing, func(r AccrualReattributing) bool { return r.Entry == x.ID && r.Continuation == yID })
	}
	opened := req.Op == HandReattribute && slices.ContainsFunc(out.Entries, func(e AccrualEntry) bool { return e.ID == yID })
	rep.Opened = opened || req.Op == HandReattribute && out.Digests[req.To].dropped(yID)
	// A re-attribute whose first save was made finishes whatever became of
	// its entry since: a later month's settlement, or a close, may have taken
	// it past At, and checking At against it now would refuse the only
	// command that ends the double count (#2058 review, M2). So does a close
	// whose save wrote it under way, and not its close: every other change
	// of the entry is refused, naming it (round 3).
	reFinishing := rep.Opened || mark >= 0
	closing := req.Op == HandClose && slices.ContainsFunc(out.Closing, func(c AccrualClosing) bool { return c.Entry == x.ID && c.Close == closeID })
	finishing := reFinishing || closing
	if !rep.Closed {
		if why := underWay(out, x.ID, yID, closeID, reFinishing); why != "" {
			return AccrualLedger{}, HandReport{}, false, refuseHand("%s", why)
		}
		// The continuation as the ledger holds it: one settled into its
		// project's digest is closed, by a close that isn't known.
		yOpen, yByHand, how := false, true, fmt.Sprintf(" and settled into project %q's digest", req.To)
		if j := slices.IndexFunc(out.Entries, func(e AccrualEntry) bool { return e.ID == yID }); req.Op == HandReattribute && j >= 0 {
			y := &out.Entries[j]
			_, _, yOpen = y.openSize()
			yByHand = slices.ContainsFunc(y.Closes, func(c AccrualClose) bool { return c.Reason == CloseHand && c.Hand.Op == HandClose })
			how = " by hand"
		}
		if rep.Opened && !yOpen && yByHand {
			// Closed by hand, say, as a second continuation is, while its
			// data may still be listed: closing the entry too would leave it
			// counted by neither project. One a listing or a delete closed,
			// its data gone, or a re-attribute of its own, is finished below
			// (#2058 review, round 2).
			what := fmt.Sprintf("the continuation %q of entry %q, its re-attribute to project %q from %s, is closed", yID, x.ID, req.To, at.Format(time.RFC3339))
			if _, closed := was.ClosedAt(); closed {
				return AccrualLedger{}, HandReport{}, false, refuseHand("%s, and so is the entry: there is nothing to finish", what)
			}
			return AccrualLedger{}, HandReport{}, false, refuseHand("%s%s, so the re-attribute isn't finished: closing the entry too would "+
				"leave its data counted by neither project, which errs low. If its data is gone, close the entry by hand (budget entry close): "+
				"that books the rest of its minimum again, where the continuation's close booked it, which errs high", what, how)
		}
		if !finishing {
			if err := handTimeFits(&was, req, at); err != nil {
				return AccrualLedger{}, HandReport{}, false, err
			}
		}
	}
	switch {
	case req.Op == HandReattribute && rep.Closed && !rep.Opened:
		return AccrualLedger{}, HandReport{}, false, fmt.Errorf("budget entry: entry %q is closed by its re-attribute, but its continuation %q isn't in the ledger", x.ID, yID)
	case phase == handFinish && req.Op == HandReattribute && !rep.Opened:
		return AccrualLedger{}, HandReport{}, false, fmt.Errorf("budget entry: the continuation %q of entry %q isn't in the ledger, so its close isn't written", yID, x.ID)
	}

	changed := false
	if req.Op == HandReattribute && !rep.Opened && phase != handFinish {
		out.Entries = append(out.Entries, continuation(was, ledgerEntriesByID(&out), req, yID, at, now))
		x = &out.Entries[i] // the append may have moved it
		if phase == handOpen && mark < 0 {
			// Under way until the second save closes the entry (M1).
			out.Reattributing = append(slices.Clone(out.Reattributing),
				AccrualReattributing{Entry: x.ID, Project: x.Project, To: req.To, From: at, Continuation: yID})
			slices.SortFunc(out.Reattributing, compareReattributing)
		}
		changed = true
	}
	if !rep.Closed && phase != handOpen {
		if end, closed := was.ClosedAt(); closed {
			// Another change closed it, its continuation written (handTarget
			// lets it through only then): there is nothing to close.
			rep.ClosedOtherwise = true
			if end.After(at) {
				rep.ClosesAt = end
			}
		} else {
			end := at
			if finishing {
				end = latest(end, was.accrueFrom())
				for _, c := range was.Closes {
					end = latest(end, c.At)
				}
			}
			x.Closes = append(x.Closes, AccrualClose{
				ID: closeID, At: end, Whole: true, Reason: CloseHand,
				Hand: AccrualHand{Op: req.Op, At: now.UTC(), Note: req.Note, Entry: yID},
			})
			x.dropRepricingsPastClose() // a re-pricing at or after it prices nothing of x; a continuation keeps it
			if end.After(at) {
				rep.ClosesAt = end
			}
			if req.Op == HandClose && !closing {
				// Under way, in meta.json, which an S3 store writes before
				// the entry's shard, until a later save finds it closed
				// (#2058 review, round 2).
				out.Closing = append(slices.Clone(out.Closing), AccrualClosing{Entry: x.ID, Project: x.Project, At: at, Close: closeID})
				slices.SortFunc(out.Closing, compareClosing)
			}
			changed = true
		}
	}
	if phase != handOpen && mark >= 0 {
		out.Reattributing = slices.Delete(slices.Clone(out.Reattributing), mark, mark+1)
		changed = true
	}
	if changed {
		// A change by hand drops each close under way whose entry was closed,
		// or gone, before it: its close was written. Its own stays, as its
		// entry's shard may be written after meta.json; a settle keeps every
		// one (round 3).
		out.Closing = doneClosing(l, out.Closing)
	}
	if req.Op == HandClose {
		// Its own close's, wherever it is (round 3), and not another's at
		// the same instant, a listing's partial close, say (round 4).
		rep.EarlyDeletion = x.earlyDeletionBy(closeID)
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
		if open || slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return c.ID == handCloseID(req, e.ID, at) }) {
			return true
		}
		// A re-attribute whose continuation is written is finished whatever
		// closed its entry since (#2058 review, M2).
		yID := continuationID(e.ID, req.To, at)
		return req.Op == HandReattribute && slices.ContainsFunc(l.Entries, func(y AccrualEntry) bool { return y.ID == yID })
	}
	closedWhy := func(e *AccrualEntry) string {
		for _, c := range e.Closes {
			if req.Op != HandReattribute || !c.transfers() || !c.At.Equal(at) {
				continue
			}
			for _, y := range l.Entries {
				if y.ID == c.Hand.Entry {
					return fmt.Sprintf("entry %q was re-attributed from %s to project %q already, not %q", e.ID, at.Format(time.RFC3339), y.Project, req.To)
				}
			}
		}
		return notOpen(e)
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
			return 0, refuseHand("%s", closedWhy(e))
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
			each = append(each, fmt.Sprintf("%q (%d bytes in %d objects, recorded %s)", e.ID, bytes, objects, e.recordedAt().UTC().Format(time.RFC3339)))
		}
		return 0, refuseHand("%d open entries of project %q match %s: %s; name one with --entry ID", len(open), req.Project, sel, strings.Join(each, ", "))
	case len(matched) > 0:
		var why []string
		for _, i := range matched {
			why = append(why, closedWhy(&l.Entries[i]))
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
	case at.Before(e.recordedAt()) && req.Op == HandReattribute:
		// #3088 review, round 5: an entry dated before its record, as one
		// budget reconcile opens at its snapshot is, is no exception.
		return refuseHand("--at %s is before entry %q was recorded (%s): its storage before then stays with project %q, which it was "+
			"recorded under, as every entry's does; re-attribute it from then or later", at.Format(time.RFC3339), e.ID,
			e.recordedAt().UTC().Format(time.RFC3339), e.Project)
	case at.Before(e.recordedAt()): // #2199: a resume's, its record
		return refuseHand("--at %s is before entry %q was recorded (%s)", at.Format(time.RFC3339), e.ID, e.recordedAt().UTC().Format(time.RFC3339))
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
// with id: x's Start and minimum, and the record of x's resume (Resumed,
// #2199), so its minimum still counts from the upload's record; its upload,
// location, class, region and cohort; what it stores at at, on x's basis
// (stored bytes where x was measured, raw bytes where x was priced on them,
// so it is priced, and reconciled, as x was), with the small objects that
// bill it as x bills it (openSmall, #2608); the rate in force at at, and
// x's re-pricings after it; accruing from at, and booking no requests,
// which x booked; and whether a listing opened x (ContinuesListed, #3088
// review, round 7), read from x and byID, the ledger's entries by id, as a
// deletion reads it (listedIn, round 8), so a continuation of one a release
// before v0.57.0 wrote, which records nothing of it, records it again.
func continuation(x AccrualEntry, byID map[string]*AccrualEntry, req HandRequest, id string, at, now time.Time) AccrualEntry {
	bytes, objects, _ := x.openSize()
	y := AccrualEntry{
		ID: id, Project: req.To, UploadID: x.UploadID, Location: x.Location,
		Class: x.Class, RecordedClass: x.RecordedClass, Region: x.Region,
		Objects: objects, Rate: *x.rateAt(at), MinDays: x.MinDays,
		Start: x.Start, AccrueFrom: at, Origin: AccrualByHand,
		Hand: AccrualHand{Op: HandReattribute, At: now.UTC(), Note: req.Note, Entry: x.ID, From: at, ContinuesListed: x.listedIn(byID)},
	}
	y.Rate.Discounts = slices.Clone(y.Rate.Discounts)
	if x.measured() {
		y.StoredBytes = bytes
	} else {
		y.RawBytes = bytes
	}
	if r := x.Resumed; r != nil {
		// #2199: its minimum counts from x's record, at or before at
		// (handTimeFits), and it stores at at what it stores from then.
		y.Resumed = &AccrualResumed{At: r.At, StoredBytes: y.PricedBytes(), Objects: objects}
	}
	if x.Chunks != nil {
		c := *x.Chunks
		y.Chunks = &c
	}
	y.Small = x.openSmall()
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
		t.Over = limitSet(t.Budget) && overLimit(t.After.NetCost, t.Budget) // as the gate judges it (#3066)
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
