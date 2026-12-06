package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// twoClassUsage is a multi-class upload: one record, and one entry, a class.
var twoClassUsage = []ClassUsage{
	{StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, StoredBytes: 2 * gib, Objects: 20},
	{StorageClass: config.StorageClassDeepArchive, SizeBytes: 4 * gib, StoredBytes: 3 * gib, Objects: 30},
}

// localTestStore is a local budget store in a directory of t's own, and its
// accrual sibling's path.
func localTestStore(t *testing.T) (localStore, string) {
	t.Helper()
	isolateBudgetStore(t)
	dir := t.TempDir()
	return localStore{path: filepath.Join(dir, "budgets.json")}, filepath.Join(dir, "budgets.accrual.json")
}

// testManager is a Manager on store, logging to log.
func testManager(t *testing.T, store BudgetStore, log *bytes.Buffer) *Manager {
	t.Helper()
	var logger *slog.Logger
	if log != nil {
		logger = slog.New(slog.NewTextHandler(log, nil))
	}
	m, err := newManagerWithStore(testCostConfig(), aws.Config{}, logger, store)
	require.NoError(t, err)
	m.saveWait = noWait
	return m
}

// readAccrualDoc is the accrual document at path.
func readAccrualDoc(t *testing.T, path string) accrualDoc {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	d, err := decodeAccrualDoc(data)
	require.NoError(t, err)
	return d
}

// writeLegacyStore writes state as the store's file, as a release before the
// accrual ledger leaves it.
func writeLegacyStore(t *testing.T, store localStore, state LedgerState) {
	t.Helper()
	state.Version = StoreVersion
	require.NoError(t, store.Save(state, ""))
}

// orderStore is a local store that logs its saves and its accrual ledger's.
type orderStore struct {
	localStore
	log *[]string
}

func (s orderStore) Save(state LedgerState, tok Token) error {
	*s.log = append(*s.log, "legacy")
	return s.localStore.Save(state, tok)
}

func (s orderStore) accrualStore() accrualStore {
	return loggingAccrualStore{accrualStore: s.localStore.accrualStore(), log: s.log}
}

type loggingAccrualStore struct {
	accrualStore
	log *[]string
}

func (s loggingAccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	*s.log = append(*s.log, "accrual")
	return s.accrualStore.saveAccrual(l, tok)
}

// TestManager_RecordsAnEntryAfterEachRecord: an upload this build records
// writes an accrual entry for each of its records, after the record (#1444
// §2.4's write order), priced as the record was: its class's rate, its
// object count and stored size, and its requests.
func TestManager_RecordsAnEntryAfterEachRecord(t *testing.T) {
	store, sibling := localTestStore(t)
	var order []string
	m := testManager(t, orderStore{localStore: store, log: &order}, nil)
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up-1", twoClassUsage, "us-east-1", "up-1", "p", nil))
	assert.Equal(t, []string{"legacy", "accrual"}, order, "the record first, then its entry")

	d := readAccrualDoc(t, sibling)
	assert.Equal(t, 1, d.Format)
	got := testManager(t, store, nil)
	records := got.reporter.SnapshotRecords()
	require.Len(t, records, 2)
	byID := entriesByID(t, AccrualLedger{Entries: d.Entries})
	require.Len(t, byID, 2)
	for _, r := range records {
		e, ok := byID[AccrualID(r)]
		require.True(t, ok, "record %s has its entry", r.StorageClass)
		assert.Equal(t, AccrualFromRecord, e.Origin)
		assert.Equal(t, r.SizeBytes, e.RawBytes)
		assert.Equal(t, r.StoredBytes, e.StoredBytes)
		assert.Equal(t, "p", e.Project)
		assert.Equal(t, "up-1", e.UploadID)
		assert.Equal(t, RateTable, e.Rate.Source, "no live pricing in tests")
		assert.Positive(t, e.Rate.List)
		assert.Positive(t, e.OneTime.ListCost)
	}
	deep := byID[AccrualID(records[1])]
	if deep.Class != config.StorageClassDeepArchive {
		deep = byID[AccrualID(records[0])]
	}
	assert.EqualValues(t, 30, deep.Objects)
	assert.Equal(t, 180, deep.MinDays)
	assert.Positive(t, deep.Rate.StandardList, "the 8 KB an object at STANDARD's")
	assert.Len(t, entriesByID(t, got.AccrualLedger()), 2, "a load adopts nothing more")

	// The gated path records one too.
	require.NoError(t, m.RecordOperationCost(context.Background(), "upload", "op-1", gib, 4, config.StorageClassStandardIA, "us-east-1", "op-1", "p", nil))
	assert.Len(t, readAccrualDoc(t, sibling).Entries, 3)
}

// TestManager_AdoptsReleasedRecordsOnce: a store a release wrote has records
// and no accrual ledger. A load adopts every record, in memory only (a load
// never writes); the next upload this build records saves them with its
// own, and each record then has one entry, whichever writer saves next.
func TestManager_AdoptsReleasedRecordsOnce(t *testing.T) {
	store, sibling := localTestStore(t)
	old := []CostRecord{
		legacyRecord("old-1", "p", "STANDARD", 3*gib, time.Now().Add(-48*time.Hour)),
		legacyRecord("old-2", "q", "GLACIER", gib, time.Now().Add(-24*time.Hour)),
	}
	writeLegacyStore(t, store, LedgerState{Records: old})

	reader := testManager(t, store, nil)
	view := entriesByID(t, reader.AccrualLedger())
	require.Len(t, view, 2)
	for _, r := range old {
		assert.Equal(t, AccrualAdopted, view[AccrualID(r)].Origin)
	}
	_, err := os.Stat(sibling)
	require.ErrorIs(t, err, os.ErrNotExist, "a load never writes")

	a, b := testManager(t, store, nil), testManager(t, store, nil)
	require.NoError(t, a.RecordCompletedUploadByClass(context.Background(), "a", twoClassUsage[:1], "us-east-1", "a", "p", nil))
	require.NoError(t, b.RecordCompletedUploadByClass(context.Background(), "b", twoClassUsage[1:], "us-east-1", "b", "q", nil))

	stored := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	records := testManager(t, store, nil).reporter.SnapshotRecords()
	require.Len(t, records, 4)
	require.Len(t, stored, 4, "one entry a record, none twice")
	for _, r := range records {
		e, ok := stored[AccrualID(r)]
		require.True(t, ok, r.JobID)
		want := AccrualAdopted
		if r.JobID == "a" || r.JobID == "b" {
			want = AccrualFromRecord
		}
		assert.Equal(t, want, e.Origin, r.JobID)
	}
}

// flakyAccrualStore fails its first fail saves, as when S3 can't be reached.
type flakyAccrualStore struct {
	accrualStore
	fail int
}

func (s *flakyAccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	if s.fail > 0 {
		s.fail--
		return errors.New("dial tcp: connection reset")
	}
	return s.accrualStore.saveAccrual(l, tok)
}

// TestManager_EntryTakesOverAnAdoption: when an entry's save fails, its
// record is saved, and another writer adopts the record meanwhile. The
// upload still records, with a warning, and keeps the entry: its next save
// writes it over the adoption, with what the upload measured.
func TestManager_EntryTakesOverAnAdoption(t *testing.T) {
	store, sibling := localTestStore(t)
	var log bytes.Buffer
	a := testManager(t, store, &log)
	a.accrual.store = &flakyAccrualStore{accrualStore: a.accrual.store, fail: 1}
	require.NoError(t, a.RecordCompletedUploadByClass(context.Background(), "a", twoClassUsage[1:], "us-east-1", "a", "p", nil),
		"an accrual save that fails doesn't fail the upload")
	assert.Contains(t, log.String(), "connection reset")

	b := testManager(t, store, nil)
	require.NoError(t, b.RecordCompletedUploadByClass(context.Background(), "b", twoClassUsage[:1], "us-east-1", "b", "p", nil))
	records := b.reporter.SnapshotRecords()
	require.Len(t, records, 2)
	var aRecord CostRecord
	for _, r := range records {
		if r.JobID == "a" {
			aRecord = r
		}
	}
	adopted := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})[AccrualID(aRecord)]
	require.Equal(t, AccrualAdopted, adopted.Origin, "b's save adopted a's record")
	assert.Zero(t, adopted.Objects)

	require.NoError(t, a.Reload())
	assert.Equal(t, AccrualFromRecord, entriesByID(t, a.AccrualLedger())[AccrualID(aRecord)].Origin, "a reload keeps the entry a hasn't saved")

	require.NoError(t, a.RecordCompletedUploadByClass(context.Background(), "a2", twoClassUsage[:1], "us-east-1", "a2", "p", nil))
	stored := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	require.Len(t, stored, 3)
	took := stored[AccrualID(aRecord)]
	assert.Equal(t, AccrualFromRecord, took.Origin)
	assert.EqualValues(t, 30, took.Objects)
	assert.Equal(t, 3*gib, took.StoredBytes)
}

// TestManager_SettlesOnTheStoresTime: a save settles the past before
// SettlementBoundary of the store's time into the digest, which changes no
// window's total; with no time from the store (an S3 response with no
// Date), it doesn't settle.
func TestManager_SettlesOnTheStoresTime(t *testing.T) {
	old := legacyRecord("old", "p", "STANDARD_IA", 5*gib, time.Now().AddDate(0, -4, 0))
	windows := [][2]time.Time{
		{old.Timestamp.AddDate(0, -1, 0), time.Now().AddDate(0, 2, 0)},
		{SettlementBoundary(time.Now()).AddDate(0, -1, 0), SettlementBoundary(time.Now())},
	}

	t.Run("local", func(t *testing.T) {
		store, sibling := localTestStore(t)
		writeLegacyStore(t, store, LedgerState{Records: []CostRecord{old}})
		m := testManager(t, store, nil)
		before := m.AccrualLedger()
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "new", twoClassUsage[:1], "us-east-1", "new", "p", nil))

		d := readAccrualDoc(t, sibling)
		boundary := SettlementBoundary(time.Now())
		require.Contains(t, d.Digests, "p")
		assert.Equal(t, boundary, d.Digests["p"].SettledThrough.UTC())
		assert.NotEmpty(t, d.Digests["p"].Days)
		e := entriesByID(t, AccrualLedger{Entries: d.Entries})[AccrualID(old)]
		assert.Equal(t, boundary, e.AccrueFrom.UTC(), "settled up to the boundary, and never dropped: it is open")
		after := m.AccrualLedger()
		for _, w := range windows {
			assertSameCost(t, before.ProjectCost("p", w[0], w[1]), projectCostWithout(after, "p", "new", w[0], w[1]), w[0].Format(time.DateOnly))
		}
	})
	t.Run("s3 with no Date", func(t *testing.T) {
		isolateBudgetStore(t)
		f := newFakeS3()
		m := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "new", twoClassUsage[:1], "us-east-1", "new", "p", nil))
		require.NoError(t, m.Reload())
		for _, e := range m.AccrualLedger().Entries {
			assert.Equal(t, e.Start, e.AccrueFrom, "no time from the store: nothing settled")
		}
	})
}

// projectCostWithout is l's cost for project in [from, to) without the
// entries of upload.
func projectCostWithout(l AccrualLedger, project, upload string, from, to time.Time) AccrualCost {
	var kept []AccrualEntry
	for _, e := range l.Entries {
		if e.UploadID != upload {
			kept = append(kept, e)
		}
	}
	l.Entries = kept
	return l.ProjectCost(project, from, to)
}

// TestManager_AccrualProblemsKeepTheLegacyStore: until the accrual ledger is
// enforced (#1475), a ledger this build can't use stops nothing. The upload
// records its legacy record, the ledger is left byte-for-byte as found, and
// a warning says why: credentials denied the ledger's objects (naming
// accrual/* and the permissions), a newer cargoship's format, or a
// document that doesn't parse or that Validate refuses.
func TestManager_AccrualProblemsKeepTheLegacyStore(t *testing.T) {
	valid, err := encodeAccrualDoc(testLedger(t).Entries, nil)
	require.NoError(t, err)
	local := func(body string) func(t *testing.T) (BudgetStore, func() map[string][]byte) {
		return func(t *testing.T) (BudgetStore, func() map[string][]byte) {
			store, sibling := localTestStore(t)
			require.NoError(t, os.WriteFile(sibling, []byte(body), 0o600))
			return store, func() map[string][]byte {
				data, err := os.ReadFile(sibling)
				require.NoError(t, err)
				return map[string][]byte{sibling: data}
			}
		}
	}
	s3 := func(get, put bool) func(t *testing.T) (BudgetStore, func() map[string][]byte) {
		return func(t *testing.T) (BudgetStore, func() map[string][]byte) {
			isolateBudgetStore(t)
			f := newFakeS3()
			key := ".cargoship/accrual/v1/shard-00.json"
			f.objects[key], f.etags[key] = []byte(`{"format": 1}`), `"seed"`
			store := newS3Store(context.Background(), deniedS3{s3API: f, get: get, put: put}, "test-bucket", ".cargoship/", &localStore{})
			return store, func() map[string][]byte {
				f.mu.Lock()
				defer f.mu.Unlock()
				out := map[string][]byte{}
				for k, v := range f.objects {
					if strings.Contains(k, "/accrual/") {
						out[k] = bytes.Clone(v)
					}
				}
				return out
			}
		}
	}
	tests := []struct {
		name  string
		store func(t *testing.T) (BudgetStore, func() map[string][]byte)
		warn  []string
	}{
		{"a newer format", local(`{"format": 2, "entries": {"a": "shape"}}`), []string{"a newer cargoship wrote the accrual ledger", "format 2"}},
		{"unparseable", local(`{"format": 1, "entries": [`), []string{"can't be read", "won't write it"}},
		{"refused by Validate", local(strings.Replace(string(valid), `"raw_bytes": 1073741824`, `"raw_bytes": -1`, 1)), []string{"can't be read", "negative size"}},
		{"reads denied", s3(true, false), []string{"may not read or write the accrual ledger", "s3:GetObject", "arn:aws:s3:::test-bucket/.cargoship/accrual/*"}},
		{"writes denied", s3(false, true), []string{"may not read or write the accrual ledger", "s3:PutObject", "arn:aws:s3:::test-bucket/.cargoship/accrual/*"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, snapshot := tt.store(t)
			before := snapshot()
			var log bytes.Buffer
			m := testManager(t, store, &log)
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage, "us-east-1", "up", "p", nil),
				"the upload records")
			require.NoError(t, m.Reload())

			assert.True(t, maps.EqualFunc(before, snapshot(), bytes.Equal), "the accrual ledger is left as found")
			fresh, _, err := store.Load()
			require.NoError(t, err)
			assert.Len(t, fresh.Records, 2, "its legacy records are saved")
			for _, w := range tt.warn {
				assert.Contains(t, log.String(), w)
			}
			assert.Contains(t, log.String(), "level=WARN")
			assert.Len(t, entriesByID(t, m.AccrualLedger()), 2, "the view still adopts the store's records")
		})
	}
}

// TestManager_ConcurrentWritersKeepEveryEntry: writers on one store, saving
// at once, each keep their entries, and no record gets two (#1031's merge,
// for the accrual ledger).
func TestManager_ConcurrentWritersKeepEveryEntry(t *testing.T) {
	store, sibling := localTestStore(t)
	const writers = 4
	managers := make([]*Manager, writers)
	for i := range managers {
		managers[i] = testManager(t, store, nil)
	}
	var wg sync.WaitGroup
	for i, m := range managers {
		wg.Go(func() {
			job := "w" + string(rune('a'+i))
			assert.NoError(t, m.RecordCompletedUploadByClass(context.Background(), job, twoClassUsage, "us-east-1", job, "p", nil))
		})
	}
	wg.Wait()
	stored := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	records := testManager(t, store, nil).reporter.SnapshotRecords()
	require.Len(t, records, 2*writers)
	require.Len(t, stored, 2*writers)
	for _, r := range records {
		assert.Equal(t, AccrualFromRecord, stored[AccrualID(r)].Origin, r.JobID)
	}
	raw, err := os.ReadFile(sibling)
	require.NoError(t, err)
	require.True(t, json.Valid(raw))
}
