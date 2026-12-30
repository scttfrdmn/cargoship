//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// wantFormat is the format of the accrual document e makes (#2306): 2 for
// an entry whose data was stored before its record, a resumed upload's or,
// since #3011, any upload's whose run's first store is known, or one that
// records its small objects in a class that bills each object under 128 KB
// at 128 KB, which a build of format 1 would bill low without them; 3 for
// an entry a reconcile opened at its snapshot and dated before it, an
// adoption (#3011's review, round 2), a move, or, since #3065, an
// --attribute entry, which a build of format 2 refuses, a balance's from its
// first store (#3083), or a continuation of an entry a listing opened
// (#3088's review, round 7), which a build of format 2 would close on a
// deletion dated before that listing; 1 for any other.
func wantFormat(e cost.AccrualEntry) int {
	if e.Resumed != nil && (e.Origin == cost.AccrualReconciled || e.Origin == cost.AccrualByHand && e.Hand.Op == cost.HandAttribute) {
		return 3
	}
	if e.Resumed != nil && e.Origin == cost.AccrualRebalanced { // #3083: a balance's from its first store
		return 3
	}
	if e.Origin == cost.AccrualByHand && e.Hand.ContinuesListed {
		return 3
	}
	if e.Resumed != nil || e.Small != nil && pricingfallback.MinBillableObjectBytes(e.Class) == pricingfallback.SmallObjectBytes {
		return 2
	}
	return 1
}

// corrections is, by entry id, what each of entries records of its small
// objects (#2198) and of its interrupted runs (#2199), as JSON, for the
// entries that record either.
func corrections(t *testing.T, entries map[string]cost.AccrualEntry) map[string]string {
	t.Helper()
	out := map[string]string{}
	for id, e := range entries {
		if e.Small == nil && e.Resumed == nil {
			continue
		}
		data, err := json.Marshal(struct {
			Small   *pricingfallback.SmallObjects `json:"small_objects"`
			Resumed *cost.AccrualResumed          `json:"resumed"`
		}{e.Small, e.Resumed})
		require.NoError(t, err)
		out[id] = string(data)
	}
	return out
}

// TestLedgerReleaseFailsClosedOnSmallObjectsOrResumed pins #2306 against
// the released binaries that read and write the accrual ledger in format 1
// (ledgerReleases). This build records an upload with its small objects and
// a resume's record of what its interrupted runs stored, which v0.53.0 kept
// in format-1 documents, and which v0.52.2's save erased for good: v0.53.0
// then billed both low. They are in format-2 documents now, so neither
// release reads or writes the ledger: its upload a cost budget applies to is
// refused, naming the newer cargoship; with --ignore-budget, or under a
// volume quota alone, it records its upload on the store's records only.
// Every accrual object is left byte-for-byte as it was, and this build's
// next save adopts the release's records and keeps both corrections.
func TestLedgerReleaseFailsClosedOnSmallObjectsOrResumed(t *testing.T) {
	for _, version := range ledgerReleases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					s.run(t, currentBin, "budget", "set", "v", "--volume", "1000")

					sizes := slices.Concat(slices.Repeat([]int64{4 << 10}, 40), slices.Repeat([]int64{1 << 20}, 4))
					var size int64
					for _, n := range sizes {
						size += n
					}
					small := pricingfallback.SmallObjectsOf(sizes...)
					ctx := context.Background()
					m := s.manager(t)
					require.NoError(t, m.RecordCompletedUploadByClass(ctx, "small", []cost.ClassUsage{{
						StorageClass: config.StorageClassStandardIA, SizeBytes: size, StoredBytes: size, Objects: int64(len(sizes)),
						Small: &small, Location: fmt.Sprintf("s3://%s/small", s.data),
					}}, "us-east-1", "small", "p", nil))
					require.NoError(t, m.RecordCompletedUploadByClass(ctx, "resumed", []cost.ClassUsage{{
						StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, StoredBytes: 10 * gib, Objects: 100,
						Location: fmt.Sprintf("s3://%s/resumed", s.data),
						Resumed:  &cost.ResumedUsage{Since: time.Now().UTC().Add(-48 * time.Hour), Bytes: 4 * gib, Objects: 40},
					}}, "us-east-1", "resumed", "p", nil))
					want := corrections(t, s.storedAccrual(t))
					require.Len(t, want, 2, "this build stored both corrections, or the case tests nothing")
					ledger := s.accrualObjects(t)

					refusedOut, _, _, refused := s.tryUpload(t, old, "p")
					for project, args := range map[string][]string{"p": {"--ignore-budget"}, "v": nil} {
						out := s.upload(t, old, project, args...)
						assert.Contains(t, out, "a newer cargoship wrote the accrual ledger", "%s, %s: it warns", binName(old), project)
					}
					assert.Equal(t, want, corrections(t, s.storedAccrual(t)), "%s erased neither correction", binName(old))
					s.assertUnchanged(t, ledger, binName(old)+"'s uploads")
					if assert.Error(t, refused, "%s can't enforce the cost budget on a ledger it can't read, so its upload is refused:\n%s", binName(old), refusedOut) {
						assert.Contains(t, refusedOut, "a newer cargoship wrote the accrual ledger")
						assert.Contains(t, refusedOut, "--ignore-budget")
					}

					records := s.records(t)
					require.Len(t, records, 4, "this build's two records and the release's two")
					s.upload(t, currentBin, "p")
					stored := s.storedAccrual(t)
					got := corrections(t, stored)
					for id, c := range want {
						assert.Equal(t, c, got[id], "entry %s keeps its correction through this build's save", id)
					}
					adopted := 0
					for _, e := range stored {
						if e.Origin == cost.AccrualAdopted {
							adopted++
						}
					}
					assert.Equal(t, 2, adopted, "this build's save adopts the release's two records, once each")
					assert.Len(t, stored, len(s.records(t)), "one entry a record")
				})
			}
		})
	}
}

// TestLedgerReleaseRefusesAStandardUploadsFirstStore pins #3011 against the
// releases that read and write the accrual ledger in format 1
// (ledgerReleases). Before it, a STANDARD ledger with no entry a build of
// format 1 would bill low without what it doesn't know stayed format 1, and
// those releases shared it (#2306's review). This build's CLI upload, of
// STANDARD, now books its run's storage from its first store, before its
// record (AccrualEntry.Resumed). A build of format 1 would erase that and
// take the record to have been made at the first store, which moves its
// requests and budget reconcile's --min-age there, so the document is
// format 2, and neither release reads or writes it: its upload a cost
// budget applies to is refused, naming the newer cargoship; with
// --ignore-budget it records its upload on the store's records only. Every
// accrual object is left byte-for-byte as it was, and this build's next
// save adopts the release's record. v0.52.x and v0.53.0 no longer share a
// ledger this build writes; they are to be upgraded.
func TestLedgerReleaseRefusesAStandardUploadsFirstStore(t *testing.T) {
	for _, version := range ledgerReleases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					s.upload(t, currentBin, "p")
					stored := s.storedAccrual(t) // each object of its format, or it fails
					require.Len(t, stored, 1)
					for _, e := range stored {
						require.Equal(t, config.StorageClassStandard, e.Class)
						require.NotNil(t, e.Resumed, "this build's upload booked its run from its first store, or the case tests nothing")
						assert.True(t, e.Start.Before(e.Resumed.At), "from before its record")
						assert.Equal(t, 2, wantFormat(e))
					}
					ledger := s.accrualObjects(t)

					refusedOut, _, _, refused := s.tryUpload(t, old, "p")
					if assert.Error(t, refused, "%s can't enforce the cost budget on a ledger it can't read, so its upload is refused:\n%s", binName(old), refusedOut) {
						assert.Contains(t, refusedOut, "a newer cargoship wrote the accrual ledger")
						assert.Contains(t, refusedOut, "--ignore-budget")
					}
					out := s.upload(t, old, "p", "--ignore-budget")
					assert.Contains(t, out, "a newer cargoship wrote the accrual ledger", "%s warns", binName(old))
					s.assertUnchanged(t, ledger, binName(old)+"'s uploads")
					require.Len(t, s.records(t), 2, "this build's record and the release's")

					s.upload(t, currentBin, "p")
					stored = s.storedAccrual(t)
					adopted := 0
					for _, e := range stored {
						if e.Origin == cost.AccrualAdopted {
							adopted++
						}
					}
					assert.Equal(t, 1, adopted, "this build's save adopts the release's record, once")
					assert.Len(t, stored, len(s.records(t)), "one entry a record")
				})
			}
		})
	}
}

// TestLedgerReleaseRefusesAnAdoptionDatedBeforeItsSnapshot pins #3011's
// review, round 2, against the releases that read and write the accrual
// ledger in format 2 (format2Releases). This build's budget reconcile
// --adopt dates data no entry of its upload counted from its earliest
// object's LastModified, and records that it opened the entry at the
// snapshot (AccrualEntry.Resumed on an entry reconcile opened). Those
// releases refuse Resumed on such an entry, and read an entry reconcile
// opened as opened at its start, which would close it from a listing or a
// deletion made before it was opened, so the document is format 3, and
// neither release reads or writes it: its upload a cost budget applies to
// is refused, naming the newer cargoship; with --ignore-budget it records
// its upload on the store's records only. Every accrual object is left
// byte-for-byte as it was, and this build's next save adopts the release's
// record.
func TestLedgerReleaseRefusesAnAdoptionDatedBeforeItsSnapshot(t *testing.T) {
	for _, version := range format2Releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					// Data no entry in s counts: uploaded against another store.
					s.extraEnv = map[string]string{"CARGOSHIP_BUDGET_STORE": filepath.Join(t.TempDir(), "elsewhere", "budgets.json")}
					s.upload(t, currentBin, "p")
					s.extraEnv = nil
					location := fmt.Sprintf("s3://%s/up-%d", s.data, s.uploads)
					// A later second than the upload's objects: the emulator dates
					// them to the second, and the snapshot is after them.
					time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond)))
					out := s.run(t, currentBin, "budget", "reconcile", "p", "--json", "--min-age", "0s", "--region", "us-east-1",
						"--location", location, "--adopt", "--apply")
					var rep cost.ReconcileReport
					require.NoError(t, decodeJSON(out, &rep), out)
					require.Len(t, rep.Changes, 1, out)
					require.Equal(t, cost.ReconcileAdopted, rep.Changes[0].Code, out)
					stored := s.storedAccrual(t) // each object of its format, or it fails
					require.Len(t, stored, 1)
					for _, e := range stored {
						require.Equal(t, cost.AccrualReconciled, e.Origin)
						require.NotNil(t, e.Resumed, "this build dated the adoption before its snapshot, or the case tests nothing")
						assert.True(t, e.Start.Before(e.Resumed.At), "from its objects' LastModified, before the snapshot")
						assert.Equal(t, 3, wantFormat(e))
					}
					s.assertReleaseLeavesAFormat3Ledger(t, old)
				})
			}
		})
	}
}

// assertReleaseLeavesAFormat3Ledger checks old, a release that reads and
// writes the accrual ledger in format 2, leaves s's, which is format 3, as
// it is: its upload a cost budget applies to is refused, naming the newer
// cargoship and --ignore-budget; with --ignore-budget it records its upload
// on the store's records only, and leaves every accrual object
// byte-for-byte as it was; and this build's next upload adopts the
// release's record, once, beside its own entry.
func (s *budgetStore) assertReleaseLeavesAFormat3Ledger(t *testing.T, old string) {
	t.Helper()
	adoptedIn := func(stored map[string]cost.AccrualEntry) int {
		n := 0
		for _, e := range stored {
			if e.Origin == cost.AccrualAdopted {
				n++
			}
		}
		return n
	}
	ledger := s.accrualObjects(t)
	stored := s.storedAccrual(t)
	entries, adopted, records := len(stored), adoptedIn(stored), len(s.records(t))

	refusedOut, _, _, refused := s.tryUpload(t, old, "p")
	if assert.Error(t, refused, "%s can't enforce the cost budget on a ledger it can't read, so its upload is refused:\n%s", binName(old), refusedOut) {
		assert.Contains(t, refusedOut, "a newer cargoship wrote the accrual ledger")
		assert.Contains(t, refusedOut, "--ignore-budget")
	}
	out := s.upload(t, old, "p", "--ignore-budget")
	assert.Contains(t, out, "a newer cargoship wrote the accrual ledger", "%s warns", binName(old))
	s.assertUnchanged(t, ledger, binName(old)+"'s uploads")
	require.Len(t, s.records(t), records+1, "the release's record")

	s.upload(t, currentBin, "p")
	stored = s.storedAccrual(t)
	assert.Equal(t, adopted+1, adoptedIn(stored), "this build's save adopts the release's record, once")
	assert.Len(t, stored, entries+2, "the release's record's entry, and this build's upload's")
}

// TestLedgerReleaseRefusesAnAttributionDatedBeforeItsSnapshot pins #3065
// against the releases that read and write the accrual ledger in format 2
// (format2Releases). This build's budget reconcile --attribute opens data
// counted by no project's budget from TIME, when the copy was made, which is
// before the snapshot, and records that it opened the entry at the snapshot
// (AccrualEntry.Resumed on an --attribute entry). Those releases read an
// --attribute entry as opened at its start, which would close it from a
// listing or a deletion made before it was opened, so the document is format
// 3, and neither release reads or writes it, as for an adoption dated before
// its snapshot. Until the attribution the ledger is format 2: nothing else
// of the case makes it 3.
//
// Data is counted by no project's budget where it may be a copy of what
// entries of more than one project stood for: here, p's upload, copied
// elsewhere, then grown where it was, which a reconcile counts, so the
// ledger knows its data there was written after the copy; then
// re-attributed to q, and deleted where it was, which closes q's entry.
func TestLedgerReleaseRefusesAnAttributionDatedBeforeItsSnapshot(t *testing.T) {
	for _, version := range format2Releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					s.upload(t, currentBin, "p")
					from, to := fmt.Sprintf("up-%d", s.uploads), "copied"
					fromLoc, toLoc := "s3://"+s.data+"/"+from, "s3://"+s.data+"/"+to
					var upload string
					for _, e := range s.storedAccrual(t) {
						upload = e.UploadID
					}
					require.NotEmpty(t, upload)

					nextSecond() // the copy is dated after the upload's objects
					s.copyData(t, from, to)
					nextSecond()
					_, err := s3Client().PutObject(context.Background(), &s3.PutObjectInput{
						Bucket: aws.String(s.data), Key: aws.String(from + "/uploads/" + upload + "/later.dat"),
						Body: strings.NewReader(strings.Repeat("later ", 100)),
					})
					require.NoError(t, err)
					rep := s.reconcileOf(t, "p", fromLoc, "--apply")
					require.Equal(t, []cost.ReconcileCode{cost.ReconcileResized}, changeCodes(rep), "%+v", rep)

					nextSecond() // at or after the resize's close
					at := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
					s.run(t, currentBin, "budget", "entry", "reattribute", "p", "--to", "q", "--upload", upload, "--location", fromLoc,
						"--class", "STANDARD", "--at", at, "--note", "q took it over", "--apply")
					s.deleteData(t, from)
					rep = s.reconcileOf(t, "q", fromLoc, "--apply")
					require.Equal(t, []cost.ReconcileCode{cost.ReconcileGone}, changeCodes(rep), "%+v", rep)

					rep = s.reconcileOf(t, "p", toLoc, "--adopt", "--apply")
					require.Empty(t, rep.Changes, "%+v", rep)
					require.Len(t, rep.Untracked, 1, "%+v", rep)
					require.NotNil(t, rep.Untracked[0].Uncounted, "counted by no project's budget, or the case tests nothing: %+v", rep.Untracked[0])
					first := rep.Untracked[0].FirstListed
					require.False(t, first.IsZero())
					for _, e := range s.storedAccrual(t) { // each object of its format, or it fails
						require.LessOrEqual(t, wantFormat(e), 2, "nothing but the attribution makes the ledger format 3: %+v", e)
					}

					rep = s.reconcileOf(t, "p", toLoc, "--adopt", "--apply", "--note", "p's copy, by its tags",
						"--attribute", upload+":STANDARD="+first.Format(time.RFC3339Nano))
					require.Equal(t, []cost.ReconcileCode{cost.ReconcileAttributed}, changeCodes(rep), "%+v", rep)
					e, ok := s.storedAccrual(t)[rep.Changes[0].EntryID]
					require.True(t, ok, "the attribution's entry is stored")
					require.Equal(t, cost.HandAttribute, e.Hand.Op)
					require.NotNil(t, e.Resumed, "this build dated the attribution before its snapshot, or the case tests nothing")
					assert.True(t, e.Start.Before(e.Resumed.At), "from TIME, before the snapshot")
					assert.Equal(t, 3, wantFormat(e))

					s.assertReleaseLeavesAFormat3Ledger(t, old)
				})
			}
		})
	}
}

// TestLedgerReleaseRefusesAContinuationOfAnEntryAReconcileOpened pins
// #3088's review, round 7, against the releases that read and write the
// accrual ledger in format 2 (format2Releases). This build's budget entry
// reattribute of an entry budget reconcile opened records, on the
// continuation, that a listing opened the entry it continues
// (AccrualHand.ContinuesListed), so a deletion dated before that listing
// leaves it, as it leaves the entry. Those releases read the continuation as
// one of an upload's own entry, and would close it from such a deletion,
// which errs low; so its document is format 3, and neither release reads or
// writes the ledger. The entry here was opened at its snapshot, for its
// upload's data in a class none of its entries is in, which raises no
// format: the continuation alone makes the ledger format 3, and on an S3
// store it is the only entry of its document, its project's shard, as it is
// once settlement has dropped an entry it continues that is format 3 too.
func TestLedgerReleaseRefusesAContinuationOfAnEntryAReconcileOpened(t *testing.T) {
	for _, version := range format2Releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					s.upload(t, currentBin, "p")
					prefix := fmt.Sprintf("up-%d", s.uploads)
					loc := "s3://" + s.data + "/" + prefix
					var upload string
					for _, e := range s.storedAccrual(t) {
						upload = e.UploadID
					}
					require.NotEmpty(t, upload)

					s.rewriteClass(t, prefix, upload, types.StorageClassGlacier)
					rep := s.reconcileOf(t, "p", loc, "--apply")
					require.ElementsMatch(t, []cost.ReconcileCode{cost.ReconcileClassClosed, cost.ReconcileClassOpened}, changeCodes(rep), "%+v", rep)
					var opened string
					for _, c := range rep.Changes {
						if c.Code == cost.ReconcileClassOpened {
							opened = c.EntryID
						}
					}
					stored := s.storedAccrual(t) // each object of its format, or it fails
					p, ok := stored[opened]
					require.True(t, ok, "the reconcile's entry is stored")
					require.Equal(t, cost.AccrualReconciled, p.Origin)
					require.Nil(t, p.Resumed, "opened at its snapshot, or the case tests nothing")
					for _, e := range stored {
						require.LessOrEqual(t, wantFormat(e), 2, "nothing but the continuation makes the ledger format 3: %+v", e)
					}

					nextSecond() // at or after the entry's record, its snapshot
					at := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
					s.run(t, currentBin, "budget", "entry", "reattribute", "p", "--to", "q", "--upload", upload, "--location", loc,
						"--class", "GLACIER", "--at", at, "--note", "q took it over", "--apply")
					var q cost.AccrualEntry
					for _, e := range s.storedAccrual(t) {
						if e.Origin == cost.AccrualByHand && e.Hand.Entry == opened {
							q = e
						}
					}
					require.Equal(t, "q", q.Project, "the continuation is stored")
					assert.Nil(t, q.Resumed, "it records no resume: what it records of the entry it continues alone makes it format 3")
					assert.Equal(t, 3, wantFormat(q))
					if kind == "s3" {
						assert.Equal(t, []string{q.ID}, s.entriesOfFormat(t, 3), "the continuation, alone in its document, is format 3")
					}

					s.assertReleaseLeavesAFormat3Ledger(t, old)
				})
			}
		})
	}
}

// rewriteClass rewrites every data object of upload id under prefix in s's
// data bucket in class, as a lifecycle transition leaves it. Its manifest
// stays as it was, as cargoship reads it.
func (s *budgetStore) rewriteClass(t *testing.T, prefix, id string, class types.StorageClass) {
	t.Helper()
	ctx := context.Background()
	var n int
	for _, k := range s.dataKeys(t) {
		if !strings.HasPrefix(k, manifest.UploadsPrefix(prefix)+id+"/") {
			continue
		}
		switch path.Base(k) {
		case manifest.ManifestFileName, manifest.ManifestFileNameGZ, manifest.EncryptedManifestFileName, manifest.EncryptedManifestFileNameGZ:
			continue
		}
		got, err := s3Client().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.data), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, got.Body.Close())
		require.NoError(t, err)
		_, err = s3Client().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.data), Key: aws.String(k), Body: bytes.NewReader(body), StorageClass: class})
		require.NoError(t, err)
		n++
	}
	require.Positive(t, n, "data objects of upload %s under %s", id, prefix)
}

// entriesOfFormat is the ids of the entries s's accrual documents of format
// f hold, sorted.
func (s *budgetStore) entriesOfFormat(t *testing.T, f int) []string {
	t.Helper()
	var out []string
	for k, data := range s.accrualObjects(t) {
		if strings.HasSuffix(k, ".lock") {
			continue
		}
		var doc struct {
			Format  int `json:"format"`
			Entries []struct {
				ID string `json:"id"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(data, &doc), k)
		if doc.Format == f {
			for _, e := range doc.Entries {
				out = append(out, e.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}

// nextSecond waits for a later second than now's: S3 dates an object's
// LastModified, and an S3 store's clock its snapshot, to the second.
func nextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond)))
}

// changeCodes is the code of each of rep's changes, in order.
func changeCodes(rep cost.ReconcileReport) []cost.ReconcileCode {
	var out []cost.ReconcileCode
	for _, c := range rep.Changes {
		out = append(out, c.Code)
	}
	return out
}

// copyData copies every object under from/ in s's data bucket to under to/,
// as an operator copying an upload outside CargoShip would.
func (s *budgetStore) copyData(t *testing.T, from, to string) {
	t.Helper()
	var copied int
	for _, k := range s.dataKeys(t) {
		rest, ok := strings.CutPrefix(k, from+"/")
		if !ok {
			continue
		}
		_, err := s3Client().CopyObject(context.Background(), &s3.CopyObjectInput{
			Bucket: aws.String(s.data), CopySource: aws.String(s.data + "/" + k), Key: aws.String(to + "/" + rest),
		})
		require.NoError(t, err)
		copied++
	}
	require.Positive(t, copied, "objects under %s", from)
}

// deleteData deletes every object under prefix/ in s's data bucket.
func (s *budgetStore) deleteData(t *testing.T, prefix string) {
	t.Helper()
	for _, k := range s.dataKeys(t) {
		if strings.HasPrefix(k, prefix+"/") {
			_, err := s3Client().DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(s.data), Key: aws.String(k)})
			require.NoError(t, err)
		}
	}
}

// reconcileOf runs this build's budget reconcile of project at location,
// with --json, --min-age 0s and args, and returns its report. It runs in a
// later second than what it follows (reconcile).
func (s *budgetStore) reconcileOf(t *testing.T, project, location string, args ...string) cost.ReconcileReport {
	t.Helper()
	nextSecond()
	out := s.run(t, currentBin, append([]string{"budget", "reconcile", project, "--json", "--min-age", "0s", "--region", "us-east-1",
		"--location", location}, args...)...)
	var rep cost.ReconcileReport
	require.NoError(t, decodeJSON(out, &rep), out)
	return rep
}
