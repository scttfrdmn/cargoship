//go:build compat

package compat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestLedgerReleaseRefusesABalanceBookedFromItsFirstStore pins #3083
// against the releases that read and write the accrual ledger in format 2
// (format2Releases). This build's `balance --execute` books its new chunks
// from when it first stored one, before the balance's record
// (AccrualEntry.Resumed on a balance's entry). Those releases refuse Resumed
// on a balance's entry, so the document is format 3, and neither release
// reads or writes it: its upload a cost budget applies to is refused,
// naming the newer cargoship; with --ignore-budget it records its upload on
// the store's records only. Every accrual object is left byte-for-byte as it
// was, and this build's next save adopts the release's record. Until the
// balance the ledger is format 2: nothing else of the case makes it 3.
func TestLedgerReleaseRefusesABalanceBookedFromItsFirstStore(t *testing.T) {
	for _, version := range format2Releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				t.Run(kind, func(t *testing.T) {
					s := newBudgetStore(t, kind)
					s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
					id := s.chunkedUpload(t, currentBin)
					for _, e := range s.storedAccrual(t) { // each object of its format, or it fails
						require.LessOrEqual(t, wantFormat(e), 2, "nothing but the balance makes the ledger format 3: %+v", e)
					}
					s.balance(t, currentBin, id)

					var balanced []cost.AccrualEntry
					for _, e := range s.storedAccrual(t) {
						if e.Origin == cost.AccrualRebalanced {
							balanced = append(balanced, e)
						}
					}
					require.Len(t, balanced, 1, "the balance's new chunks' entry")
					e := balanced[0]
					require.NotNil(t, e.Resumed, "this build booked the balance from its first store, or the case tests nothing")
					assert.True(t, e.Start.Before(e.Resumed.At), "from before its record")
					assert.Equal(t, 3, wantFormat(e))

					ledger := s.accrualObjects(t)
					stored := s.storedAccrual(t)
					records := len(s.records(t))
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
					after := s.storedAccrual(t)
					adopted := 0
					for _, e := range after {
						if e.Origin == cost.AccrualAdopted {
							adopted++
						}
					}
					assert.Equal(t, 1, adopted, "this build's save adopts the release's record, once")
					assert.Len(t, after, len(stored)+2, "the release's record's entry, and this build's upload's")
				})
			}
		})
	}
}
