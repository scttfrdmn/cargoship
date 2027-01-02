package cmd

import (
	"context"
	"slices"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// The tests of #2136 use a stub lister: the emulator stored x//y/k and x/y/k
// at one path before v0.136.0 (#2142).

const (
	fileA2136 = "x/y/uploads/V/files/a.txt"
	fileB2136 = "x/y/uploads/V/files/b.txt"
	ownV2136  = "x//y/uploads/V/manifest.json.gz"
)

// recordV2136 records upload V in the budget store, 30 bytes in 2 objects at
// location.
func recordV2136(t *testing.T, location string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 30, StoredBytes: 30, Objects: 2,
		Location: location}}, "us-east-1", "V", "p", nil))
}

// entryV2136 is V's one accrual entry.
func entryV2136(t *testing.T) cost.AccrualEntry {
	t.Helper()
	es := accrualEntryOf(t, "V")
	require.Len(t, es, 1)
	return es[0]
}

// TestBudgetReconcile_JudgesTheUploadStoredAtTheCleanedPrefixAsACopy pins
// #2153 review, M1. V's entry is recorded at s3://b/x//y, which holds none
// of it, and V is stored at s3://b/x/y: its final manifest, plain or
// encrypted, and its 2 files, 30 B, in x/y/uploads/V/, written before the
// entry was recorded, as a replication or a move keeps them. That root is
// V's under the prefix x//y cleaned too, and #2136 held V there,
// unmeasured, so the run judged it found at x//y: it reported V untracked at
// x/y, booked no move with --moved-at, and --adopt opened a second entry,
// 60 B for 30 B stored, for good. A root that holds a final manifest of the
// upload is the upload stored at the cleaned prefix, and is left to its
// listing there, as before #2136: V's entry is a replica, and --adopt
// --moved-at books the move, to one entry, which a later run leaves be. The
// manifest is found on the root's first page, or by a listing of its
// manifest. keys when that page doesn't hold it.
//
// #2153 delta review, L-a: so it is only when the run lists s3://b/x/y.
// One that doesn't, as a run of every project with no entry recorded there
// doesn't, closed V's entry as gone while S3 bills V at x/y, which errs
// low, as on main. It holds the entry, naming the --location that judges
// it, and a run given it does.
func TestBudgetReconcile_JudgesTheUploadStoredAtTheCleanedPrefixAsACopy(t *testing.T) {
	written := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		manifest string // V's final manifest's name in x/y/uploads/V/
		pageSize int
		// more is whether the root's manifest. keys are listed: its first
		// page holds no manifest.
		more bool
	}{
		{name: "a plain manifest past the root's first page", manifest: manifest.ManifestFileNameGZ, pageSize: 1, more: true},
		{name: "a plain manifest on the root's first page", manifest: manifest.ManifestFileNameGZ, pageSize: 1000},
		{name: "an encrypted manifest", manifest: manifest.EncryptedManifestFileNameGZ, pageSize: 1, more: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: tc.pageSize}
			f.put("b", fileA2136, 10, s3types.ObjectStorageClassStandard, written)
			f.put("b", fileB2136, 20, s3types.ObjectStorageClassStandard, written)
			f.put("b", "x/y/uploads/V/"+tc.manifest, 9, s3types.ObjectStorageClassStandard, written)
			recordV2136(t, "s3://b/x//y")
			recorded := time.Now()
			unlisted, err := reconcileRun(t, f, reconcileOptions{apply: true})
			require.NoError(t, err, unlisted)
			t.Log(unlisted)
			assert.Regexp(t, `manifest_only\s+"V"`, unlisted, "V is held: this run doesn't list x/y")
			assert.Contains(t, unlisted, `its root under the prefix cleaned, "s3://b/x/y/uploads/V/", holds a final manifest of it, `+
				`the upload stored at "s3://b/x/y", which this run doesn't list (a run with --location s3://b/x/y judges it there, `+
				`as a copy or a move)`)
			assert.Empty(t, entryV2136(t).Closes, "V's entry is open")

			o := reconcileOptions{project: "p", locations: []string{"s3://b/x/y"}, apply: true}
			out, err := reconcileRun(t, f, o)
			require.NoError(t, err, out)
			t.Log(out)
			assert.Regexp(t, `replica\s+"V"`, out, "V is stored at x/y")
			assert.NotContains(t, out, "manifest_only")
			assert.NotContains(t, out, "untracked")
			assert.Equal(t, tc.more, slices.Contains(f.listed, "b/x/y/uploads/V/manifest."), "%q", f.listed)

			o.adopt = true
			out, err = reconcileRun(t, f, o)
			require.NoError(t, err, out)
			assert.Regexp(t, `replica\s+"V"`, out)
			assert.Len(t, accrualEntryOf(t, "V"), 1, "--adopt opens no second entry of V")

			o.movedAt = []string{"V=" + recorded.UTC().Format(time.RFC3339Nano)}
			out, err = reconcileRun(t, f, o)
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, "moved_closed")
			assert.Contains(t, out, "moved_opened")

			o.movedAt = nil
			out, err = reconcileRun(t, f, o)
			require.NoError(t, err, out)
			t.Log(out)
			var open []cost.AccrualEntry
			for _, e := range accrualEntryOf(t, "V") {
				if _, closed := e.ClosedAt(); !closed {
					open = append(open, e)
				}
			}
			require.Len(t, open, 1, "one entry of V is open, at x/y")
			assert.Equal(t, "s3://b/x/y", open[0].Location)
			assert.Equal(t, int64(30), open[0].StoredBytes, "what is stored, once")
		})
	}
}
