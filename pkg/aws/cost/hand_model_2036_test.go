package cost

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #2036: a change by hand is recorded as one, with when it was made and why
// (AccrualHand), on a close of reason hand, or an entry of origin hand. A
// re-attribute's close books no early deletion: its continuation in the
// other project keeps the entry's Start, so its minimum, and accrues from
// the close on.

// handRan is when the tests' commands ran.
var handRan = reconcileAt

// handTime is when the tests' changes take effect: 30 days into a 90-day
// minimum of an entry recorded at recordedAt.
var handTime = recordedAt.AddDate(0, 0, 30)

// handCloseOf is a close by hand of op at at; a re-attribute's names its
// continuation.
func handCloseOf(op HandOp, at time.Time, continuation string) AccrualClose {
	return AccrualClose{ID: "h-" + string(op), At: at, Whole: true, Reason: CloseHand,
		Hand: AccrualHand{Op: op, At: handRan, Note: "counted by hand", Entry: continuation}}
}

// continuationOf is x's continuation in project from from: x's Start,
// minimum, class, location and rate, its open size, accruing from from.
func continuationOf(x AccrualEntry, project string, from time.Time) AccrualEntry {
	y := x
	y.ID, y.Project, y.Origin, y.OneTime, y.Closes, y.Repricings = "y-"+x.ID, project, AccrualByHand, pricelist.Amount{}, nil, nil
	y.AccrueFrom = from
	y.Hand = AccrualHand{Op: HandReattribute, At: handRan, Note: "counted by hand", Entry: x.ID, From: from}
	return y
}

// girEntry is "x", 10 GiB of GLACIER_IR at testLocation in project p, with
// its 90-day minimum, recorded at recordedAt.
func girEntry() AccrualEntry {
	return locatedEntry("x", "p", config.StorageClassGlacierIR, 10*gib, 0, 10)
}

// TestAccrualHand_Validate: a close by hand is a whole close of reason
// hand, with the op, the time the command ran and a note of at most 500
// printable characters; a re-attribute's names its continuation. An entry
// by hand is a continuation, naming its entry and when it took the data
// over (no earlier than its Start, and no later than it accrues from), or an
// attribution, of no raw bytes; neither books requests. Nothing else holds a
// Hand.
func TestAccrualHand_Validate(t *testing.T) {
	x := girEntry()
	closed := func(c AccrualClose) AccrualEntry {
		e := girEntry()
		e.Closes = []AccrualClose{c}
		return e
	}
	attributed := func() AccrualEntry {
		e := locatedEntry("z", "p", config.StorageClassGlacierIR, 0, 10*gib, 10)
		e.Origin, e.RawBytes = AccrualByHand, 0
		e.Start, e.AccrueFrom = handTime, handTime
		e.Hand = AccrualHand{Op: HandAttribute, At: handRan, Note: "ours"}
		return e
	}
	valid := map[string]AccrualEntry{
		"a hand close":              closed(handCloseOf(HandClose, handTime, "")),
		"a re-attribute's close":    closed(handCloseOf(HandReattribute, handTime, "y-x")),
		"a continuation":            continuationOf(x, "q", handTime),
		"a continuation settled on": func() AccrualEntry { y := continuationOf(x, "q", handTime); y.AccrueFrom = day(2027, 3, 1); return y }(),
		"an attribution":            attributed(),
		"a continuation of a cohort": func() AccrualEntry {
			c := x
			c.Origin, c.RawBytes, c.StoredBytes, c.Chunks = AccrualRebalanced, 0, 10*gib, &ChunkRange{From: 0, To: 3}
			return continuationOf(c, "q", handTime)
		}(),
		"a 500-character note": closed(func() AccrualClose {
			c := handCloseOf(HandClose, handTime, "")
			c.Hand.Note = strings.Repeat("é", 500)
			return c
		}()),
	}
	for name, e := range valid {
		t.Run("valid: "+name, func(t *testing.T) {
			assert.NoError(t, e.Validate())
		})
	}
	invalid := map[string]struct {
		e    AccrualEntry
		want string
	}{
		"a hand close that isn't whole": {closed(func() AccrualClose {
			c := handCloseOf(HandClose, handTime, "")
			c.Whole, c.StoredBytes, c.RemainingBytes = false, gib, 9*gib
			return c
		}()), "a close by hand is a whole close"},
		"a hand close with no op": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Hand.Op = ""; return c }()),
			`a close by hand of op ""`},
		"a hand close of an attribution": {closed(handCloseOf(HandAttribute, handTime, "")), `a close by hand of op "attribute"`},
		"a hand close with no time": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Hand.At = time.Time{}; return c }()),
			"says no time it was made"},
		"a hand close with no note": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Hand.Note = " "; return c }()),
			"its note is empty"},
		"a note of 501 characters": {closed(func() AccrualClose {
			c := handCloseOf(HandClose, handTime, "")
			c.Hand.Note = strings.Repeat("a", 501)
			return c
		}()), "its note is 501 characters, more than 500"},
		"a note with a newline": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Hand.Note = "a\nb"; return c }()),
			"its note holds U+000A, a control character, at character 2"},
		"a hand close naming a continuation": {closed(handCloseOf(HandClose, handTime, "y-x")), "names a continuation"},
		"a re-attribute's close naming none": {closed(handCloseOf(HandReattribute, handTime, "")), "names no continuation"},
		"a hand close with a from": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Hand.From = handTime; return c }()),
			"a close says when it took data over"},
		"a delete that says it was by hand": {closed(func() AccrualClose { c := handCloseOf(HandClose, handTime, ""); c.Reason = CloseDelete; return c }()),
			`a close of reason "delete" says it was made by hand`},
		"a continuation with no from": {func() AccrualEntry { y := continuationOf(x, "q", handTime); y.Hand.From = time.Time{}; return y }(),
			"says no time it took its entry's data over"},
		"a continuation from before its start": {func() AccrualEntry {
			y := continuationOf(x, "q", handTime)
			y.Hand.From, y.AccrueFrom = x.Start.Add(-time.Hour), x.Start.Add(-time.Hour)
			return y
		}(), "before its start"},
		"a continuation accruing from before its from": {func() AccrualEntry {
			y := continuationOf(x, "q", handTime)
			y.AccrueFrom = handTime.Add(-time.Hour)
			return y
		}(), "accrues from"},
		"a continuation naming no entry": {func() AccrualEntry { y := continuationOf(x, "q", handTime); y.Hand.Entry = ""; return y }(),
			"names no entry it continues"},
		"a continuation with requests": {func() AccrualEntry {
			y := continuationOf(x, "q", handTime)
			y.OneTime = pricelist.Amount{ListCost: 1, NetCost: 0.8, Savings: 0.2}
			return y
		}(), "books no requests"},
		"an attribution of raw bytes": {func() AccrualEntry { e := attributed(); e.RawBytes = gib; return e }(), "of 1073741824 raw bytes"},
		"an attribution with a from":  {func() AccrualEntry { e := attributed(); e.Hand.From = handTime; return e }(), "an attribution says when it took data over"},
		"an attribution naming an entry": {func() AccrualEntry { e := attributed(); e.Hand.Entry = "x"; return e }(),
			"an attribution names an entry"},
		"an entry by hand of a close's op": {func() AccrualEntry { e := attributed(); e.Hand.Op = HandClose; return e }(),
			`an entry by hand of op "close"`},
		"an entry by hand with no note": {func() AccrualEntry { e := attributed(); e.Hand.Note = ""; return e }(), "its note is empty"},
		"a reconcile entry that says it was by hand": {func() AccrualEntry { e := attributed(); e.Origin = AccrualReconciled; return e }(),
			`a reconcile entry says it was opened by hand`},
	}
	for name, tc := range invalid {
		t.Run("invalid: "+name, func(t *testing.T) {
			err := tc.e.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestTimeline_AReattributeCloseBooksNoEarlyDeletion: a close by hand books
// the rest of the minimum, as any close does, which errs high where the data
// is still stored; a re-attribute's books none, since its continuation, which
// keeps the entry's Start, books it when the data is deleted.
func TestTimeline_AReattributeCloseBooksNoEarlyDeletion(t *testing.T) {
	end := recordedAt.AddDate(1, 0, 0)
	closed := girEntry()
	closed.Closes = []AccrualClose{handCloseOf(HandClose, handTime, "")}
	want := earlyDeletion(closed, 10*gib, 10, handTime)
	require.Positive(t, want.NetCost)
	assertAmount(t, want.ListCost, want.NetCost, closed.Cost(recordedAt, end).EarlyDeletion, "a hand close books the rest of the minimum")

	moved := girEntry()
	moved.Closes = []AccrualClose{handCloseOf(HandReattribute, handTime, "y-x")}
	assert.Zero(t, moved.Cost(recordedAt, end).EarlyDeletion, "a re-attribute's close books none")
	at, isClosed := moved.ClosedAt()
	require.True(t, isClosed)
	assert.Equal(t, handTime, at)
	open := girEntry()
	assertSameCost(t, open.Cost(recordedAt, handTime), moved.Cost(recordedAt, end), "it accrues until the close, and nothing after")
}

// TestAccrualLedger_AContinuationAccruesFromWhenItTookTheDataOver: a
// continuation accrues from its From, though its digest has settled nothing:
// its entry, in the other project, holds the storage before it. With its
// entry's close, the two count what the entry would have alone, early
// deletion included once the continuation is deleted within the minimum. An
// entry of another origin accruing from after its Start still needs its
// digest to hold the stretch before, and so does a continuation accruing
// from after its From.
func TestAccrualLedger_AContinuationAccruesFromWhenItTookTheDataOver(t *testing.T) {
	end := recordedAt.AddDate(1, 0, 0)
	deleted := handTime.AddDate(0, 0, 20)
	x := girEntry()
	y := continuationOf(x, "q", handTime)
	x.Closes = []AccrualClose{handCloseOf(HandReattribute, handTime, y.ID)}
	y.Closes = []AccrualClose{{ID: "del", At: deleted, Whole: true, Reason: CloseDelete}}
	l := AccrualLedger{Entries: []AccrualEntry{x, y}}
	require.NoError(t, l.Validate())

	alone := girEntry()
	alone.Closes = []AccrualClose{{ID: "del", At: deleted, Whole: true, Reason: CloseDelete}}
	assertSameCost(t, alone.Cost(recordedAt, end), l.TotalCost(recordedAt, end), "the two count what the entry would have alone")
	assertSameCost(t, alone.Cost(recordedAt, handTime), l.ProjectCost("p", recordedAt, end), "p counts it until the re-attribute")
	assertSameCost(t, alone.Cost(handTime, end), l.ProjectCost("q", recordedAt, end), "q from then, with the early deletion")
	assert.Zero(t, l.ProjectCost("q", recordedAt, handTime).Total().NetCost, "q counts nothing before")

	other := y
	other.Origin, other.Hand = AccrualReconciled, AccrualHand{}
	err := (AccrualLedger{Entries: []AccrualEntry{other}}).Validate()
	require.Error(t, err, "a reconcile entry accruing from after its start")
	assert.Contains(t, err.Error(), `project "q"'s digest has settled only through`)

	later := continuationOf(girEntry(), "q", handTime)
	later.AccrueFrom = handTime.AddDate(0, 0, 1)
	err = (AccrualLedger{Entries: []AccrualEntry{later}}).Validate()
	require.Error(t, err, "a continuation accruing from after its from")
	assert.Contains(t, err.Error(), `project "q"'s digest has settled only through`)
}

// TestAccrualLedger_SettlesAContinuation: settling a continuation folds what
// it accrued from its From into its project's digest, not before, and the
// ledger it settles to is valid; once its entry, closed, settles away, its
// project's digest drops it, as any closed entry's.
func TestAccrualLedger_SettlesAContinuation(t *testing.T) {
	boundary := day(2027, 3, 1)
	x := girEntry()
	y := continuationOf(x, "q", handTime)
	x.Closes = []AccrualClose{handCloseOf(HandReattribute, handTime, y.ID)}
	l := AccrualLedger{Entries: []AccrualEntry{x, y}}
	settled, err := l.Settle(boundary, boundary)
	require.NoError(t, err)
	require.NoError(t, settled.Validate())
	assertSameCost(t, l.ProjectCost("q", recordedAt, boundary), settled.Digests["q"].Cost(recordedAt, boundary), "q's digest holds y from its from")
	assert.Zero(t, settled.Digests["q"].Cost(recordedAt, handTime).Total().NetCost)
	assert.True(t, settled.Digests["p"].dropped(x.ID), "x, closed, settles away")
	assert.Equal(t, boundary, entryByID(t, settled, y.ID).AccrueFrom)
	assertSameCost(t, l.TotalCost(recordedAt, boundary.AddDate(0, 6, 0)), settled.TotalCost(recordedAt, boundary.AddDate(0, 6, 0)),
		"no window bounded by midnights changes")
}

// TestMergeClose_AHandCloseReadBack: a close by hand merges with its copy
// read back from the store, whose times are another time.Time's; a copy
// with another note is another close.
func TestMergeClose_AHandCloseReadBack(t *testing.T) {
	c := handCloseOf(HandReattribute, handTime, "y-x")
	c.Hand.At = handRan.In(time.FixedZone("CET", 3600)) // read back, its zone is another *time.Location
	data, err := json.Marshal(c)
	require.NoError(t, err)
	var back AccrualClose
	require.NoError(t, json.Unmarshal(data, &back))
	got, err := mergeClose(back, c)
	require.NoError(t, err)
	assert.True(t, got.Hand.At.Equal(c.Hand.At))

	other := c
	other.Hand.Note = "another reason"
	_, err = mergeClose(back, other)
	assert.Error(t, err)
}

// TestMergeEntry_AContinuationsHand: two copies of a continuation that
// differ in what the change by hand was are refused, as copies of different
// recordings are.
func TestMergeEntry_AContinuationsHand(t *testing.T) {
	y := continuationOf(girEntry(), "q", handTime)
	same := y
	same.Hand.At = y.Hand.At.In(time.FixedZone("PST", -8*3600))
	_, err := mergeEntry(y, same)
	require.NoError(t, err, "the same change, in another zone")
	other := y
	other.Hand.Entry = "another"
	_, err = mergeEntry(y, other)
	assert.Error(t, err)
}
