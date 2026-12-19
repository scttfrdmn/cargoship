package cost

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// recorded2587 is an entry of upload at location of origin, started on
// start, closed whole on end when end isn't zero.
func recorded2587(id, project, upload, location string, origin AccrualOrigin, start, end time.Time) AccrualEntry {
	e := testEntry(id, project, config.StorageClassStandard, gib, 1, start)
	e.UploadID, e.Location, e.Origin = upload, location, origin
	if !end.IsZero() {
		e.Closes = []AccrualClose{{ID: "c-" + id, At: end, Whole: true, Reason: CloseReconcile}}
	}
	return e
}

// TestAccrualLedger_SettleKeepsADroppedRecordsUploadAndLocation pins #2587.
// Settlement dropped a record a class change closed, keeping no upload or
// location of it (AccrualDropped), so budget reconcile no longer knew the
// upload was stored under the normalized prefix, and listed and, under a
// denial, held it. Its digest keeps the record's upload and location now,
// for as long as an open entry of the upload is in the ledger, in any
// project: a rooted location as it was spelled, one whose legacy record
// left (Left), which Dropped doesn't keep, too. Of no other origin, and
// not of an upload with no open entry.
func TestAccrualLedger_SettleKeepsADroppedRecordsUploadAndLocation(t *testing.T) {
	start, end := day(2027, 1, 1), day(2027, 1, 20)
	left := recorded2587("left", "p", "V", "s3://b/p", AccrualFromRecord, start, end)
	left.Left = AccrualLeftGone
	l := AccrualLedger{Entries: []AccrualEntry{
		recorded2587("rec", "p", "V", "s3://b/p", AccrualFromRecord, start, end),
		left,
		recorded2587("rooted", "p", "V", "s3://b//p", AccrualFromRecord, start, end),
		recorded2587("reattributed", "q", "V", "s3://b/q", AccrualFromRecord, start, end),
		recorded2587("adopted", "p", "V", "s3://b/a", AccrualAdopted, start, end),
		recorded2587("open", "p", "V", "s3://b/p", AccrualReconciled, end, time.Time{}),
		recorded2587("gone", "p", "W", "s3://b/p", AccrualFromRecord, start, end),
	}}
	require.NoError(t, l.Validate())

	got := mustSettle(t, l, day(2027, 3, 1))
	require.Len(t, got.Entries, 1, "only the open entry is left")
	assert.Equal(t, []AccrualRecorded{{UploadID: "V", Location: "s3://b//p"}, {UploadID: "V", Location: "s3://b/p"}},
		got.Digests["p"].Recorded, "V's records, each once, sorted, the rooted one as spelled; not W's, none of whose is open")
	assert.Equal(t, []AccrualRecorded{{UploadID: "V", Location: "s3://b/q"}}, got.Digests["q"].Recorded,
		"kept beside an open entry of another project")
	require.NoError(t, got.Validate())

	again := mustSettle(t, got, day(2027, 4, 1))
	for _, p := range []string{"p", "q"} {
		assert.Equal(t, got.Digests[p].Recorded, again.Digests[p].Recorded, "%s: a settlement again keeps them, each once", p)
	}

	// Once V has no open entry, its records are dropped, and its digest
	// writes none.
	closed := again
	closed.Entries = []AccrualEntry{recorded2587("open", "p", "V", "s3://b/p", AccrualReconciled, end, day(2027, 4, 10))}
	closed.Entries[0].AccrueFrom = day(2027, 4, 1)
	after := mustSettle(t, closed, day(2027, 6, 1))
	assert.Empty(t, after.Entries)
	assert.Nil(t, after.Digests["p"].Recorded)
	assert.Nil(t, after.Digests["q"].Recorded)
	data, err := encodeAccrualDoc(after.Entries, after.Digests)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"recorded"`)
}

// TestAccrualDigest_CloneCopiesRecorded: a clone of a digest shares no
// dropped record with it, so a change to one copy of the ledger's leaves
// the others' as they were (#2588 review, N2).
func TestAccrualDigest_CloneCopiesRecorded(t *testing.T) {
	d := AccrualDigest{Recorded: []AccrualRecorded{{UploadID: "V", Location: "s3://b/p"}}}
	c := d.clone()
	c.Recorded[0].Location = "s3://b/q"
	assert.Equal(t, "s3://b/p", d.Recorded[0].Location)
}

// TestAccrualLedger_RecordedIsBoundedByTheOpenUploads pins #2587's bound on
// a large ledger: the records of 5,000 uploads settle away, over twelve
// settlements, and a digest keeps only those of the uploads with an open
// entry, 50 of them, however many settle, and none once those close.
func TestAccrualLedger_RecordedIsBoundedByTheOpenUploads(t *testing.T) {
	const uploads, open = 5000, 50
	var l AccrualLedger
	for i := range uploads {
		id := fmt.Sprintf("U%04d", i)
		at := day(2027, 1, 1).AddDate(0, 0, i%300)
		l.Entries = append(l.Entries, recorded2587("rec-"+id, "p", id, "s3://b/p", AccrualFromRecord, at, at.AddDate(0, 0, 5)))
		if i%(uploads/open) == 0 {
			l.Entries = append(l.Entries, recorded2587("open-"+id, "p", id, "s3://b/p", AccrualReconciled, at.AddDate(0, 0, 5), time.Time{}))
		}
	}
	require.NoError(t, l.Validate())
	for month := range 12 {
		l = mustSettle(t, l, day(2027, time.Month(2+month), 1))
		assert.LessOrEqual(t, len(l.Digests["p"].Recorded), open, "month %d", month)
	}
	assert.Len(t, l.Digests["p"].Recorded, open, "each open upload's record, once")
	assert.Len(t, l.Entries, open)
	for i := range l.Entries {
		l.Entries[i].Closes = []AccrualClose{{ID: "c-" + l.Entries[i].ID, At: day(2028, 2, 1), Whole: true, Reason: CloseReconcile}}
	}
	l = mustSettle(t, l, day(2028, 4, 1))
	assert.Empty(t, l.Entries)
	assert.Nil(t, l.Digests["p"].Recorded, "no open upload, no record kept")
}

// TestAccrualLedger_ValidateRecorded: a digest's dropped records are sorted
// by upload and location, each once, and each names both.
func TestAccrualLedger_ValidateRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded []AccrualRecorded
		err      string
	}{
		"sorted":        {recorded: []AccrualRecorded{{"U", "s3://b//p"}, {"U", "s3://b/p"}, {"V", "s3://b/a"}}},
		"unsorted":      {recorded: []AccrualRecorded{{"V", "s3://b/p"}, {"U", "s3://b/p"}}, err: "sorted"},
		"twice":         {recorded: []AccrualRecorded{{"U", "s3://b/p"}, {"U", "s3://b/p"}}, err: "sorted"},
		"no upload":     {recorded: []AccrualRecorded{{"", "s3://b/p"}}, err: "no upload or location"},
		"no location":   {recorded: []AccrualRecorded{{"U", ""}}, err: "no upload or location"},
		"location only": {recorded: []AccrualRecorded{{"U", "s3://b/a"}, {"U", "s3://b/p"}}},
	} {
		t.Run(name, func(t *testing.T) {
			err := AccrualLedger{Digests: map[string]AccrualDigest{"p": {SettledThrough: day(2027, 3, 1), Recorded: tc.recorded}}}.Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.err)
		})
	}
}

// digest053 is v0.53.0's AccrualDigest, which has no Recorded.
type digest053 struct {
	SettledThrough time.Time              `json:"settled_through"`
	Days           map[string]AccrualCost `json:"days,omitempty"`
	Dropped        []AccrualDropped       `json:"dropped,omitempty"`
	Carried        AccrualSeen            `json:"carried,omitzero"`
	CarriedPeak    AccrualSeen            `json:"carried_peak,omitzero"`
}

// doc053 is v0.53.0's accrualDoc, of its digest053.
type doc053 struct {
	Format        int                  `json:"format"`
	Entries       []json.RawMessage    `json:"entries,omitempty"`
	Digests       map[string]digest053 `json:"digests,omitempty"`
	GlobalPeriod  json.RawMessage      `json:"global_period,omitempty"`
	Sightings     []json.RawMessage    `json:"sightings,omitempty"`
	Reattributing []json.RawMessage    `json:"reattributing,omitempty"`
	Closing       []json.RawMessage    `json:"closing,omitempty"`
	MirrorOf      string               `json:"mirror_of,omitempty"`
}

// TestAccrualDoc_RecordedStaysFormat1 pins #2587's format: a document that
// holds a digest's dropped records is format 1, which v0.53.0 reads, as it
// errs high without them. Its save writes the document again without them,
// as v0.53.0's S3 store does every shard it doesn't find unchanged, and the
// next read finds none.
func TestAccrualDoc_RecordedStaysFormat1(t *testing.T) {
	start, end := day(2027, 1, 1), day(2027, 1, 20)
	l := mustSettle(t, AccrualLedger{Entries: []AccrualEntry{
		recorded2587("rec", "p", "V", "s3://b/p", AccrualFromRecord, start, end),
		recorded2587("open", "p", "V", "s3://b/p", AccrualReconciled, end, time.Time{}),
	}}, day(2027, 3, 1))
	require.Len(t, l.Digests["p"].Recorded, 1)
	data, err := encodeAccrualDoc(l.Entries, l.Digests)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"recorded"`)

	var old doc053
	require.NoError(t, json.Unmarshal(data, &old))
	assert.Equal(t, 1, old.Format, "v0.53.0 reads formats up to 1")
	again, err := json.Marshal(old)
	require.NoError(t, err)
	d, err := decodeAccrualDoc(again)
	require.NoError(t, err)
	assert.Nil(t, d.Digests["p"].Recorded, "v0.53.0's save drops them")
	assert.Equal(t, l.Digests["p"].Days, d.Digests["p"].Days, "and nothing else")
	require.NoError(t, AccrualLedger{Entries: d.Entries, Digests: d.Digests}.Validate())
}

// TestS3AccrualStore_KeepsADigestsDroppedRecords: an S3 store keeps a
// digest's dropped records in its project's shard, of format 1, and reads
// them back. A shard v0.53.0 writes again holds none, and the store then
// reads none, and nothing else changed.
func TestS3AccrualStore_KeepsADigestsDroppedRecords(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
	r, err := store.loadAccrual()
	require.NoError(t, err)
	l := AccrualLedger{
		Entries: []AccrualEntry{recorded2587("open", "alpha", "V", "s3://b/p", AccrualReconciled, day(2027, 1, 20), time.Time{})},
		Digests: map[string]AccrualDigest{"alpha": {SettledThrough: day(2027, 3, 1),
			Recorded: []AccrualRecorded{{UploadID: "V", Location: "s3://b/p"}}}},
	}
	require.NoError(t, store.saveAccrual(l, r.token))
	shard := store.shardKey(accrualShard("alpha"))
	var probe map[string]any
	require.NoError(t, json.Unmarshal(f.objects[shard], &probe))
	assert.EqualValues(t, 1, probe["format"])
	assert.Contains(t, string(f.objects[shard]), `"recorded"`)

	got, err := store.loadAccrual()
	require.NoError(t, err)
	assert.Equal(t, l.Digests["alpha"].Recorded, got.ledger.Digests["alpha"].Recorded, "round trip")

	var old doc053
	require.NoError(t, json.Unmarshal(f.objects[shard], &old))
	f.objects[shard], err = json.Marshal(old)
	require.NoError(t, err)
	got, err = store.loadAccrual()
	require.NoError(t, err)
	assert.Nil(t, got.ledger.Digests["alpha"].Recorded, "v0.53.0's shard keeps none")
	assert.Equal(t, l.Entries[0].ID, got.ledger.Entries[0].ID)
	assert.Equal(t, day(2027, 3, 1), got.ledger.Digests["alpha"].SettledThrough.UTC())
}
