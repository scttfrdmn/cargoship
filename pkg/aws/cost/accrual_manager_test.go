package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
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

// orderStore is a local store that logs its reads and saves, and its accrual
// ledger's.
type orderStore struct {
	localStore
	log *[]string
}

func (s orderStore) Load() (LedgerState, Token, error) {
	*s.log = append(*s.log, "read legacy")
	return s.localStore.Load()
}

func (s orderStore) Save(state LedgerState, tok Token) error {
	*s.log = append(*s.log, "save legacy")
	return s.localStore.Save(state, tok)
}

func (s orderStore) accrualStore() accrualStore {
	return loggingAccrualStore{accrualStore: s.localStore.accrualStore(), log: s.log}
}

type loggingAccrualStore struct {
	accrualStore
	log *[]string
}

func (s loggingAccrualStore) loadAccrual() (accrualRead, error) {
	*s.log = append(*s.log, "read accrual")
	return s.accrualStore.loadAccrual()
}

func (s loggingAccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	*s.log = append(*s.log, "save accrual")
	return s.accrualStore.saveAccrual(l, tok)
}

// TestManager_ReadsTheAccrualLedgerFirst: a load, a reload and an upload's
// save each read the accrual ledger before the legacy ledger they adopt with
// it (adoptLegacy's precondition, the #1768 review). The upload's entries'
// save adopts what its records' save wrote, which that save read from the
// store after the accrual ledger, so it reads neither again.
func TestManager_ReadsTheAccrualLedgerFirst(t *testing.T) {
	store, sibling := localTestStore(t)
	writeLegacyStore(t, store, LedgerState{Records: []CostRecord{legacyRecord("old", "p", "STANDARD", gib, time.Now().Add(-time.Hour))}})
	var order []string
	m := testManager(t, orderStore{localStore: store, log: &order}, nil)
	assert.Equal(t, []string{"read accrual", "read legacy"}, order, "a load")

	order = order[:0]
	require.NoError(t, m.Reload())
	assert.Equal(t, []string{"read accrual", "read legacy"}, order, "a reload")

	order = order[:0]
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
	assert.Equal(t, []string{"read accrual", "read legacy", "save legacy", "save accrual"}, order, "an upload's save")
	assert.Len(t, entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries}), 2,
		"the old record adopted, and the upload's own")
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
	assert.Equal(t, []string{"read accrual", "read legacy", "read accrual", "read legacy", "save legacy", "save accrual"}, order, "the record first, then its entry")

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

	assert.Empty(t, m.accrual.pending, "a save clears what it saved")

	// The gated path records one too, with its record: not left for a load
	// to adopt.
	require.NoError(t, m.RecordOperationCost(context.Background(), "upload", "op-1", gib, 4, config.StorageClassStandardIA, "us-east-1", "op-1", "p", nil))
	stored := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
	assert.Len(t, stored, 3)
	var gated int
	for _, r := range testManager(t, store, nil).reporter.SnapshotRecords() {
		if r.JobID == "op-1" {
			gated++
			e := stored[AccrualID(r)]
			assert.Equal(t, AccrualFromRecord, e.Origin, "recorded with its record, not adopted")
			assert.EqualValues(t, 4, e.Objects)
		}
	}
	assert.Equal(t, 1, gated)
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
		seed := newTestS3Store(f)
		_, tok, err := seed.Load()
		require.NoError(t, err)
		require.NoError(t, seed.Save(LedgerState{Version: StoreVersion, Records: []CostRecord{old}}, tok))
		m := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "new", twoClassUsage[:1], "us-east-1", "new", "p", nil))
		require.NoError(t, m.Reload())
		entries := entriesByID(t, m.AccrualLedger())
		require.Contains(t, entries, AccrualID(old), "the old record is adopted, and a local clock would settle it")
		for _, e := range entries {
			assert.Equal(t, e.Start, e.AccrueFrom, "no time from the store: nothing settled")
		}
		assert.Empty(t, m.AccrualLedger().Digests)
	})
	t.Run("s3 with its Date", func(t *testing.T) {
		isolateBudgetStore(t)
		client := substrateS3At(t, storeTime)
		m := testManager(t, newS3Store(context.Background(), client, "accrual-test", "team/", nil), nil)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "new", twoClassUsage[:1], "us-east-1", "new", "p", nil))
		require.NoError(t, m.Reload())
		d := m.AccrualLedger().Digests["p"]
		assert.Equal(t, SettlementBoundary(storeTime), d.SettledThrough.UTC(), "settled on S3's time, not this host's")
	})
}

// raceAccrualStore runs before once, inside its first save, ahead of the
// write: another writer's whole upload, landing between this writer's read
// of the ledger and its write, so the write conflicts. conflicts counts the
// writes refused as conflicts.
type raceAccrualStore struct {
	accrualStore
	once      *sync.Once
	before    func()
	conflicts *atomic.Int32
}

func (s raceAccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	s.once.Do(s.before)
	err := s.accrualStore.saveAccrual(l, tok)
	if errors.Is(err, ErrBudgetStoreConflict) {
		s.conflicts.Add(1)
	}
	return err
}

// unreachableAccrualS3 is an s3API that can't reach the accrual ledger's
// objects, and reaches every other.
type unreachableAccrualS3 struct{ s3API }

func (u unreachableAccrualS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if strings.Contains(aws.ToString(in.Key), "/accrual/") {
		return nil, errors.New("dial tcp: no route to host")
	}
	return u.s3API.GetObject(ctx, in, opts...)
}

// accrualObjectsOf is f's objects under accrual/.
func accrualObjectsOf(f *fakeS3) map[string][]byte {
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

// TestManager_NeverSavesFromTheMirror: with the accrual ledger's objects out
// of reach, the S3 store serves its mirror as a view, and an upload's save
// isn't made from it: on a store whose objects are gone (a brand-new one,
// here), a save from the mirror would create them from what may be another
// writer's stale copy (the #1768 review). The upload records, warns, and
// keeps its entries for the next save.
func TestManager_NeverSavesFromTheMirror(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	f := newFakeS3()
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	up := testManager(t, newS3Store(ctx, f, "test-bucket", ".cargoship/", &mirror), nil)
	require.NoError(t, up.RecordCompletedUploadByClass(ctx, "a", twoClassUsage[:1], "us-east-1", "a", "p", nil))
	f.mu.Lock()
	for k := range f.objects {
		if strings.Contains(k, "/accrual/") {
			delete(f.objects, k)
			delete(f.etags, k)
		}
	}
	f.mu.Unlock()

	var log bytes.Buffer
	down := testManager(t, newS3Store(ctx, unreachableAccrualS3{f}, "test-bucket", ".cargoship/", &mirror), &log)
	require.Len(t, entriesByID(t, down.AccrualLedger()), 1, "the mirror, as a view")
	require.NoError(t, down.RecordCompletedUploadByClass(ctx, "b", twoClassUsage[1:], "us-east-1", "b", "p", nil))
	assert.Empty(t, accrualObjectsOf(f), "nothing saved from the mirror")
	assert.Contains(t, log.String(), "local mirror")
	assert.Len(t, down.accrual.pending, 1, "kept for the next save")
}

// TestManager_WarnsOnce: a long-running process that reloads a ledger it
// can't read warns once, not at every reload.
func TestManager_WarnsOnce(t *testing.T) {
	store, sibling := localTestStore(t)
	require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 1, "entries": [`), 0o600))
	var log bytes.Buffer
	m := testManager(t, store, &log)
	require.NoError(t, m.Reload())
	require.NoError(t, m.Reload())
	assert.Equal(t, 1, strings.Count(log.String(), "the accrual ledger can't be read"), log.String())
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
		{"a newer format", local(`{"format": 4, "entries": {"a": "shape"}}`), []string{"a newer cargoship wrote the accrual ledger", "format 4", "reads formats 1 to 3"}},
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

// hookAccrualStore runs before once, ahead of its first read of the ledger:
// another writer's whole upload, landing between this writer's record save
// and its entry save.
type hookAccrualStore struct {
	accrualStore
	once   *sync.Once
	before func()
}

func (s hookAccrualStore) loadAccrual() (accrualRead, error) {
	s.once.Do(s.before)
	return s.accrualStore.loadAccrual()
}

// storedBytes is the raw bytes the stored entries of project stand for.
func storedBytes(d accrualDoc, project string) int64 {
	var n int64
	for _, e := range d.Entries {
		if e.Project == project {
			n += e.RawBytes
		}
	}
	return n
}

// legacyBytes is the raw bytes of every record of project store holds, kept
// or carried.
func legacyBytes(t *testing.T, store BudgetStore, project string) int64 {
	t.Helper()
	st, _, err := store.Load()
	require.NoError(t, err)
	var n int64
	for _, r := range st.Records {
		if r.ProjectID == project {
			n += r.SizeBytes
		}
	}
	return n + carriedBytes(st.Carried[project])
}

// staleCase is a store of two released records, r1 the older, at a cap of
// three records, and two writers on it, a and b.
func staleCase(t *testing.T) (localStore, string, *Manager, *Manager) {
	t.Helper()
	store, sibling := localTestStore(t)
	writeLegacyStore(t, store, LedgerState{Records: []CostRecord{
		legacyRecord("r1", "p", "STANDARD", 3*gib, time.Now().Add(-72*time.Hour)),
		legacyRecord("r2", "p", "STANDARD", 5*gib, time.Now().Add(-48*time.Hour)),
	}})
	a, b := testManager(t, store, nil), testManager(t, store, nil)
	a.ledgerCap, b.ledgerCap = 3, 3
	return store, sibling, a, b
}

// TestManager_AStaleSnapshotCountsNoRecordTwice: b reads the accrual ledger
// and saves its record, and before it saves its entry, a's upload trims r1
// into the carried totals and saves the ledger, a carried entry standing for
// r1. b's entry save then mustn't adopt r1 from the records it saved: r1
// would count twice, for good (the #1768 review). Its write conflicts with
// a's, and it reads both ledgers again. a's upload landing before b's read
// is the same.
func TestManager_AStaleSnapshotCountsNoRecordTwice(t *testing.T) {
	ctx := context.Background()
	upload := func(t *testing.T, m *Manager) func() {
		return func() {
			assert.NoError(t, m.RecordCompletedUploadByClass(ctx, "a", twoClassUsage[:1], "us-east-1", "a", "p", nil))
		}
	}
	for name, hook := range map[string]func(t *testing.T, a, b *Manager) *atomic.Int32{
		"before b's entry save": func(t *testing.T, a, b *Manager) *atomic.Int32 {
			var conflicts atomic.Int32
			b.accrual.store = raceAccrualStore{accrualStore: b.accrual.store, once: &sync.Once{}, before: upload(t, a), conflicts: &conflicts}
			return &conflicts
		},
		"before b reads the ledger": func(t *testing.T, a, b *Manager) *atomic.Int32 {
			b.accrual.store = hookAccrualStore{accrualStore: b.accrual.store, once: &sync.Once{}, before: upload(t, a)}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, sibling, a, b := staleCase(t)
			conflicts := hook(t, a, b)
			require.NoError(t, b.RecordCompletedUploadByClass(ctx, "b", twoClassUsage[1:], "us-east-1", "b", "p", nil))

			fresh, _, err := store.Load()
			require.NoError(t, err)
			require.Equal(t, 1, fresh.Carried["p"].Records, "a's save trimmed r1, or the case tests nothing")
			if conflicts != nil {
				require.Positive(t, conflicts.Load(), "b's entry save conflicted with a's, and read again")
			}
			assert.Empty(t, b.accrual.pending, "b's entry is saved")
			assert.Equal(t, legacyBytes(t, store, "p"), storedBytes(readAccrualDoc(t, sibling), "p"), "each record once")
		})
	}
}

// TestManager_AnEmptySaveCountsNoRecordTwice: the same, when b's entry save
// comes from a save with nothing new to write (its entry's first save
// failed), whose state is b's memory, not the store.
func TestManager_AnEmptySaveCountsNoRecordTwice(t *testing.T) {
	store, sibling, a, b := staleCase(t)
	ctx := context.Background()
	b.accrual.store = &flakyAccrualStore{accrualStore: b.accrual.store, fail: 1}
	require.NoError(t, b.RecordCompletedUploadByClass(ctx, "b", twoClassUsage[1:], "us-east-1", "b", "p", nil))
	require.NoError(t, a.RecordCompletedUploadByClass(ctx, "a", twoClassUsage[:1], "us-east-1", "a", "p", nil))
	require.NoError(t, b.saveRecorded(ctx))

	fresh, _, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, 1, fresh.Carried["p"].Records, "a's save trimmed r1, or the case tests nothing")
	assert.Equal(t, legacyBytes(t, store, "p"), storedBytes(readAccrualDoc(t, sibling), "p"), "each record once")
}

// TestManager_ConcurrentWritersKeepEveryEntry: writers on one store, saving
// at once, each keep their entries, and no record gets two (#1031's merge,
// for the accrual ledger). One writer's first save is made to conflict: the
// last writer's whole upload lands between its read and its write, so it
// must read again and retry, or leave its entries to adoption, or write
// over the other's.
func TestManager_ConcurrentWritersKeepEveryEntry(t *testing.T) {
	store, sibling := localTestStore(t)
	const writers = 4
	managers := make([]*Manager, writers)
	for i := range managers {
		managers[i] = testManager(t, store, nil)
	}
	var conflicts atomic.Int32
	last := managers[writers-1]
	managers[0].accrual.store = raceAccrualStore{accrualStore: managers[0].accrual.store, once: &sync.Once{}, conflicts: &conflicts, before: func() {
		assert.NoError(t, last.RecordCompletedUploadByClass(context.Background(), "wlast", twoClassUsage, "us-east-1", "wlast", "p", nil))
	}}
	var wg sync.WaitGroup
	for i, m := range managers[:writers-1] {
		wg.Go(func() {
			job := "w" + string(rune('a'+i))
			assert.NoError(t, m.RecordCompletedUploadByClass(context.Background(), job, twoClassUsage, "us-east-1", job, "p", nil))
		})
	}
	wg.Wait()
	require.Positive(t, conflicts.Load(), "the forced conflict happened")
	assert.Empty(t, managers[0].accrual.pending, "the conflicted save retried and saved")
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

// TestManager_ReloadReadsTheAccrualLedger: a reload takes another writer's
// entries from the store, with what their uploads measured, rather than
// adopting their records.
func TestManager_ReloadReadsTheAccrualLedger(t *testing.T) {
	store, _ := localTestStore(t)
	a, b := testManager(t, store, nil), testManager(t, store, nil)
	require.NoError(t, b.RecordCompletedUploadByClass(context.Background(), "b", twoClassUsage[1:], "us-east-1", "b", "p", nil))
	require.NoError(t, a.Reload())
	records := a.reporter.SnapshotRecords()
	require.Len(t, records, 1)
	e := entriesByID(t, a.AccrualLedger())[AccrualID(records[0])]
	assert.Equal(t, AccrualFromRecord, e.Origin, "b's entry, from the store")
	assert.EqualValues(t, 30, e.Objects)
}

// TestManager_ABudgetSaveAdoptsWhatItWrote: a save with no upload (a budget
// set) reads the store, and its view adopts what it wrote: another writer's
// record with it.
func TestManager_ABudgetSaveAdoptsWhatItWrote(t *testing.T) {
	store, _ := localTestStore(t)
	a, b := testManager(t, store, nil), testManager(t, store, nil)
	require.NoError(t, b.RecordCompletedUploadByClass(context.Background(), "b", twoClassUsage[1:], "us-east-1", "b", "p", nil))
	require.NoError(t, a.SetProjectBudget("q", 10, 10, 0.8, 0.8))
	fresh, _, err := store.Load()
	require.NoError(t, err)
	require.Len(t, fresh.Records, 1)
	assert.Contains(t, entriesByID(t, a.AccrualLedger()), AccrualID(fresh.Records[0]), "b's record, in a's view")
}

// TestManager_AdoptsOnTheStoresTime: a load, and a save, adopt the store's
// records at the store's time (S3's Date header), as a save settles at it,
// not this host's.
func TestManager_AdoptsOnTheStoresTime(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	client := substrateS3At(t, storeTime)
	seed := newS3Store(ctx, client, "accrual-test", "team/", nil)
	_, tok, err := seed.Load()
	require.NoError(t, err)
	old := legacyRecord("old", "p", "STANDARD", gib, time.Now().Add(-time.Hour))
	require.NoError(t, seed.Save(LedgerState{Version: StoreVersion, Records: []CostRecord{old}}, tok))

	m := testManager(t, newS3Store(ctx, client, "accrual-test", "team/", nil), nil)
	e := entriesByID(t, m.AccrualLedger())[AccrualID(old)]
	assert.Equal(t, storeTime, e.Rate.PricedAt.UTC(), "the load's")

	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
	r, err := newS3Store(ctx, client, "accrual-test", "team/", nil).accrualStore().loadAccrual()
	require.NoError(t, err)
	stored, ok := entriesByID(t, r.ledger)[AccrualID(old)]
	require.True(t, ok, "the save stored the adoption")
	assert.Equal(t, storeTime, stored.Rate.PricedAt.UTC(), "the save's")
}

// countingPricingClient is a Price List that answers as listed does, or
// fails with err, and counts the lookups asked of it, by region. Its first
// lookup in a region of failOnce fails with that region's error.
type countingPricingClient struct {
	listed   regionalPricingClient
	err      error
	failOnce map[string]error

	mu    sync.Mutex
	asked map[string]int
}

func (c *countingPricingClient) GetProducts(ctx context.Context, in *pricing.GetProductsInput, opts ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	region := filterValue(in, "regionCode")
	c.mu.Lock()
	if c.asked == nil {
		c.asked = map[string]int{}
	}
	c.asked[region]++
	once, failing := c.failOnce[region]
	delete(c.failOnce, region)
	c.mu.Unlock()
	switch {
	case failing:
		return nil, once
	case c.err != nil:
		return nil, c.err
	}
	return c.listed.GetProducts(ctx, in, opts...)
}

// serverError is the error the SDK returns for a response with status and
// an error body of code.
func serverError(status int, code string) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
		Err:      &smithy.GenericAPIError{Code: code, Fault: smithy.FaultServer},
	}}
}

// sinceTheFailure makes pm's clock as far past its last failed lookup as
// after: the failure, and every price cached since, that much older.
func sinceTheFailure(pm *PricingManager, after time.Duration) {
	pm.failure.mu.Lock()
	if !pm.failure.at.IsZero() {
		pm.failure.at = pm.failure.at.Add(-after)
	}
	pm.failure.mu.Unlock()
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()
	for k, c := range pm.cache.data {
		c.Timestamp = c.Timestamp.Add(-after)
		pm.cache.data[k] = c
	}
}

// askedIn is how many lookups c was asked in regions.
func (c *countingPricingClient) askedIn(regions ...string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range slices.Compact(slices.Sorted(slices.Values(regions))) {
		n += c.asked[r]
	}
	return n
}

// storedEntries is the entries of the local accrual ledger at sibling, by id.
func storedEntries(t *testing.T, sibling string) map[string]AccrualEntry {
	t.Helper()
	return entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})
}

// TestManager_AdoptsAtThePriceListsRate: a save adopts a legacy record at
// the Price List's rate for its region and class when the Price List is on
// and answers, and as the table prices it when the Price List is off. When
// it doesn't answer, the record is stored all the same, as the table prices
// it, and marked provisional, for a later save to re-price (the #1768
// review, round 6: a record left for a later save had no entry in the store,
// so a release's trim or wipe of it lost it). A load, and a budget's save,
// adopt in memory from the table alone, and ask the Price List nothing: a
// command that only reads makes no lookup (round 4: each region and class
// could cost a load the Price List's 30 s timeout, every run).
func TestManager_AdoptsAtThePriceListsRate(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	old := legacyRecord("old", "p", "STANDARD", gib, time.Now().Add(-time.Hour))
	old.Region, old.Cost, old.OriginalCost = "sa-east-1", 0.5, 0.5
	for _, tt := range []struct {
		name        string
		client      *countingPricingClient
		source      string
		provisional bool
	}{
		{"it answers", &countingPricingClient{listed: regionalPricingClient{"sa-east-1": {"Standard": "0.0405"}}}, RateLive, false},
		{"it can't be reached", &countingPricingClient{err: errors.New("dial tcp: no route to host")}, RateRegional, true},
		{"it is off", nil, RateRegional, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, sibling := localTestStore(t)
			writeLegacyStore(t, store, LedgerState{Records: []CostRecord{old}})
			m := testManager(t, store, nil) // the Price List off while it is made
			if tt.client != nil {
				m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, tt.client
			}
			require.NoError(t, m.Reload())
			require.NoError(t, m.SetProjectBudget("q", 10, 10, 0.8, 0.8))
			assert.Equal(t, RateRegional, entriesByID(t, m.AccrualLedger())[AccrualID(old)].Rate.Source, "the view, from the table")
			if tt.client != nil {
				assert.Zero(t, tt.client.askedIn(old.Region), "a load, and a budget's save, ask the Price List nothing")
			}

			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
			e, stored := storedEntries(t, sibling)[AccrualID(old)]
			assert.True(t, stored, "stored by the save")
			assert.Equal(t, tt.source, e.Rate.Source, "the save's adoption")
			assert.Equal(t, tt.provisional, isProvisional(e), "provisional")
			if tt.source == RateLive {
				assert.InDelta(t, 0.0405, e.Rate.List, 1e-12)
			}
			assert.Equal(t, tt.source, entriesByID(t, m.AccrualLedger())[AccrualID(old)].Rate.Source, "the view after it")
		})
	}
}

// TestManager_StopsAskingAPriceListThatFails: once any lookup of a save has
// failed for a reason every other one shares, its adoption asks nothing
// more (the #1768 review, round 5: the breaker learnt only from adoption's
// own lookups, so a save against a black-holed Price List waited one more
// timeout after the upload's estimate had). A Price List that can't be
// reached, that throttles or fails the request (5xx), or that doesn't take
// the credentials (expired or unrecognized; round 7), leaves the records
// adopted provisionally, as the table prices them, for a later save to
// re-price (round 6); one that denies the credentials won't answer a later
// save either, so they are adopted for good, as the table prices them. A
// region the Price List doesn't list, or a query it rejects, fails for that
// lookup alone: the others are still asked, and adopted for good (the
// compat lane, at ee811fad: the emulator's NotFoundException for
// DEEP_ARCHIVE's service code was taken for a Price List that can't be
// reached, so no save stored those records' entries).
func TestManager_StopsAskingAPriceListThatFails(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	record := func(job, region, class string) CostRecord {
		r := legacyRecord(job, "p", class, gib, time.Now().Add(-time.Hour))
		r.Region, r.Cost, r.OriginalCost = region, 0.5, 0.5
		return r
	}
	twoRegions := []CostRecord{record("a", "sa-east-1", "STANDARD"), record("b", "eu-west-1", "GLACIER")}
	listed := regionalPricingClient{"sa-east-1": {"Standard": "0.0405"}, "eu-west-1": {"Amazon Glacier": "0.004"}}
	reset := errors.New("read tcp 10.0.0.2:51234->54.239.0.1:443: read: connection reset by peer")
	const later = "later"
	for _, tt := range []struct {
		name    string
		records []CostRecord
		client  *countingPricingClient
		asked   int
		sources []string // later is stored as the table prices it, provisional
	}{
		{"unreachable: the estimate's lookup failed", twoRegions, &countingPricingClient{err: errors.New("dial tcp 54.239.0.1:443: i/o timeout")},
			0, []string{later, later}},
		{"unreachable: adoption's first lookup failed", twoRegions, &countingPricingClient{listed: listed, failOnce: map[string]error{"sa-east-1": reset}},
			1, []string{later, later}},
		{"unreachable: throttled", twoRegions, &countingPricingClient{err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"}},
			0, []string{later, later}},
		{"unreachable: a server error", twoRegions, &countingPricingClient{err: serverError(503, "ServiceUnavailableException")},
			0, []string{later, later}},
		{"unreachable: expired credentials", twoRegions, &countingPricingClient{err: serverError(400, "ExpiredTokenException")},
			0, []string{later, later}},
		{"denied", twoRegions, &countingPricingClient{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: pricing:GetProducts"}},
			0, []string{RateRegional, RateRegional}},
		{"a query it rejects", twoRegions, &countingPricingClient{err: &smithy.GenericAPIError{Code: "NotFoundException", Message: "unknown ServiceCode AmazonS3"}},
			2, []string{RateRegional, RateRegional}},
		{"a region it doesn't list", []CostRecord{record("a", "ap-south-2", "STANDARD"), record("b", "sa-east-1", "STANDARD")},
			&countingPricingClient{listed: listed},
			2, []string{RateRegional, RateLive}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, sibling := localTestStore(t)
			writeLegacyStore(t, store, LedgerState{Records: tt.records})
			m := testManager(t, store, nil)
			m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, tt.client
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
			assert.Equal(t, tt.asked, tt.client.askedIn(tt.records[0].Region, tt.records[1].Region), "the lookups for the records adopted")
			stored := storedEntries(t, sibling)
			for i, r := range tt.records {
				e, ok := stored[AccrualID(r)]
				source, provisional := tt.sources[i], tt.sources[i] == later
				if provisional {
					source = RateRegional
				}
				assert.True(t, ok, "%s: stored", r.Region)
				assert.Equal(t, provisional, isProvisional(e), "%s: provisional", r.Region)
				assert.Equal(t, source, e.Rate.Source, r.Region)
			}
		})
	}
}

// TestPricingManager_StopsAskingAfterASharedFailure: once a lookup has
// failed for a reason every other one shares, liveStoragePrice asks
// nothing, for any region and class, until pricelist.FailureRetryAfter has
// passed since that failure, or a lookup has succeeded (the #1768 review,
// round 5: a failure cached for one region and class stopped every other's
// lookup, even once the Price List answered again, and for 15 minutes from
// that lookup, not from the failure). A cancelled command's lookup isn't
// a Price List that fails, and stops nothing.
func TestPricingManager_StopsAskingAfterASharedFailure(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	ctx := context.Background()
	newPM := func(c *countingPricingClient) *PricingManager {
		store, _ := localTestStore(t)
		pm := testManager(t, store, nil).pricingMgr
		pm.config.UseAWSPricingAPI, pm.pricingAPI = true, c
		return pm
	}
	listed := regionalPricingClient{
		"us-east-1": {"Standard": "0.023"},
		"sa-east-1": {"Standard": "0.0405"},
		"eu-west-1": {"Standard": "0.023"},
	}
	unreachable := errors.New("dial tcp 54.239.0.1:443: i/o timeout")

	t.Run("from the failure, for the window", func(t *testing.T) {
		c := &countingPricingClient{err: unreachable}
		pm := newPM(c)
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		assert.Equal(t, liveLater, answer, "unreachable: a later save")
		_, answer = pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, liveLater, answer)
		assert.Equal(t, 1, c.askedIn("sa-east-1", "eu-west-1"), "stopped by the first")

		sinceTheFailure(pm, pricelist.FailureRetryAfter-time.Minute)
		at := pm.failure.at
		pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, 1, c.askedIn("eu-west-1", "sa-east-1"), "still within the window")
		assert.Equal(t, at, pm.failure.at, "a lookup it stopped doesn't arm it again")

		sinceTheFailure(pm, 2*time.Minute)
		pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, 2, c.askedIn("eu-west-1", "sa-east-1"), "asked again once the window from the failure has passed")
	})

	t.Run("until a lookup succeeds", func(t *testing.T) {
		c := &countingPricingClient{listed: listed, failOnce: map[string]error{"sa-east-1": unreachable}}
		pm := newPM(c)
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		require.Equal(t, liveLater, answer)
		_, err := pm.getStoragePrice(ctx, config.StorageClassStandard, "us-east-1") // an upload's estimate, answered
		require.NoError(t, err)
		price, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, livePriced, answer, "the Price List answers again")
		assert.InDelta(t, 0.023, price, 1e-12)
		_, answer = pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		assert.Equal(t, liveLater, answer, "the failed lookup's own price is cached as failed")
		assert.Equal(t, 1, c.askedIn("sa-east-1"), "and isn't asked again yet")
	})

	t.Run("a price cached from the Price List stays its answer", func(t *testing.T) {
		c := &countingPricingClient{listed: listed, failOnce: map[string]error{"sa-east-1": unreachable}}
		pm := newPM(c)
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
		require.Equal(t, livePriced, answer)
		_, answer = pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		require.Equal(t, liveLater, answer, "a failure every lookup shares, after it")
		price, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
		assert.Equal(t, livePriced, answer, "the cached price, which the failure doesn't stop")
		assert.InDelta(t, 0.023, price, 1e-12)
		_, answer = pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, liveLater, answer, "one not cached is stopped")
		assert.Equal(t, 2, c.askedIn("us-east-1", "sa-east-1", "eu-west-1"), "the cached price isn't asked again")
	})

	t.Run("a price of 0 or below cached from the Price List is no price", func(t *testing.T) {
		// A price of 0 would make the entry free, erring low (the #1768
		// review, round 9: L3).
		for _, cached := range []float64{0, -0.01} {
			c := &countingPricingClient{listed: listed}
			pm := newPM(c)
			pm.setCachedPrice(storageCacheKey(config.StorageClassStandard, "sa-east-1"), cached, "aws_api")
			price, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
			assert.Equal(t, liveNone, answer, "cached %g", cached)
			assert.Zero(t, price, "cached %g", cached)
			assert.Zero(t, c.askedIn("sa-east-1"), "cached %g: not asked", cached)
		}
	})

	t.Run("denied", func(t *testing.T) {
		c := &countingPricingClient{err: &smithy.GenericAPIError{Code: "AccessDeniedException"}}
		pm := newPM(c)
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		assert.Equal(t, liveNone, answer, "denied: adopted now")
		_, answer = pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
		assert.Equal(t, liveNone, answer)
		assert.Equal(t, 1, c.askedIn("sa-east-1", "eu-west-1"))
	})

	t.Run("a cancelled command stops nothing", func(t *testing.T) {
		c := &countingPricingClient{listed: listed}
		pm := newPM(c)
		ended, cancel := context.WithCancel(ctx)
		cancel()
		_, err := pm.getStoragePrice(ended, config.StorageClassStandard, "us-east-1")
		require.NoError(t, err)
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		assert.Equal(t, livePriced, answer)
	})

	for _, tt := range []struct {
		name string
		err  error
		want liveAnswer
	}{
		{"a query it rejects stops nothing", &smithy.GenericAPIError{Code: "NotFoundException", Message: "unknown ServiceCode"}, liveNone},
		{"a bad parameter stops nothing", &smithy.GenericAPIError{Code: "InvalidParameterException"}, liveNone},
		{"throttled stops the rest", &smithy.GenericAPIError{Code: "ThrottlingException"}, liveLater},
		{"a 5xx stops the rest", serverError(500, "InternalErrorException"), liveLater},
		{"a 429 stops the rest", serverError(429, "TooManyRequests"), liveLater},
		{"an expired token stops the rest", serverError(400, "ExpiredTokenException"), liveLater},
		{"an unrecognized client stops the rest", serverError(403, "UnrecognizedClientException"), liveLater},
		{"an invalid signature stops the rest", serverError(403, "InvalidSignatureException"), liveLater},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &countingPricingClient{listed: listed, failOnce: map[string]error{"sa-east-1": tt.err}}
			pm := newPM(c)
			_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
			assert.Equal(t, tt.want, answer, "the failed lookup")
			price, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "eu-west-1")
			if tt.want == liveLater {
				assert.Equal(t, liveLater, answer, "stopped by a failure every lookup shares")
				assert.Equal(t, 1, c.askedIn("sa-east-1", "eu-west-1"))
				return
			}
			assert.Equal(t, livePriced, answer, "another lookup, asked")
			assert.InDelta(t, 0.023, price, 1e-12)
			assert.Equal(t, 2, c.askedIn("sa-east-1", "eu-west-1"))
		})
	}

	t.Run("the API off", func(t *testing.T) {
		c := &countingPricingClient{listed: listed}
		pm := newPM(c)
		pm.config.UseAWSPricingAPI = false
		_, answer := pm.liveStoragePrice(ctx, config.StorageClassStandard, "sa-east-1")
		assert.Equal(t, liveNone, answer)
		assert.Zero(t, c.askedIn("sa-east-1"))
	})
}

// TestManager_AsksAgainOnceThePriceListAnswers: a lookup that failed earlier
// in the process, for one region and class, stops no other's once a lookup
// has succeeded since: the upload's estimate, answered, shows the Price
// List answering again, and adoption asks for the other regions (the #1768
// review, round 5: the failure cached for one region and class tripped the
// breaker for every other, the Price List answering or not). The record
// whose lookup failed is stored provisional, its failure cached.
func TestManager_AsksAgainOnceThePriceListAnswers(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	record := func(job, region string) CostRecord {
		r := legacyRecord(job, "p", "STANDARD", gib, time.Now().Add(-time.Hour))
		r.Region, r.Cost, r.OriginalCost = region, 0.5, 0.5
		return r
	}
	failed, other := record("a", "sa-east-1"), record("b", "eu-west-1")
	store, sibling := localTestStore(t)
	writeLegacyStore(t, store, LedgerState{Records: []CostRecord{failed, other}})
	c := &countingPricingClient{
		listed:   regionalPricingClient{"us-east-1": {"Standard": "0.023"}, "sa-east-1": {"Standard": "0.0405"}, "eu-west-1": {"Standard": "0.024"}},
		failOnce: map[string]error{"sa-east-1": errors.New("dial tcp 54.239.0.1:443: i/o timeout")},
	}
	m := testManager(t, store, nil)
	m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, c
	_, err := m.pricingMgr.getStoragePrice(context.Background(), config.StorageClassStandard, "sa-east-1") // an earlier lookup, failed
	require.NoError(t, err)
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
	stored := storedEntries(t, sibling)
	assert.Equal(t, 1, c.askedIn("eu-west-1"), "the other region asked")
	assert.Equal(t, RateLive, stored[AccrualID(other)].Rate.Source)
	assert.True(t, isProvisional(stored[AccrualID(failed)]), "stored provisional, for a later save to re-price")
	assert.Equal(t, 1, c.askedIn("sa-east-1"), "its failure cached")
}

// recordedAt2446 is when a test that checks a record's first month
// (firstMonthList) dates the record (#2446), here and in
// TestAdoptLegacy_KeepsTheRecurringRate. firstMonthList is what an entry
// accrues from its start to a calendar month on, and adoption floors it at
// what the record cost against the lesser of it and a flat month (floor,
// #2455), so it books exactly the record's cost only where that span holds
// no more than a month of storage, and more where it holds more. Here the
// span is December's 31 days, then January's: a month. Dated by the wall
// clock, a record made in January or later, or in the hour before December,
// accrued more or less in that span than the record cost, and the tests
// failed.
var recordedAt2446 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// TestManager_RepricesAProvisionalAdoptionOnce: a record whose adoption
// lookup the network cut short is stored all the same, as the table prices
// it, and provisional (the #1768 review, round 6: left unadopted, it had no
// entry, and a release's trim or wipe lost it). The next save the Price List
// answers re-prices it at the Price List's price: the next process's, or
// this one's once the window has passed (round 5: the first save after an
// upgrade adopts the whole store, and one connection reset priced all of it
// by the table's rules, for good). It is re-priced once: a later save, the
// Price List's price changed, leaves it, and asks nothing for it.
func TestManager_RepricesAProvisionalAdoptionOnce(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	old := legacyRecord("old", "p", "STANDARD", gib, recordedAt2446.Add(-time.Hour))
	old.Region, old.Cost, old.OriginalCost = "sa-east-1", 0.5, 0.5
	listed := regionalPricingClient{"sa-east-1": {"Standard": "0.0405"}}
	reset := errors.New("read tcp 10.0.0.2:51234->54.239.0.1:443: read: connection reset by peer")
	for _, next := range []string{"the next process", "this process, after the window"} {
		t.Run(next, func(t *testing.T) {
			store, sibling := localTestStore(t)
			writeLegacyStore(t, store, LedgerState{Records: []CostRecord{old}})
			c := &countingPricingClient{listed: listed, failOnce: map[string]error{"sa-east-1": reset}}
			// Each manager saves on a clock pinned at recordedAt2446, the
			// record an hour old, as it was on the wall clock (#2446).
			m := testManager(t, store, nil)
			pinAccrualClock(t, m, recordedAt2446)
			m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, c
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up1", twoClassUsage[:1], "us-east-1", "up1", "p", nil))
			e, stored := storedEntries(t, sibling)[AccrualID(old)]
			require.True(t, stored, "stored by the save the Price List didn't answer")
			assert.True(t, isProvisional(e), "provisional")
			assert.Equal(t, RateRegional, e.Rate.Source, "as the table prices it")
			assert.Equal(t, RateRegional, entriesByID(t, m.AccrualLedger())[AccrualID(old)].Rate.Source, "the view")

			if next == "the next process" {
				m = testManager(t, store, nil)
				pinAccrualClock(t, m, recordedAt2446)
				m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, c
			} else {
				sinceTheFailure(m.pricingMgr, pricelist.FailureRetryAfter)
			}
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up2", twoClassUsage[:1], "us-east-1", "up2", "p", nil))
			e = storedEntries(t, sibling)[AccrualID(old)]
			assert.Equal(t, RateLive, e.Rate.Source, "re-priced at the Price List's price")
			assert.InDelta(t, 0.0405, e.Rate.List, 1e-12)
			assert.False(t, isProvisional(e), "no longer provisional")
			assert.InDelta(t, recordedList(old), firstMonthList(e), 1e-12, "its first month, the record's")

			dearer := &countingPricingClient{listed: regionalPricingClient{"sa-east-1": {"Standard": "0.05"}}}
			m = testManager(t, store, nil)
			pinAccrualClock(t, m, recordedAt2446)
			m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, dearer
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up3", twoClassUsage[:1], "us-east-1", "up3", "p", nil))
			again := storedEntries(t, sibling)[AccrualID(old)]
			assert.Equal(t, e.Rate, again.Rate, "re-priced once: a later price leaves it")
			assert.Equal(t, e.OneTime, again.OneTime)
			assert.Zero(t, dearer.askedIn("sa-east-1"), "nothing asked for it")
		})
	}
}

// TestManager_AsksThePriceListUnderTheCommandsContext: a save's adoption
// asks the Price List under the upload's context, on a local store as on S3
// (the #1768 review, round 4: a local store's lookup ran under
// context.Background()). That is the command's for the agent and a library
// caller, whose signal or deadline ends it; the CLI's upload covers only its
// run with its signal handler, so a Ctrl-C during the save ends the process.
// Once the context has ended, the save asks the Price List nothing, and
// adopts the record provisionally, as the table prices it; the next save
// re-prices it (round 5: a cancelled lookup stored it by the table's rules,
// for good; round 6: left unadopted, it had no entry for a release's trim
// to keep). A price the Price List gave, cached, is its answer all the same
// (round 8: the ended context was checked before the cache, and the record
// adopted provisionally).
func TestManager_AsksThePriceListUnderTheCommandsContext(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	old := legacyRecord("old", "p", "STANDARD", gib, time.Now().Add(-time.Hour))
	old.Region, old.Cost, old.OriginalCost = "sa-east-1", 0.5, 0.5
	for _, tt := range []struct {
		name   string
		ended  bool
		cached bool
		source string
	}{
		{"the command running", false, false, RateLive},
		{"the command ended", true, false, RateRegional},
		{"the command ended, its price cached", true, true, RateLive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, sibling := localTestStore(t)
			writeLegacyStore(t, store, LedgerState{Records: []CostRecord{old}})
			m := testManager(t, store, nil)
			c := &countingPricingClient{listed: regionalPricingClient{"sa-east-1": {"Standard": "0.0405"}}}
			m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, c
			if tt.cached {
				_, answer := m.pricingMgr.liveStoragePrice(context.Background(), config.StorageClassStandard, old.Region)
				require.Equal(t, livePriced, answer)
			}
			asked := c.askedIn(old.Region)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.ended {
				cancel()
			}
			require.NoError(t, m.RecordCompletedUploadByClass(ctx, "up", twoClassUsage[:1], "us-east-1", "up", "p", nil))
			e, stored := storedEntries(t, sibling)[AccrualID(old)]
			assert.True(t, stored)
			assert.Equal(t, tt.source, e.Rate.Source)
			assert.Equal(t, tt.source == RateRegional, isProvisional(e), "provisional once the command ended, unless its price was cached")
			if !tt.ended {
				return
			}
			assert.Equal(t, asked, c.askedIn(old.Region), "nothing asked once the command ended")
			if tt.cached {
				return
			}
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up2", twoClassUsage[:1], "us-east-1", "up2", "p", nil))
			e = storedEntries(t, sibling)[AccrualID(old)]
			assert.Equal(t, RateLive, e.Rate.Source, "the next save re-prices it")
			assert.False(t, isProvisional(e))
		})
	}
}

// TestManager_BoundsItsUnsavedEntries: a long-running process whose accrual
// saves keep failing keeps the latest entries, as many as the cap, and warns
// once; every upload's record is saved, for a later load to adopt.
func TestManager_BoundsItsUnsavedEntries(t *testing.T) {
	store, _ := localTestStore(t)
	var log bytes.Buffer
	m := testManager(t, store, &log)
	m.accrual.store = &flakyAccrualStore{accrualStore: m.accrual.store, fail: 100}
	m.accrual.pendingCap = 3
	for i := range 5 {
		job := fmt.Sprintf("up-%d", i)
		require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), job, twoClassUsage[:1], "us-east-1", job, "p", nil))
	}
	var kept []string
	for _, e := range m.accrual.pending {
		kept = append(kept, e.UploadID)
	}
	assert.Equal(t, []string{"up-2", "up-3", "up-4"}, kept, "the latest")
	assert.Equal(t, 1, strings.Count(log.String(), "keeps only the latest entries"), log.String())
	fresh, _, err := store.Load()
	require.NoError(t, err)
	assert.Len(t, fresh.Records, 5)
}

// conflictOnceStore refuses its first save as a conflict.
type conflictOnceStore struct {
	accrualStore
	done *atomic.Bool
}

func (s conflictOnceStore) saveAccrual(l AccrualLedger, tok Token) error {
	if s.done.CompareAndSwap(false, true) {
		return ErrBudgetStoreConflict
	}
	return s.accrualStore.saveAccrual(l, tok)
}

// TestAccrualBook_NeverAdoptsTheMirrorsLegacyLedger: a save never adopts a
// read of the legacy ledger the local mirror served (no token: S3 couldn't
// be reached): it is refused, and nothing is written. Its first attempt
// adopts the legacy save's state; one after a conflict reads the legacy
// ledger again, and is refused the same.
func TestAccrualBook_NeverAdoptsTheMirrorsLegacyLedger(t *testing.T) {
	r := legacyRecord("r", "p", "STANDARD", gib, day(2027, 1, 3))
	for name, saved := range map[string]*LedgerState{
		"with nothing saved": nil,
		"after a conflict":   {Records: []CostRecord{r}},
	} {
		t.Run(name, func(t *testing.T) {
			store, sibling := localTestStore(t)
			var reads int
			b := &accrualBook{
				store:  conflictOnceStore{accrualStore: store.accrualStore(), done: &atomic.Bool{}},
				pricer: accrualPricer{contract: pricelist.NewContract(nil)},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				wait:   noWait,
				readLegacy: func() (LedgerState, Token, error) {
					reads++
					return LedgerState{Records: []CostRecord{r}}, "", nil
				},
			}
			if saved == nil {
				b.store = store.accrualStore()
			}
			first, err := b.read()
			require.NoError(t, err)
			require.ErrorIs(t, b.save(context.Background(), first, nil, saved, nil), errAccrualFromMirror)
			assert.Equal(t, 1, reads)
			_, err = os.Stat(sibling)
			assert.ErrorIs(t, err, os.ErrNotExist, "nothing written")
		})
	}
}
