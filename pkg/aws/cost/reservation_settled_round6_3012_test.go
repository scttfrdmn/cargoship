package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3044 review, round 6. Round 5 marked a hold uncounted only by a record of
// its own upload, in its project, at its location: one whose record was
// under another project, as a resume records under its state's while its
// gate checked another, or none it could read, was then neither settled
// nor marked, and its end said to resume an upload that is complete. The
// uncounted hold's location was the record's canonical key, not the
// entry's spelling, so a rooted upload's reconcile listed the wrong root.
// And RecountText took a reconcile that reports nothing to mean nothing
// was stored after the record, though a run still storing it isn't listed
// yet.

// TestBudgetHold_ARecordThatSettlesNoneOfItIsSaidApart pins, on both
// stores, that a completed upload's record that settles none of its hold,
// under another project, or none the run could read, whether the hold's
// run made it or found it, marks the hold so (RecordedApart), for its
// end's text, which isn't a resume (round 7: StaysCountedText).
func TestBudgetHold_ARecordThatSettlesNoneOfItIsSaidApart(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		underQ := func(upload string) UploadRecord {
			m := s.manager(t)
			recordUploadAt(t, m, "q", upload, 10, "s3://b/p")
			rec := m.UploadRecord("q", upload, "s3://b/p")
			require.True(t, rec.Found())
			return rec
		}
		none := func(string) UploadRecord { return UploadRecord{} }
		for _, tc := range []struct {
			name, upload string
			rec          func(string) UploadRecord
			// own is whether its run made the record (Recorded), which a
			// live reservation it took in keeps from settling it, or found
			// it (CountedByRecord), which its own stored data does.
			own bool
		}{
			{"its run's record, under another project", "up-rq", underQ, true},
			{"its run's record, none it could read", "up-rn", none, true},
			{"a record its run found, under another project", "up-fq", underQ, false},
			{"a record its run found, none it could read", "up-fn", none, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := s.manager(t)
				first, err := m.ReserveWindowBudgets("p", tc.upload, volumeLoad(10))
				require.NoError(t, err)
				h := first
				if tc.own {
					// The process gates the upload again as the first run
					// holds it: the gate takes the first's in, live.
					require.NoError(t, first.Stored())
					h, err = m.ReserveWindowBudgets("p", tc.upload, volumeLoad(10))
					require.NoError(t, err)
				}
				require.NoError(t, h.Stored())
				rec := tc.rec(tc.upload)
				if tc.own {
					h.Recording()
					assert.False(t, h.Recorded(rec), "it took in what a run still holds")
				} else {
					assert.False(t, h.CountedByRecord(rec), "its run stored data, maybe after the record")
				}
				assert.True(t, h.RecordedApart(), "a record of the upload, complete, that settles none of it")
				assert.Equal(t, NoRecordInProject, h.StaysCounted()) // round 7
				assert.False(t, h.Uncounted(), "not a record of its upload in its project")
				left, err := h.End()
				require.NoError(t, err)
				assert.True(t, left)
				if tc.own {
					_, err = first.End()
					require.NoError(t, err)
				}
			})
		}
	})
}

// Round 7 dropped RecordApartText and RecountText, the reconcile, adopt
// and release this round gave such an upload, for StaysCountedText, which
// gives no way on (TestStaysCountedText_SaysItStaysCountedAndWhereToSeeIt).

// TestBudgetHold_UncountedAtARootedLocationKeepsTheRecordsSpelling pins, on
// both stores, that a hold whose run gave no location, marked uncounted by
// its upload's record at a rooted location, s3://b//p, whose data is under
// /p/uploads/ (#2141), takes that location as the record's entry spells it,
// not the canonical s3://b/p, another root. Round 7: one whose run gave
// its location keeps it (TestBudgetHold_UncountedKeepsTheLocationItsRunGave).
func TestBudgetHold_UncountedAtARootedLocationKeepsTheRecordsSpelling(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		h, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		require.NoError(t, h.Stored())
		rec := s.record(t, "up-1", 10, "s3://b//p")
		require.True(t, rec.Found())
		assert.False(t, h.CountedByRecord(rec), "its run stored data, maybe after the record")
		require.True(t, h.Uncounted())
		assert.Equal(t, "s3://b//p", h.Location(), "the entry's own spelling")
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left)
	})
}
