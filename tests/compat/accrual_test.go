//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// accrualObjects is the accrual ledger's part of s: the S3 objects under
// accrual/, or the files beside a local store's that are its accrual
// sibling's. The budget gate's reservations (reservationsKey) aren't the
// ledger's, though an S3 store keeps them under accrual/ too: a gate
// writes them whenever a cost budget or, since #2947, a volume quota
// applies, whether or not the ledger can be read.
func (s *budgetStore) accrualObjects(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for k, v := range s.snapshot(t) {
		if strings.Contains(k, "accrual") && k != s.reservationsKey() {
			out[k] = v
		}
	}
	return out
}

// reservationsKey is where s keeps the budget gate's reservations (#2880):
// a local store's sibling, or the S3 object accrual/v1/reservations.json.
func (s *budgetStore) reservationsKey() string {
	if s.kind == "local" {
		return "budgets.reservations.json"
	}
	return "accrual/v1/reservations.json"
}

// accrualKey is where s keeps the accrual document name: a local store's
// sibling, or the S3 object accrual/v1/name.
func (s *budgetStore) accrualKey(name string) string {
	if s.kind == "local" {
		return "budgets.accrual.json"
	}
	return "accrual/v1/" + name
}

// writeAccrual writes body as s's accrual document name (accrualKey).
func (s *budgetStore) writeAccrual(t *testing.T, name, body string) {
	t.Helper()
	key := s.accrualKey(name)
	if s.kind == "local" {
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(s.file), key), []byte(body), 0o600))
		return
	}
	_, err := s3Client().PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key), Body: strings.NewReader(body),
	})
	require.NoError(t, err)
}

// storedAccrual is every entry s's accrual ledger holds, parsed from its
// objects by id, failing t on an id stored twice, or on an object not of the
// format its entries take (wantFormat, #2306).
func (s *budgetStore) storedAccrual(t *testing.T) map[string]cost.AccrualEntry {
	t.Helper()
	out := map[string]cost.AccrualEntry{}
	for k, data := range s.accrualObjects(t) {
		if strings.HasSuffix(k, ".lock") {
			continue
		}
		var doc struct {
			Format  int                 `json:"format"`
			Entries []cost.AccrualEntry `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(data, &doc), k)
		format := 1
		for _, e := range doc.Entries {
			format = max(format, wantFormat(e))
		}
		require.Equal(t, format, doc.Format, k)
		for _, e := range doc.Entries {
			_, dup := out[e.ID]
			require.False(t, dup, "entry %s is stored twice", e.ID)
			out[e.ID] = e
		}
	}
	return out
}

// entriesByID is l's entries by id, failing t on an id twice.
func entriesByID(t *testing.T, l cost.AccrualLedger) map[string]cost.AccrualEntry {
	t.Helper()
	out := map[string]cost.AccrualEntry{}
	for _, e := range l.Entries {
		_, dup := out[e.ID]
		require.False(t, dup, "entry %s is in the ledger twice", e.ID)
		out[e.ID] = e
	}
	return out
}

// assertUnchanged checks s's accrual objects are byte-for-byte want, after
// what did.
func (s *budgetStore) assertUnchanged(t *testing.T, want map[string][]byte, did string) {
	t.Helper()
	got := s.accrualObjects(t)
	assert.True(t, maps.EqualFunc(want, got, bytes.Equal), "%s left every accrual object as it was; changed: %v", did, changedKeys(want, got))
}

// syncCycle runs bin's sync of a directory twice, the second after a change,
// recorded against project where bin's sync takes --project (v0.14.0's and
// v0.44.0's record no cost).
func (s *budgetStore) syncCycle(t *testing.T, bin, project string) {
	t.Helper()
	src := filepath.Join(s.work, "sync-src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("sync cycle\n"), 0o644))
	args := []string{"sync", src, fmt.Sprintf("s3://%s/sync", s.data), "--region", "us-east-1"}
	if strings.Contains(s.run(t, bin, "sync", "--help"), "--project") {
		args = append(args, "--project", project)
	}
	s.run(t, bin, args...)
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte(strings.Repeat("changed ", 100)), 0o644))
	s.run(t, bin, args...)
}

// assertEachRecordOnce checks that each record in s has one accrual entry,
// and nothing else does: this build's own records' entries are from the
// record, and every other record's is an adoption. ours holds the keys
// (budgetStore.records) of this build's records.
func assertEachRecordOnce(t *testing.T, entries map[string]cost.AccrualEntry, records map[string]cost.CostRecord, ours map[string]bool, msg string) {
	t.Helper()
	require.Len(t, entries, len(records), "%s: one entry a record, and no other", msg)
	for k, r := range records {
		e, ok := entries[cost.AccrualID(r)]
		if !assert.True(t, ok, "%s: record %s has an entry", msg, k) {
			continue
		}
		want := cost.AccrualAdopted
		if ours[k] {
			want = cost.AccrualFromRecord
		}
		assert.Equal(t, want, e.Origin, "%s: record %s", msg, k)
		assert.Equal(t, r.ProjectID, e.Project, "%s: record %s", msg, k)
	}
}

// TestOldBinaryLeavesTheAccrualLedger: a released binary's upload, sync
// cycle, budget set and budget remove leave every accrual object this build
// wrote byte-for-byte as it was (#1444 §2.6). This build's next load adopts
// each record the old binary wrote, once, and its next save stores that
// adoption, still one entry a record.
func TestOldBinaryLeavesTheAccrualLedger(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.seed(t)
		ledger := s.accrualObjects(t)
		require.NotEmpty(t, ledger, "this build wrote the accrual ledger, or the lane tests nothing")
		ours := map[string]bool{}
		for k := range s.records(t) {
			ours[k] = true
		}
		assertEachRecordOnce(t, s.storedAccrual(t), s.records(t), ours, "this build's seed")

		for _, step := range []struct {
			name string
			run  func()
		}{
			{"upload", func() { s.upload(t, old, "p") }},
			{"sync cycle", func() { s.syncCycle(t, old, "p") }},
			{"budget set", func() { s.run(t, old, "budget", "set", "q", "--cost", "10", "--volume", "10") }},
			{"budget remove", func() { s.run(t, old, "budget", "remove", "q") }},
		} {
			step.run()
			s.assertUnchanged(t, ledger, binName(old)+"'s "+step.name)
		}

		afterOld := s.records(t)
		require.Greater(t, len(afterOld), len(ours), "%s recorded its upload", binName(old))
		assertEachRecordOnce(t, entriesByID(t, s.manager(t).AccrualLedger()), afterOld, ours, "this build's load")
		s.assertUnchanged(t, ledger, "this build's load")

		s.upload(t, currentBin, "p")
		final := s.records(t)
		for k := range final {
			if _, ok := afterOld[k]; !ok {
				ours[k] = true
			}
		}
		assertEachRecordOnce(t, s.storedAccrual(t), final, ours, "this build's next save")
	})
}

// capRecords is every release's cap on the stored records (#246).
const capRecords = 10000

// TestOldBinaryTrimLeavesAccrualTotals: a store at the record cap, adopted
// by this build into the accrual ledger. A released binary's upload trims its
// oldest records, folding them into carried totals (v0.47.0 and later) or
// dropping them (before). It leaves every accrual object as it was, and this
// build's ledger keeps every entry and total: the trimmed records' entries
// still stand for them, so no carried entry counts them again (#1444 §2.4,
// §2.6).
func TestOldBinaryTrimLeavesAccrualTotals(t *testing.T) {
	forEachReleaseAndStore(t, func(t *testing.T, old string, s *budgetStore) {
		s.run(t, currentBin, "budget", "set", "p", "--cost", "100000", "--volume", "100000")
		m := s.manager(t)
		start := bulkStart()
		craftBulk(m, start, 0, capRecords)
		persist(t, m)

		records := s.records(t)
		require.Len(t, records, capRecords+1)
		stored := s.storedAccrual(t)
		require.Len(t, stored, capRecords+1, "this build adopted the store's records")
		was := s.manager(t).AccrualLedger()
		ledger := s.accrualObjects(t)

		s.upload(t, old, "p")
		s.assertUnchanged(t, ledger, binName(old)+"'s trim")
		trimmed := s.records(t)
		require.Less(t, len(trimmed), capRecords+2, "%s trimmed the store at the cap, or the case tests nothing", binName(old))
		t.Logf("%s trimmed %d records", binName(old), capRecords+2-len(trimmed))

		got := s.manager(t).AccrualLedger()
		gotByID, wasByID := entriesByID(t, got), entriesByID(t, was)
		kept := map[string]bool{}
		for _, r := range trimmed {
			kept[cost.AccrualID(r)] = true
		}
		// A release from v0.47.0 carries what it trims, and an older one drops
		// it: each trimmed record's entry is marked so, and stands for it.
		n := capRecords + 2 - len(trimmed)
		seen := got.Digests["p"].Carried
		left := cost.AccrualLeftGone
		if seen.Records > 0 {
			left = cost.AccrualLeftCarried
			assert.Equal(t, n, seen.Records, "the digest holds the carried totals %s left", binName(old))
		}
		var added []string
		marked := 0
		for id, e := range gotByID {
			w, ok := wasByID[id]
			if !ok {
				added = append(added, id)
				continue
			}
			if !kept[id] {
				assert.Equal(t, left, e.Left, "entry %s, whose record %s trimmed", id, binName(old))
				e.Left = ""
				marked++
			}
			assert.Equal(t, mustJSON(t, w), mustJSON(t, e), "entry %s", id)
		}
		assert.Equal(t, n, marked, "each trimmed record's entry is marked, and no other")
		require.Len(t, added, 1, "one entry more, %s's upload's: no carried entry counts a trimmed record again", binName(old))
		assert.Equal(t, cost.AccrualAdopted, gotByID[added[0]].Origin)
		assert.Len(t, gotByID, len(wasByID)+1, "every entry is kept")
		withoutCarried := func(ds map[string]cost.AccrualDigest) map[string]cost.AccrualDigest {
			out := maps.Clone(ds)
			for p, d := range out {
				d.Carried = cost.AccrualSeen{}
				out[p] = d
			}
			return out
		}
		assert.JSONEq(t, mustJSON(t, withoutCarried(was.Digests)), mustJSON(t, withoutCarried(got.Digests)), "the digests are as they were, but for the carried totals")

		// This build's next save stores the adoption; the totals before the
		// trim, less what was recorded since, hold.
		s.upload(t, currentBin, "p")
		after := s.manager(t).AccrualLedger()
		since := map[string]bool{}
		for id := range entriesByID(t, after) {
			if _, ok := wasByID[id]; !ok {
				since[id] = true
			}
		}
		require.Len(t, since, 2, "the old binary's upload and this build's")
		now := time.Now().UTC()
		boundary := cost.SettlementBoundary(now)
		for _, w := range [][2]time.Time{
			{start.AddDate(0, -1, 0), now.AddDate(0, 2, 0)},
			{boundary.AddDate(0, -1, 0), boundary},
			{boundary, now.AddDate(0, 1, 0)},
		} {
			want, have := was.TotalCost(w[0], w[1]), without(after, since).TotalCost(w[0], w[1])
			assert.Positive(t, want.Storage.ListCost, "window from %s accrues", w[0].Format(time.DateOnly))
			assertSameCost(t, want, have, "window from "+w[0].Format(time.DateOnly))
		}
	})
}

// bulkStart is when craftBulk's records start: half-hourly from then to
// now, capRecords of them reach back seven months, so most of their accrual
// is settled into the digest.
func bulkStart() time.Time {
	return time.Now().UTC().Add(-capRecords * 30 * time.Minute).Truncate(time.Second)
}

// craftBulk records n uploads of 1 GiB in project p, in m's memory only, the
// i-th half an hour after start for i from from, in three classes, one a
// minimum duration's, each an operation of its own.
func craftBulk(m *cost.Manager, start time.Time, from, n int) {
	classes := []string{"STANDARD", "STANDARD_IA", "DEEP_ARCHIVE"}
	for i := from; i < from+n; i++ {
		job := fmt.Sprintf("bulk-%05d", i)
		m.GetReporter().RecordCost(cost.CostRecord{
			Timestamp: start.Add(time.Duration(i) * 30 * time.Minute), Operation: "upload", Service: "s3", Region: "us-east-1",
			StorageClass: classes[i%len(classes)], SizeBytes: gib, SizeGB: 1, Cost: 0.01, OriginalCost: 0.01,
			Currency: "USD", FileName: job, JobID: job, ProjectID: "p", OperationID: "op-" + job,
		})
	}
}

// setObjects writes objects into s, by key as snapshot has them.
func (s *budgetStore) setObjects(t *testing.T, objects map[string][]byte) {
	t.Helper()
	for k, v := range objects {
		if s.kind == "local" {
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(s.file), k), v, 0o600))
			continue
		}
		_, err := s3Client().PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + k), Body: bytes.NewReader(v),
		})
		require.NoError(t, err)
	}
}

// legacyObjects is s's legacy ledger: every object in s (snapshot) but the
// accrual ledger's and the locks.
func (s *budgetStore) legacyObjects(t *testing.T) map[string][]byte {
	t.Helper()
	out := s.snapshot(t)
	maps.DeleteFunc(out, func(k string, _ []byte) bool {
		return strings.Contains(k, "accrual") || strings.HasSuffix(k, ".lock")
	})
	return out
}

// restoreLegacy puts s's legacy ledger back as objects (legacyObjects) had
// it, as restoring a backup of it does: each object written back, and any
// written since removed. The accrual ledger is left as it is.
func (s *budgetStore) restoreLegacy(t *testing.T, objects map[string][]byte) {
	t.Helper()
	for k := range s.legacyObjects(t) {
		if _, ok := objects[k]; ok {
			continue
		}
		if s.kind == "local" {
			require.NoError(t, os.Remove(filepath.Join(filepath.Dir(s.file), k)))
			continue
		}
		_, err := s3Client().DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + k)})
		require.NoError(t, err)
	}
	s.setObjects(t, objects)
}

// sizeOf is the size of project's records.
func sizeOf(records map[string]cost.CostRecord, project string) int64 {
	var n int64
	for _, r := range records {
		if r.ProjectID == project {
			n += r.SizeBytes
		}
	}
	return n
}

// rawOf is the raw size project's entries stand for.
func rawOf(entries map[string]cost.AccrualEntry, project string) int64 {
	var n int64
	for _, e := range entries {
		if e.Project == project {
			n += e.RawBytes
		}
	}
	return n
}

// assertEachOfOnce checks that the ledger s stores, and this build's next
// load's view of it, stand for each of project's records in every once.
func (s *budgetStore) assertEachOfOnce(t *testing.T, every map[string]cost.CostRecord, project, after string) {
	t.Helper()
	want := sizeOf(every, project)
	assert.Equal(t, want, rawOf(s.storedAccrual(t), project), "after %s, the stored ledger: every record of %s once", after, project)
	assert.Equal(t, want, rawOf(entriesByID(t, s.manager(t).AccrualLedger()), project), "after %s, this build's view: every record of %s once", after, project)
}

// TestOldBinariesTrimWipeAndTrimAgain: a store at the record cap. Its two
// oldest records have entries; the rest were recorded while this build
// couldn't read the ledger, so they have none. v0.51.1 trims the oldest into
// the carried totals; v0.44.0 then saves, dropping the totals and trimming
// the next by dropping it; v0.51.1 trims again, carrying a record no entry
// stands for, the totals starting from nothing. This build then stands for
// every record once: the dropped one by its entry, the one carried last by a
// carried entry (the #1768 review, case b, on released binaries). Its own
// upload trims once more and saves, and the ledger it stores still does.
//
// So it does with the AWS Price List answering this build (the emulator
// prices STANDARD and STANDARD_IA, and answers DEEP_ARCHIVE's query with a
// NotFoundException: priced for good), and with it not answering at all (its
// endpoint refuses the connection): every adoption is then provisional, and
// stored all the same, so the records a release then trims or wipes keep
// their entries (the #1768 review, round 6: left for a later save, they had
// none, and this build's save stored 2/3 of the records' bytes).
func TestOldBinariesTrimWipeAndTrimAgain(t *testing.T) {
	newer, older := releasedBinary(t, "v0.51.1"), releasedBinary(t, "v0.44.0")
	refused := closedEndpoint(t)
	for _, kind := range []string{"local", "s3"} {
		for _, priceList := range []string{"answering", "not answering"} {
			t.Run(kind+"/"+priceList, func(t *testing.T) {
				s := newBudgetStore(t, kind)
				if priceList == "not answering" {
					s.extraEnv = map[string]string{"AWS_ENDPOINT_URL_PRICING": refused}
				}
				s.run(t, currentBin, "budget", "set", "p", "--cost", "100000", "--volume", "100000")
				start := bulkStart()
				m := s.manager(t)
				craftBulk(m, start, 0, 2)
				persist(t, m)
				ledger := s.accrualObjects(t)
				require.NotEmpty(t, ledger)

				unreadable := map[string][]byte{}
				for k := range ledger {
					if !strings.HasSuffix(k, ".lock") {
						unreadable[k] = []byte(`{"format": 1, "entries": [`)
					}
				}
				s.setObjects(t, unreadable)
				m = s.manager(t)
				craftBulk(m, start, 2, capRecords-4)
				persist(t, m)
				s.setObjects(t, ledger)

				every := s.records(t)
				require.Len(t, every, capRecords, "at the cap, none trimmed yet")
				for _, bin := range []string{newer, older, newer} {
					s.upload(t, bin, "p")
					maps.Copy(every, s.records(t))
				}
				require.Len(t, s.records(t), capRecords, "each upload trimmed one")
				require.Len(t, every, capRecords+3)
				assert.Equal(t, sizeOf(every, "p"), rawOf(entriesByID(t, s.manager(t).AccrualLedger()), "p"),
					"every record of p once, the trimmed and the dropped")

				s.upload(t, currentBin, "p")
				maps.Copy(every, s.records(t))
				require.Len(t, every, capRecords+4)
				require.Len(t, s.records(t), capRecords, "this build's upload trimmed one")
				s.assertEachOfOnce(t, every, "p", "this build's trim and save")
				provisional := 0
				for _, e := range s.storedAccrual(t) {
					if e.Provisional != nil {
						provisional++
					}
				}
				if priceList == "answering" {
					assert.Zero(t, provisional, "every adoption priced for good")
				} else {
					assert.Greater(t, provisional, capRecords/2, "the adoptions the Price List didn't answer, provisional")
				}
			})
		}
	}
}

// closedEndpoint is a local URL nothing listens on, which refuses every
// connection: an AWS Price List that doesn't answer.
func closedEndpoint(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	url := "http://" + ln.Addr().String()
	require.NoError(t, ln.Close())
	return url
}

// TestOldBinaryBringsBackWhatWasTrimmed: a store at the record cap, each
// record with an entry. This build's upload trims the two oldest into the
// carried totals, marking their entries so. v0.14.0's save of a snapshot
// from before that writes it whole: the two are back, and the totals gone
// (the #1768 review, round 3), as restoring a backup of the store does; the
// store is put back so, and v0.14.0 then uploads, dropping the oldest at its
// cap. This build's upload trims the next, which it had trimmed before, into
// totals that start again: its entry stands for it, and no carried entry
// counts it again. The ledger this build's save stores, and its next view,
// stand for each record once.
func TestOldBinaryBringsBackWhatWasTrimmed(t *testing.T) {
	v014 := releasedBinary(t, "v0.14.0")
	for _, kind := range []string{"local", "s3"} {
		t.Run(kind, func(t *testing.T) {
			s := newBudgetStore(t, kind)
			s.run(t, currentBin, "budget", "set", "p", "--cost", "100000", "--volume", "100000")
			m := s.manager(t)
			craftBulk(m, bulkStart(), 0, capRecords-1)
			persist(t, m)
			every := s.records(t)
			require.Len(t, every, capRecords, "at the cap")
			require.Len(t, s.storedAccrual(t), capRecords, "each record with an entry")
			before := s.legacyObjects(t)

			require.NoError(t, s.manager(t).RecordCompletedUploadByClass(context.Background(), "trims", twoClasses, "us-east-1", "trims", "p", nil))
			maps.Copy(every, s.records(t))
			require.Len(t, every, capRecords+2, "this build trimmed two")
			carried := 0
			for _, e := range s.storedAccrual(t) {
				if e.Left == cost.AccrualLeftCarried {
					carried++
				}
			}
			require.Equal(t, 2, carried, "the trimmed records' entries are marked, or the case tests nothing")

			s.restoreLegacy(t, before)
			s.upload(t, v014, "p")
			maps.Copy(every, s.records(t))
			require.Len(t, every, capRecords+3)
			require.Len(t, s.records(t), capRecords, "v0.14.0 dropped one at its cap")

			s.upload(t, currentBin, "p")
			maps.Copy(every, s.records(t))
			require.Len(t, every, capRecords+4)
			require.Len(t, s.records(t), capRecords, "this build trimmed one")
			s.assertEachOfOnce(t, every, "p", "this build's trim and save")
		})
	}
}

// without is l without the entries ids holds.
func without(l cost.AccrualLedger, ids map[string]bool) cost.AccrualLedger {
	var kept []cost.AccrualEntry
	for _, e := range l.Entries {
		if !ids[e.ID] {
			kept = append(kept, e)
		}
	}
	l.Entries = kept
	return l
}

// assertSameCost checks two accrual costs agree, list and net.
func assertSameCost(t *testing.T, want, got cost.AccrualCost, msg string) {
	t.Helper()
	for _, c := range []struct {
		name      string
		want, got float64
	}{
		{"storage list", want.Storage.ListCost, got.Storage.ListCost},
		{"storage net", want.Storage.NetCost, got.Storage.NetCost},
		{"requests list", want.Requests.ListCost, got.Requests.ListCost},
		{"requests net", want.Requests.NetCost, got.Requests.NetCost},
		{"early deletion list", want.EarlyDeletion.ListCost, got.EarlyDeletion.ListCost},
		{"early deletion net", want.EarlyDeletion.NetCost, got.EarlyDeletion.NetCost},
	} {
		assert.InDelta(t, c.want, c.got, 1e-9*max(1, c.want), "%s: %s", msg, c.name)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

// TestThisBuildLeavesALedgerItCantRead: an accrual document of a newer
// format, or one that doesn't parse, is never rewritten by this build: it is
// kept byte-for-byte, for the binary that wrote it or for diagnosis. This
// build's commands warn, naming the document. A cost budget is enforced on
// the ledger (#1444's PR 7, #1475), so an upload one applies to is refused,
// naming why and --ignore-budget, and records nothing. With --ignore-budget,
// or under a volume quota alone, the upload records on the store's records,
// and `budget status` reports them.
func TestThisBuildLeavesALedgerItCantRead(t *testing.T) {
	for _, kind := range []string{"local", "s3"} {
		for _, tt := range []struct {
			name, object, body, warn string
		}{
			{"a newer format", "meta.json", `{"format": 3, "entries": "a shape this build doesn't know"}`, "a newer cargoship wrote the accrual ledger"},
			{"unparseable", "shard-00.json", `{"format": 1, "entries": [`, "the accrual ledger can't be read"},
		} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				s := newBudgetStore(t, kind)
				s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
				s.run(t, currentBin, "budget", "set", "v", "--volume", "1000")
				s.writeAccrual(t, tt.object, tt.body)
				ledger := s.accrualObjects(t)
				require.Equal(t, tt.body, string(ledger[s.accrualKey(tt.object)]))

				out, _, _, err := s.tryUpload(t, currentBin, "p")
				require.Error(t, err, "a cost budget can't be enforced on a ledger this build can't use, so the upload is refused:\n%s", out)
				for _, want := range []string{tt.warn, s.accrualKey(tt.object), "refusing: the cost budget can't be enforced", "--ignore-budget"} {
					assert.Contains(t, out, want)
				}
				s.assertUnchanged(t, ledger, "this build's refused upload")
				require.Empty(t, s.records(t), "the refused upload recorded nothing")

				for project, args := range map[string][]string{"p": {"--ignore-budget"}, "v": nil} {
					out := s.upload(t, currentBin, project, args...)
					assert.Contains(t, out, tt.warn, project)
					assert.Contains(t, out, s.accrualKey(tt.object), "%s: the warning names the document", project)
				}
				s.assertUnchanged(t, ledger, "this build's uploads")
				require.Len(t, s.records(t), 2, "each upload recorded its record")
				// #2947: v's volume quota, which refuses nothing for the
				// ledger, reserved its upload beside it, and the record
				// released the reservation.
				reservations, ok := s.snapshot(t)[s.reservationsKey()]
				require.True(t, ok, "v's gate reserved its upload")
				var doc struct {
					Reservations []json.RawMessage `json:"reservations"`
				}
				require.NoError(t, json.Unmarshal(reservations, &doc))
				assert.Empty(t, doc.Reservations, "its record released it")

				status := s.run(t, currentBin, "budget", "status", "p", "--json")
				assert.Contains(t, status, tt.warn, "every command that loads the store warns")
				var st budgetStatus
				require.NoError(t, decodeJSON(status, &st))
				assert.Positive(t, st.CurrentSpend, "budgets are kept on the records")
				s.assertUnchanged(t, ledger, "this build's budget status")
			})
		}
	}
}
