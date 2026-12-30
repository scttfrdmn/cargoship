package cost

// The projected window total (#1475, #1444 §3.2): what a budget's window
// comes to if an upload goes ahead and nothing more is deleted. For a window
// [S, E) at t, in list and net (budgets are enforced on net):
//
//	projected = accrued[S, t)              the digest, entries, requests and early deletions
//	          + existing[t, E)             every entry open at t, at its own stored rate
//	          + new[t, E) + new one-time   the upload being gated, and its requests
//
// Each projection term has a sub-term, "of which committed": the part a
// delete at t can't avoid, through the minimum storage duration's end or E,
// whichever is first. A minimum that runs past E isn't in the window. A
// delete at t books all the rest of the minimum at t, as S3 bills early
// deletion, past E too, so deleting data still in its minimum never takes
// the window below its committed part, and can take it above its projection.
//
// A lifetime window has no end, so it projects to a horizon (P3): each
// entry open at t, and the new upload, a month past t or to its minimum's
// end, whichever is later. The month is one of storage as S3 bills it
// (monthAfter), so a new upload's projection in a lifetime window is what
// the gate charged before windows: a month of storage and its requests.
// Existing data is kept to its minimum's end as the upload is (#1987 review
// I1): kept only a month, an upload's 180 days of DEEP_ARCHIVE were counted
// on the day it was gated and a month of them from the next day on, so
// daily uploads under a $1 budget committed $2.05 by the fourth day.
//
// The budget gate refuses an upload on it (Manager.CheckWindowBudgets).

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// ErrOutsideWindow is ProjectWindow's error for a time its window doesn't
// hold: a fixed window that hasn't started or has ended.
var ErrOutsideWindow = errors.New("outside the budget window")

// NewUpload is the upload a projection gates.
type NewUpload struct {
	// Class is the storage class it is priced in: the dearest one it can land
	// in (#1443). It must be one CargoShip models (pricingfallback.Classes).
	Class config.StorageClass
	// Bytes is the size its storage is priced on: its raw bytes, with the
	// caller's allowance for the archive's own overhead (the tar headers and
	// padding), since what S3 will store isn't known before the upload. 0 is
	// an upload of empty objects (a direct upload of empty files, an empty
	// sync): no bytes, but its objects' charges, as an entry of 0 bytes
	// accrues them (a class's minimum billable object size, an archive
	// class's overhead an object). It must not be negative.
	Bytes int64
	// Objects is how many data objects it is stored as (the gate's
	// gateObjects, #1294); 0 is not known, and it is priced as
	// AssumedObjects of its size, as an entry is.
	Objects int64
	// Small is, of its Objects, those under 128 KB, when the gate knows each
	// object's size (#2198); nil when it doesn't.
	Small *pricingfallback.SmallObjects
	// Rate is its class's prices, as an entry's (AccrualEntry.Rate).
	Rate AccrualRate
	// OneTime is its requests.
	OneTime pricelist.Amount
	// StoredSince is, for what a resumed upload's interrupted runs stored,
	// which no record counts yet, when its first run started (#2199): zero
	// for data the operation is yet to store. Its storage is projected from
	// then, or the window's start when that is later, as the resume's record
	// books it (AccrualEntry.Resumed), and its minimum storage duration and
	// requests from the projection's time. It must be before the
	// projection's time to count; one that isn't projects as data yet to
	// store.
	StoredSince time.Time
}

// Projection is a budget window's projected total at At, by term, each in
// list and net (#1475).
type Projection struct {
	// Window is the window projected.
	Window Window
	// At is when it was projected, in UTC: where accrual ends and the
	// projection starts.
	At time.Time
	// End is where existing data is projected to: the window's End, or, for
	// a lifetime window, a month of storage past At (monthAfter), and each
	// entry still in its minimum storage duration there to the minimum's end
	// (ExistingEnd).
	End time.Time
	// ExistingEnd is the latest existing data is projected to: End, or, for
	// a lifetime window, the latest minimum storage duration's end past it
	// of the entries in the projection's scope.
	ExistingEnd time.Time
	// NewEnd is where the new upload is projected to: End, or, for a
	// lifetime window, End or its minimum storage duration's end, whichever
	// is later (the latest of them, for more than one upload).
	NewEnd time.Time
	// Accrued is what the window accrued in [Start, At): the digest's days,
	// the entries' storage, requests and early deletions. A lifetime window
	// accrues from the first accrual.
	Accrued pricelist.Amount
	// Existing is what the ledger accrues in [At, End), with the data open
	// at At kept to End: storage, at each entry's own stored rate, and any
	// requests and early deletion booked then. In a lifetime window, an
	// entry's storage runs on to its minimum's end where that is past End.
	Existing pricelist.Amount
	// ExistingCommitted is the part of Existing's storage a delete at At
	// can't avoid: each open entry's to its minimum's end or End, whichever
	// is first (in a lifetime window, to its minimum's end). In a fixed or
	// calendar window, a delete at At books more, the rest of the minimum
	// past End too, as S3 bills early deletion.
	ExistingCommitted pricelist.Amount
	// New is the new upload's storage in [At, NewEnd), and, for what a
	// resume's interrupted runs stored, which no record counts yet
	// (NewUpload.StoredSince, #2199), from then, or the window's Start when
	// that is later.
	New pricelist.Amount
	// NewCommitted is the part of New a delete can't avoid: to its
	// minimum's end or NewEnd, whichever is first.
	NewCommitted pricelist.Amount
	// NewOneTime is the new upload's requests.
	NewOneTime pricelist.Amount
	// Reserved is what the uploads other gates let through and their
	// records don't count yet are projected at, storage and requests, each
	// at its dearest class in the window (#2880): the budget gate's live
	// reservations in the projection's scope. Zero but for the gate's
	// projection.
	Reserved pricelist.Amount
	// ReservedUploads is how many uploads Reserved is of.
	ReservedUploads int
	// ReservedHigh is how many of them are counted high: a reservation of
	// a storage class this build doesn't price, or without its prices.
	ReservedHigh int
	// ReservedLeft is, of them, those whose runs left them, or stopped
	// renewing them (GateReservation.Stopped, round 15): each stored data
	// that no record counts yet (#2880 review).
	ReservedLeft []GateReservation
	// ReservedBeyond is, of them, those dated past what a gate writes
	// (GateReservation.DatedBeyond, #3002), which the refusal names.
	ReservedBeyond []GateReservation
}

// GateReservation is a reservation the budget gate counts (#2880): one an
// upload in flight holds, or, once Left is set, one whose run ended having
// stored data that no record counts (#2880 review): it was stopped, it
// failed, or its record did. A left one lasts until a resume of its upload,
// or the next run of its series, replaces it, `budget release` removes it,
// or it expires. So does one whose run stopped renewing it with such data
// stored (Stopped, round 15), until Keep.
type GateReservation struct {
	// UploadID is the upload's, "" when its run didn't name it, and ID
	// the reservation's own.
	UploadID string `json:"upload_id,omitempty"`
	ID       string `json:"id,omitempty"`
	// Project is the project it was checked against ("" for none), and
	// Host the host whose gate made it.
	Project string `json:"project,omitempty"`
	Host    string `json:"host,omitempty"`
	// Made is when its gate made it, Left when its run left it (zero
	// while its run holds it), and Expires when it expires unless renewed.
	Made    time.Time `json:"made,omitzero"`
	Left    time.Time `json:"left,omitzero"`
	Expires time.Time `json:"expires,omitzero"`
	// Keep is how long it is kept, and counted, past Expires, for data its
	// run stored that no record counts, should the run stop renewing it
	// (#2880 review, round 15): LeftReservationTTL after its last write.
	// Zero for one that holds no such data.
	Keep time.Time `json:"keep,omitzero"`
	// Stopped is set when its run holds it, not having left it, but
	// stopped renewing it: it expired, and is kept, and counted, until
	// Keep, as a left one is. Its run died, or can't reach the budget
	// store; a resume of its upload replaces it, and `budget release`
	// removes it.
	Stopped bool `json:"stopped,omitempty"`
	// Series is set when it is one of a series of runs, a ghostship
	// writer's cycles of one watch path (#2880 review): one a failed cycle
	// left holds for objects still in S3, which the writer's later cycles
	// keep counted.
	Series bool `json:"series,omitempty"`
	// Completed is when its run completed with no record counting it (its
	// record failed), zero for none; Location is where its upload is
	// stored, "" when its run didn't say (#2880 review, round 3).
	Completed time.Time `json:"completed,omitzero"`
	Location  string    `json:"location,omitempty"`
	// NoResume is set when its upload can't be resumed: its source is gone,
	// or a check refused its version, when Refused is set too (#2880
	// review, round 4).
	NoResume bool `json:"no_resume,omitempty"`
	Refused  bool `json:"refused,omitempty"`
	// StateRemoved is set, with NoResume, when its run failed and its
	// failure's cleanup removed the upload's local resume state (#2880
	// review, round 6).
	StateRemoved bool `json:"state_removed,omitempty"`
	// Unconfirmed is set when, as far as is known, all its run stored is
	// writes S3 may hold but never confirmed as a stored chunk or file, as
	// a run stopped during its first chunk sends (#3018): its ways on say
	// it may have stored data, not that it did.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// VolumeGB is what a volume quota counts it at, in GB (#2947): its
	// upload's size, or, for one a gate before v0.57.0 made, which holds
	// none, the bytes its loads were priced on.
	VolumeGB float64 `json:"volume_gb,omitempty"`
	// Unreadable says why it can't be counted at all, "" for one that can:
	// while it is counted, every gate refuses (Manager.GateReservations).
	Unreadable string `json:"unreadable,omitempty"`
	// SharedID is set, with Unreadable, when its id is that of another
	// reservation the gate counts (#2988 review, round 2): a release of
	// that id removes both, and a run that holds it replaces both at its
	// next renewal.
	SharedID bool `json:"shared_id,omitempty"`
	// DatedBeyond is set when it is dated past what a gate writes, from the
	// store's time it was read at (#3002): the latest a gate dates one like
	// it, which its expiry, or its Keep, is past. It is damaged, or was
	// written by hand, or by a writer whose clock is ahead, and is counted
	// as read, until it is released (DatedBeyondText). Zero for one that
	// isn't, and for one that can't be counted.
	DatedBeyond time.Time `json:"dated_beyond,omitzero"`
	// SharedUpload is set when a release by its upload's id would remove
	// another reservation of that upload too (#3018 review, round 5): at
	// another location, or with none, whose data its own checks don't look
	// at. Its ways on give its own id (ReleaseCommand).
	SharedUpload bool `json:"shared_upload,omitempty"`
}

// CountedUntil is when the budget gate stops counting r, should it not be
// written again: when it expires, or, while it is kept for the stored data
// it holds, when it no longer is (Keep, #2880 review, round 15), whichever
// is later.
func (r GateReservation) CountedUntil() time.Time { return latest(r.Expires, r.Keep) }

// gateReservationOf is r as GateReservation shows it.
func gateReservationOf(r budgetReservation) GateReservation {
	return GateReservation{UploadID: r.UploadID, ID: r.ID, Project: r.Project, Host: r.Host, Made: r.Made, Left: r.Left,
		Expires: r.Expires, Keep: r.Keep, Stopped: r.stopped, Series: r.Series != "", Completed: r.Completed, Location: r.Location,
		NoResume: r.NoResume || r.StateRemoved, Refused: r.Refused, StateRemoved: r.StateRemoved, Unconfirmed: r.Unconfirmed,
		VolumeGB: r.volumeGB(), DatedBeyond: r.beyond, SharedUpload: r.sharedUpload}
}

// Total is the projected window total: Accrued, Existing, Reserved, New and
// NewOneTime. The committed sub-terms are in Existing and New already.
func (p Projection) Total() pricelist.Amount {
	return p.WithoutUpload().Plus(p.Reserved).Plus(p.New).Plus(p.NewOneTime)
}

// WithoutUpload is what the window comes to with no upload: Accrued and
// Existing. When it alone is over a budget, every upload is refused,
// however small, until data past its minimum storage duration is deleted,
// the budget raised, or the window ends.
func (p Projection) WithoutUpload() pricelist.Amount {
	return p.Accrued.Plus(p.Existing)
}

// ProjectWindow is w's projected total at at if the uploads go ahead at at,
// for project, or for every project when global (the global ceiling); with
// none, what the window comes to without one. It refuses:
//   - a zero at;
//   - a window that isn't known, has no type, is lifetime but has a bound,
//     or isn't lifetime but lacks one, or is empty;
//   - an at w doesn't hold, [Start, End): ErrOutsideWindow;
//   - an upload in a class CargoShip doesn't model, at a rate that isn't a
//     price or prices part of its storage at $0 (AccrualEntry.Validate's
//     rules), with requests that aren't a cost, or of a negative size or
//     object count.
//
// Each upload is priced as the entry its record makes accrues
// (AccrualEntry.Cost), so what is projected for it is what the ledger then
// accrues for it.
//
// A digest settled past at, by a clock ahead, puts at's day in both Accrued
// and Existing: that errs high.
func (l AccrualLedger) ProjectWindow(w Window, project string, global bool, at time.Time, uploads ...NewUpload) (Projection, error) {
	at = at.UTC()
	end, err := projectionEnd(w, at)
	if err != nil {
		return Projection{}, fmt.Errorf("budget projection: %w", err)
	}
	p := Projection{Window: w, At: at, End: end, ExistingEnd: end, NewEnd: end}
	for _, u := range uploads {
		n, err := u.projected(w, at, end)
		if err != nil {
			return Projection{}, fmt.Errorf("budget projection: the upload: %w", err)
		}
		p.NewEnd = latest(p.NewEnd, n.end)
		p.New, p.NewOneTime = p.New.Plus(n.cost.Storage), p.NewOneTime.Plus(n.cost.Requests)
		p.NewCommitted = p.NewCommitted.Plus(n.committed)
	}
	cost := func(from, to time.Time) AccrualCost {
		if global {
			return l.TotalCost(from, to)
		}
		return l.ProjectCost(project, from, to)
	}
	p.Accrued = cost(w.Start, at).Total()
	p.Existing = cost(at, end).Total()
	for _, i := range l.live() {
		e := &l.Entries[i]
		if !global && e.Project != project {
			continue
		}
		to := end
		closedAt, closed := e.ClosedAt()
		if m := e.minimumEnd(); w.End.IsZero() && m.After(end) && (!closed || closedAt.After(end)) {
			// I1: kept to its minimum's end, as the upload is. Data deleted
			// already booked the rest of it then.
			to = m
			p.ExistingEnd = latest(p.ExistingEnd, m)
			p.Existing = p.Existing.Plus(e.Cost(end, m).Storage)
		}
		p.ExistingCommitted = p.ExistingCommitted.Plus(e.committed(at, to))
	}
	return p, nil
}

// projectedUpload is a new upload's part of a projection.
type projectedUpload struct {
	// end is where it is projected to.
	end time.Time
	// cost is its storage and requests to end; committed, the storage a
	// delete can't avoid.
	cost      AccrualCost
	committed pricelist.Amount
}

// projected is u's part of a projection of w at at, whose existing data is
// projected to end: to end, or, for a lifetime window, to end or its
// minimum storage duration's end, whichever is later.
//
// #2199: an upload stored before at (StoredSince), which no record counts
// yet, is projected as the resume's record books it: stored from then, its
// minimum and requests from at. Its storage before at in w, from w's start
// or StoredSince, whichever is later, is in its cost, and its committed
// part, since a delete can't undo it.
func (u NewUpload) projected(w Window, at, end time.Time) (projectedUpload, error) {
	n, err := u.entry(at)
	if err != nil {
		return projectedUpload{}, err
	}
	if w.End.IsZero() {
		end = latest(end, n.minimumEnd())
	}
	from := at
	if since := u.StoredSince.UTC(); !since.IsZero() && since.Before(at) {
		n.Resumed = &AccrualResumed{At: at, StoredBytes: n.PricedBytes(), Objects: n.Objects}
		n.Start, n.AccrueFrom = since, since
		// A window that starts after at is projected from at, as any
		// upload is, erring high.
		if s := latest(since, w.Start.UTC()); s.Before(at) {
			from = s
		}
	}
	committed := n.committed(at, end)
	if from.Before(at) {
		committed = committed.Plus(n.Cost(from, at).Storage)
	}
	return projectedUpload{end: end, cost: n.Cost(from, end), committed: committed}, nil
}

// projectionEnd is where a projection of w at at runs to: w's End, or a
// month past at for a lifetime window; an error for a window it can't
// project, or an at w doesn't hold.
func projectionEnd(w Window, at time.Time) (time.Time, error) {
	bounds := func() string {
		return fmt.Sprintf("%s to %s", w.Start.UTC().Format(time.RFC3339), w.End.UTC().Format(time.RFC3339))
	}
	switch {
	case at.IsZero():
		return time.Time{}, errors.New("no time to project from")
	case w.Type == "":
		// #1925 review N4: it read "a  window with no end".
		return time.Time{}, errors.New("the budget window has no type")
	case w.Type == WindowUnknown:
		return time.Time{}, errors.New("the budget window isn't known")
	case w.Type == WindowLifetime:
		if !w.Start.IsZero() || !w.End.IsZero() {
			return time.Time{}, fmt.Errorf("a lifetime window has no bounds, but this one has %s", bounds())
		}
		return monthAfter(at), nil
	case w.End.IsZero():
		return time.Time{}, fmt.Errorf("a %s window with no end", w.Type)
	case w.Start.IsZero():
		return time.Time{}, fmt.Errorf("a %s window with no start", w.Type)
	case !w.End.After(w.Start):
		return time.Time{}, fmt.Errorf("the %s window %s is empty", w.Type, bounds())
	case at.Before(w.Start) || !at.Before(w.End):
		return time.Time{}, fmt.Errorf("%s is %w, %s to %s (%s)", at.Format(time.RFC3339), ErrOutsideWindow,
			w.Start.UTC().Format(time.DateOnly), w.Last().UTC().Format(time.DateOnly), w.Type)
	}
	return w.End, nil
}

// entry is u as an entry recorded at at, with its class's minimum storage
// duration, or why it can't be priced.
func (u NewUpload) entry(at time.Time) (AccrualEntry, error) {
	e := AccrualEntry{
		ID: "upload", Class: u.Class, RawBytes: u.Bytes, Objects: u.Objects, Rate: u.Rate, OneTime: u.OneTime,
		MinDays: pricingfallback.MinStorageDays(u.Class), Start: at, AccrueFrom: at, Origin: AccrualFromRecord,
		Small: u.Small,
	}
	if err := e.validate(); err != nil {
		return AccrualEntry{}, err
	}
	return e, nil
}

// committed is e's storage in [from, to) that a delete at from can't avoid:
// to its minimum storage duration's end, or to, whichever is first.
func (e *AccrualEntry) committed(from, to time.Time) pricelist.Amount {
	if m := e.minimumEnd(); m.Before(to) {
		to = m
	}
	return e.Cost(from, to).Storage
}

// monthAfter is a month of storage past t as S3 bills it (storageMonths): as
// far into the next UTC calendar month as t is into its own, rounded up to
// the nanosecond, so storageMonths(t, monthAfter(t)) is 1 to within float
// rounding (#1925 review N1: it can come out a part in 10^16 short).
// 1 March is followed by 1 April, and 31 January at noon by 28 February at
// 13:09. A calendar month (AddDate) isn't one: 31 January is followed by 3
// March, 1.10 months, and 15 June by 15 July, 0.98.
func monthAfter(t time.Time) time.Time {
	t = t.UTC()
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := start.AddDate(0, 1, 0)
	into := float64(t.Sub(start)) / float64(next.Sub(start))
	return next.Add(time.Duration(math.Ceil(into * float64(next.AddDate(0, 1, 0).Sub(next)))))
}
