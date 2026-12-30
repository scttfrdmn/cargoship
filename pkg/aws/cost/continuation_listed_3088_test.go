package cost

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3088's review, round 7: a re-attribute's continuation of an entry a
// listing opened was of origin by_hand, so its document stayed format 2,
// or 1. An S3 store keeps it in its own project's shard, apart from the
// entry it continues, and that entry is dropped once it is settled, so
// v0.54.0 to v0.56.0 read the continuation, and closed it on a deletion
// dated before the listing, which errs low. The continuation records that
// the entry it continues was opened by a listing (AccrualHand's
// continues_listed), which makes its document format 3; and that is what a
// deletion's openedSince reads once settlement has dropped the entry.

// continuesListed reports whether e's change by hand records, as its
// document holds it, that the entry it continues was opened by a listing.
func continuesListed(t *testing.T, e AccrualEntry) bool {
	t.Helper()
	data, err := json.Marshal(e.Hand)
	require.NoError(t, err)
	var h map[string]any
	require.NoError(t, json.Unmarshal(data, &h))
	v, _ := h["continues_listed"].(bool)
	return v
}

// listedSource is an entry a listing opened: its ledger, its id, and a time
// at or after its record, from which it can be re-attributed.
type listedSource struct {
	l    AccrualLedger
	id   string
	from time.Time
}

// listedSources is each entry a reconcile or a balance opens: dated before
// its snapshot (openedBeforeTheSnapshot), at it, or at a balance's record,
// with and without the balance's first store.
func listedSources(t *testing.T) map[string]func(t *testing.T) listedSource {
	t.Helper()
	out := map[string]func(t *testing.T) listedSource{
		"a move --moved-at dates at its snapshot": func(t *testing.T) listedSource {
			a, listings := replicatedA()
			l, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
				MovedAt: map[string]time.Time{"up-a": reconcileAt}}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			require.Nil(t, entryByID(t, l, rep.Changes[1].EntryID).Resumed, "opened at its snapshot, or the case tests nothing")
			return listedSource{l, rep.Changes[1].EntryID, reconcileAt}
		},
	}
	for name, open := range openedBeforeTheSnapshot(t) {
		out[name] = func(t *testing.T) listedSource {
			o := open(t)
			return listedSource{o.out, o.id, o.snap}
		}
	}
	for name, first := range map[string]bool{"a balance's, from its first store": true, "a balance's, at its record": false} {
		out[name] = func(t *testing.T) listedSource {
			primary, w := primaryOf()
			at := recordedAt.AddDate(0, 0, 10)
			r, _ := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
			if first {
				r.StoredFrom = at.Add(-2 * time.Hour)
			}
			l, rep := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)
			require.NotNil(t, rep.Opened, "%+v", rep)
			e := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})
			require.Equal(t, first, e.Resumed != nil, "or the case tests nothing")
			return listedSource{l, e.ID, at}
		}
	}
	return out
}

// TestReattribute_AContinuationOfAListedEntryIsFormat3: the continuation
// of each entry a listing opened records it (continues_listed), as does a
// continuation of that one (p to q to r), and each is format 3 alone in its
// document, which no release before v0.57.0 reads; so is one of an entry
// opened at its snapshot, which carries no record of a resume, so its
// marker alone makes it 3. A continuation of an upload's own entry records
// nothing of the kind, and stays format 2.
func TestReattribute_AContinuationOfAListedEntryIsFormat3(t *testing.T) {
	for name, open := range listedSources(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			once, q := reattributeAt(t, s.l, s.id, "q", s.from.Add(24*time.Hour))
			_, r := reattributeAt(t, once, q.ID, "r", s.from.Add(48*time.Hour))
			for _, c := range []struct {
				name string
				e    AccrualEntry
			}{{"q, p's continuation", q}, {"r, q's", r}} {
				assert.True(t, continuesListed(t, c.e), "%s records that a listing opened what it continues", c.name)
				assert.Equal(t, 3, c.e.format(), c.name)
				assert.Equal(t, 3, docFormat(accrualDoc{Entries: []AccrualEntry{c.e}}), "%s, alone in its document", c.name)
			}
		})
	}
	t.Run("an upload's own entry", func(t *testing.T) {
		x := locatedEntry("x", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
		x.Resumed = &AccrualResumed{At: recordedAt.Add(time.Hour), StoredBytes: x.PricedBytes(), Objects: x.Objects}
		l := AccrualLedger{Entries: []AccrualEntry{x}}
		require.NoError(t, l.Validate())
		_, q := reattributeAt(t, l, "x", "q", day(2027, 2, 1))
		assert.False(t, continuesListed(t, q))
		assert.Equal(t, 2, q.format(), "its record of x's resume, as before")
		assert.Equal(t, 2, docFormat(accrualDoc{Entries: []AccrualEntry{q}}))
	})
}

// withMarker is e as a document that says continues_listed on its change by
// hand would read, or, for close >= 0, on that close's.
func withMarker(t *testing.T, e AccrualEntry, close int) AccrualEntry {
	t.Helper()
	data, err := json.Marshal(e)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	at := doc
	if close >= 0 {
		at = doc["closes"].([]any)[close].(map[string]any)
	}
	h, _ := at["hand"].(map[string]any)
	if h == nil {
		h = map[string]any{}
		at["hand"] = h
	}
	h["continues_listed"] = true
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	var out AccrualEntry
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

// TestAccrualLedger_OnlyAContinuationContinuesAListedEntry: the marker is a
// continuation's. The ledger refuses it on an attribution, on a
// re-attribute's close, and on an upload's entry, and keeps it on a
// continuation, whatever it continues: the entry may be settled away, so
// what it continues can't be checked.
func TestAccrualLedger_OnlyAContinuationContinuesAListedEntry(t *testing.T) {
	attributed := openedBeforeTheSnapshot(t)["an --attribute entry"](t)
	x := locatedEntry("x", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	once, q := reattributeAt(t, AccrualLedger{Entries: []AccrualEntry{x}}, "x", "q", day(2027, 2, 1))
	for _, c := range []struct {
		name, id, refused string
		l                 AccrualLedger
		close             int
	}{
		{"an attribution", attributed.id, "an attribution says it continues", attributed.out, -1},
		{"a re-attribute's close", "x", "a close says it continues", once, 0},
		{"an upload's entry", "x", "says it was opened by hand", AccrualLedger{Entries: []AccrualEntry{x}}, -1},
		{"a continuation of an upload's entry", q.ID, "", once, -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := c.l
			l.Entries = append([]AccrualEntry(nil), l.Entries...)
			for i := range l.Entries {
				if l.Entries[i].ID == c.id {
					l.Entries[i] = withMarker(t, l.Entries[i], c.close)
				}
			}
			err := l.Validate()
			if c.refused == "" {
				assert.NoError(t, err)
				return
			}
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), c.refused)
			}
		})
	}
}

// #3088's review, round 8: a continuation a release before v0.57.0 wrote
// records nothing of the entry it continues. Read by its marker alone, a
// deletion dated before the listing that opened that entry closed it while
// the entry was still in the ledger, and a re-attribute of it wrote the next
// continuation unmarked, at format 2, for good. Where the entry it continues
// is in the ledger, it is listed as that entry is (listedIn).

// unmarkedIn is l with entry id's record of what it continues dropped, as a
// release before v0.57.0 wrote it.
func unmarkedIn(t *testing.T, l AccrualLedger, id string) AccrualLedger {
	t.Helper()
	l.Entries = append([]AccrualEntry(nil), l.Entries...)
	for i := range l.Entries {
		if l.Entries[i].ID == id {
			require.True(t, continuesListed(t, l.Entries[i]), "or the case tests nothing")
			l.Entries[i].Hand.ContinuesListed = false
		}
	}
	require.NoError(t, l.Validate())
	return l
}

// TestPlanDeletion_AnUnmarkedContinuationOfAListedEntryIsMeasured: the
// reviewer's scenario. v0.56.0 re-attributes an entry a reconcile opened, p
// to q, with no marker; p is still in the ledger, unsettled, when a deletion
// dated the day before p's snapshot arrives. q is left, as p is, and keeps
// its storage.
func TestPlanDeletion_AnUnmarkedContinuationOfAListedEntryIsMeasured(t *testing.T) {
	for name, open := range listedSources(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			if entryByID(t, s.l, s.id).Origin == AccrualRebalanced {
				t.Skip("a balance's chunks need a deletion that names them; TestReattribute_AnUnmarkedContinuationsContinuationIsMarked covers its marker")
			}
			once, q := reattributeAt(t, s.l, s.id, "q", s.from.Add(24*time.Hour))
			old := unmarkedIn(t, once, q.ID)
			from := q.accrueFrom()
			month := q.Cost(from, from.AddDate(0, 1, 0)).Storage
			require.Positive(t, month.ListCost, "or the case tests nothing")
			deleted, rep, err := planDeletion(old, deletionOfAll(q), s.from.AddDate(0, 0, -1))
			require.NoError(t, err)
			if assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep), "a listing after the deletion measured it") {
				assert.Contains(t, rep.Skipped[0].Reason, "it continues an entry")
			}
			x := entryByID(t, deleted, q.ID)
			assert.Empty(t, x.Closes, "the data the listing saw stored is left")
			got := x.Cost(from, from.AddDate(0, 1, 0)).Storage
			assertAmount(t, month.ListCost, month.NetCost, got, "its storage")
		})
	}
}

// TestReattribute_AnUnmarkedContinuationsContinuationIsMarked: q, written
// with no marker, re-attributed to r: r records that a listing opened what
// it continues, from p in the ledger, and is format 3, so a marker lost in
// an older write is restored. Once settlement has dropped p and q, a
// deletion dated the day before p's snapshot leaves r.
func TestReattribute_AnUnmarkedContinuationsContinuationIsMarked(t *testing.T) {
	for name, open := range listedSources(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			once, q := reattributeAt(t, s.l, s.id, "q", s.from.Add(24*time.Hour))
			twice, r := reattributeAt(t, unmarkedIn(t, once, q.ID), q.ID, "r", s.from.Add(48*time.Hour))
			assert.True(t, continuesListed(t, r), "it records that a listing opened what it continues")
			assert.Equal(t, 3, docFormat(accrualDoc{Entries: []AccrualEntry{r}}), "alone in its document")
			if entryByID(t, s.l, s.id).Origin == AccrualRebalanced {
				return // a balance's chunks need a deletion that names them
			}
			deleted, rep, err := planDeletion(without(twice, s.id, q.ID), deletionOfAll(r), s.from.AddDate(0, 0, -1))
			require.NoError(t, err)
			assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep), "p and q settled away")
			assert.Empty(t, entryByID(t, deleted, r.ID).Closes)
		})
	}
}
