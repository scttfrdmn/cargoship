//go:build compat

package compat

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// sameOperationWithin is pkg/aws/cost's: how close in time the records of one
// operation are, for records without an operation id.
const sameOperationWithin = time.Microsecond

// twoClasses is a multi-class upload's usage: one record per class.
var twoClasses = []cost.ClassUsage{
	{StorageClass: config.StorageClassStandard, SizeBytes: gib, Objects: 10},
	{StorageClass: config.StorageClassDeepArchive, SizeBytes: gib, Objects: 10},
}

// TestOldBinaryRewriteKeepsOperationsApart: a released binary drops
// operation_id (#1609) when it rewrites a project's records, and this build
// then groups them as it groups records from before #1609: one operation per
// operation, job and file name, of records within sameOperationWithin of the
// one before. Two operations of this build that close together must stay
// two, or the operation count (`cost project`'s Total Files,
// cost_per_operation) undercounts.
//
// Two operations of one job and name within a microsecond merge. No recording
// path writes them: one process saves each recording to the store before the
// next starts, and another process has an upload id of its own (a resume
// records its id again, much later). The case is crafted, and pinned so a
// change shows.
func TestOldBinaryRewriteKeepsOperationsApart(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		// record writes two operations of this build into project p.
		record func(t *testing.T, m *cost.Manager)
		// merged is how many operations the pre-#1609 grouping folds into
		// another once the ids are gone.
		merged int
	}{
		{
			name: "one job twice, back to back",
			record: func(t *testing.T, m *cost.Manager) {
				for range 2 {
					require.NoError(t, m.RecordCompletedUploadByClass(ctx, "again", twoClasses, "us-east-1", "again", "p", nil))
				}
			},
		},
		{
			name: "two jobs within a microsecond (crafted)",
			record: func(t *testing.T, m *cost.Manager) {
				at := time.Now().UTC().Truncate(time.Microsecond)
				craft(m, "close-a", "op-a", at)
				craft(m, "close-b", "op-b", at.Add(2))
				persist(t, m)
			},
		},
		{
			name: "one job twice within a microsecond (crafted; merges)",
			record: func(t *testing.T, m *cost.Manager) {
				at := time.Now().UTC().Truncate(time.Microsecond)
				craft(m, "close-a", "op-a", at)
				craft(m, "close-a", "op-c", at.Add(500))
				persist(t, m)
			},
			merged: 1,
		},
	}
	for _, version := range releases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for _, kind := range []string{"local", "s3"} {
				for _, tt := range tests {
					t.Run(kind+"/"+tt.name, func(t *testing.T) {
						s := newBudgetStore(t, kind)
						s.run(t, currentBin, "budget", "set", "p", "--cost", "1000", "--volume", "1000")
						tt.record(t, s.manager(t))
						require.Equal(t, 2, s.operations(t, "p"), "two operations, by their ids")
						logGaps(t, s)

						s.upload(t, old, "p")

						var kept int
						for _, r := range s.records(t) {
							if r.ProjectID == "p" && r.OperationID != "" {
								kept++
							}
						}
						got := s.operations(t, "p")
						assert.Equal(t, 3-tt.merged, got, "%s's rewrite and its own upload", binName(old))
						if got < 3 {
							t.Logf("UNDERCOUNT: after %s's rewrite (%d of p's records keep an operation_id), this build counts %d operations for 3", binName(old), kept, got)
						}
					})
				}
			}
		})
	}
}

// craft records, in m's memory only, an operation of job in two classes, a
// nanosecond apart from at, as RecordArchivalCosts writes one.
func craft(m *cost.Manager, job, operationID string, at time.Time) {
	for i, u := range twoClasses {
		m.GetReporter().RecordCost(cost.CostRecord{
			Timestamp: at.Add(time.Duration(i)), Operation: "upload", Service: "s3", Region: "us-east-1",
			StorageClass: string(u.StorageClass), SizeBytes: u.SizeBytes, Cost: 0.01, OriginalCost: 0.01,
			Currency: "USD", FileName: job, JobID: job, ProjectID: "p", OperationID: operationID,
		})
	}
}

// persist saves m's ledger, crafted records with it, by recording an upload
// in a project of its own.
func persist(t *testing.T, m *cost.Manager) {
	t.Helper()
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "persist", twoClasses[:1], "us-east-1", "persist", "elsewhere", nil))
}

// logGaps logs the smallest gap between two records of p in different
// operations: the pre-#1609 grouping merges them when it is under
// sameOperationWithin and they share a job and name.
func logGaps(t *testing.T, s *budgetStore) {
	t.Helper()
	var rs []cost.CostRecord
	for _, r := range s.records(t) {
		if r.ProjectID == "p" {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b cost.CostRecord) int { return a.Timestamp.Compare(b.Timestamp) })
	gap := time.Duration(-1)
	for i := 1; i < len(rs); i++ {
		if rs[i].OperationID != rs[i-1].OperationID {
			if d := rs[i].Timestamp.Sub(rs[i-1].Timestamp); gap < 0 || d < gap {
				gap = d
			}
		}
	}
	t.Logf("smallest gap between two operations' records: %v (merge under %v, same job and name)", gap, sameOperationWithin)
}
