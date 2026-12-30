package cost

import (
	"strings"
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
// run made it or found it, marks the hold so (RecordedApart), with that
// record, for its end's way on, which isn't a resume.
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
				got, apart := h.RecordedApart()
				assert.True(t, apart, "a record of the upload, complete, that settles none of it")
				assert.Equal(t, rec, got)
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

// TestRecordApartText_NamesTheRecordsProjectOrRecordsItFirst pins the ways
// on of a hold apart from its upload's record: under another project, at
// the hold's location, the reconcile of that project, which counts what
// that record doesn't, and then the release; otherwise, with no record of
// the upload in the hold's project at its location, the adopt that records
// it there, its dry run first. Never a resume: the upload is complete.
func TestRecordApartText_NamesTheRecordsProjectOrRecordsItFirst(t *testing.T) {
	q := UploadRecord{Project: "q", UploadID: "up-1", Location: "s3://b/p", at: recordTime{at: adviceBase().Made}}
	elsewhere := UploadRecord{Project: "p", UploadID: "up-1", Location: "s3://b/o", at: recordTime{at: adviceBase().Made}}
	const release = "cargoship budget release r1"
	for _, tc := range []struct {
		name, location string
		rec            UploadRecord
		why            string
		ways           []string
	}{
		{"under another project, at its location", "s3://b/p", q, "a record counts it under project q, not under this run's project p",
			[]string{"`cargoship budget reconcile q --location s3://b/p --adopt`", "`cargoship budget reconcile q --location s3://b/p --adopt --apply`",
				"`" + release + "`"}},
		{"under another project, its own location not known", "", q, "a record counts it under project q, not under this run's project p",
			[]string{"`cargoship budget reconcile q --location s3://b/p --adopt`", "`cargoship budget reconcile q --location s3://b/p --adopt --apply`",
				"`" + release + "`"}},
		{"none it could read", "s3://b/p", UploadRecord{}, "no record of it in this run's project p at s3://b/p",
			[]string{"`cargoship budget reconcile p --location s3://b/p --adopt`", "`adopted`",
				"`cargoship budget reconcile p --location s3://b/p --adopt --apply`", "`" + release + "`"}},
		{"its project's, at another location", "s3://b/p", elsewhere, "no record of it in this run's project p at s3://b/p",
			[]string{"`cargoship budget reconcile p --location s3://b/p --adopt`", "`adopted`",
				"`cargoship budget reconcile p --location s3://b/p --adopt --apply`", "`" + release + "`"}},
		{"none, and no location", "", UploadRecord{}, "no record of it in this run's project p",
			[]string{"give the bucket and prefix of the destination this run was given in place of BUCKET and PREFIX",
				"`cargoship budget reconcile p --location s3://BUCKET/PREFIX --adopt`", "`" + release + "`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			why, ways := RecordApartText("p", tc.location, "up-1", tc.rec, release)
			assert.True(t, strings.HasPrefix(why, tc.why), why)
			assertInOrder(t, ways, tc.ways...)
			assert.NotContains(t, why+ways, "cargoship resume", "the upload is complete")
			assert.Equal(t, 1, strings.Count(ways, "budget release"), ways)
		})
	}
}

// TestBudgetHold_UncountedAtARootedLocationKeepsTheRecordsSpelling pins, on
// both stores, that a hold marked uncounted by its upload's record at a
// rooted location, s3://b//p, whose data is under /p/uploads/ (#2141),
// takes that location as the record's entry spells it, which its way on's
// reconcile lists, not the canonical s3://b/p, another root.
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
		assert.Contains(t, RecountText(h.Project(), h.Location(), "up-1", ""), "--location s3://b//p --adopt")
		left, err := h.End()
		require.NoError(t, err)
		assert.True(t, left)
	})
}

// TestRecountText_ReleasesOnlyOnceNoRunIsStillStoringIt pins that the
// reconcile, and so the release after it, waits until no run of the upload
// is still storing it, and says how to tell: its report reads only what S3
// lists as it runs, so it says nothing of what such a run stores after.
func TestRecountText_ReleasesOnlyOnceNoRunIsStillStoringIt(t *testing.T) {
	text := RecountText("p", "s3://b/p", "up-1", "cargoship budget release r1")
	assertInOrder(t, text, "no run of upload up-1 is still storing it", "`cargoship budget status`", "in flight",
		"says nothing of what", "`cargoship budget reconcile p --location s3://b/p --adopt`",
		"`cargoship budget reconcile p --location s3://b/p --adopt --apply`", "`cargoship budget release r1`")
}
