//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// wantFormat is the format of the accrual document e makes (#2306): 2 for
// a resumed upload's entry, or one that records its small objects in a class
// that bills each object under 128 KB at 128 KB, which a build of format 1
// would bill low without them; 1 for any other.
func wantFormat(e cost.AccrualEntry) int {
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

// TestLedgerReleaseSharesAStandardLedger: where no entry is one a build of
// format 1 would bill low without what it doesn't know, the ledger stays
// format 1, and the releases that read it keep sharing it (#2306's review).
// This build's CLI upload, of STANDARD, records its small objects, which
// bill nothing in STANDARD. Each release then uploads under the cost
// budget, unrefused, and its save adopts nothing of this build's and erases
// nothing a bill depends on.
func TestLedgerReleaseSharesAStandardLedger(t *testing.T) {
	for _, version := range ledgerReleases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					s.upload(t, currentBin, "p")
					stored := s.storedAccrual(t) // each object of format 1, or it fails
					require.Len(t, stored, 1)
					for _, e := range stored {
						require.NotNil(t, e.Small, "this build's upload recorded its small objects, or the case tests nothing")
						require.Equal(t, config.StorageClassStandard, e.Class)
					}

					out := s.upload(t, old, "p")
					assert.NotContains(t, out, "a newer cargoship wrote the accrual ledger", "%s reads the ledger", binName(old))
					assert.Len(t, s.storedAccrual(t), 2, "%s's save stored its own entry beside this build's", binName(old))
					assert.Len(t, s.records(t), 2)
				})
			}
		})
	}
}
