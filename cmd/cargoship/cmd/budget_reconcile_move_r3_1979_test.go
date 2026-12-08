package cmd

import (
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_AReplicatedMove (#1979 review, round 3, F1): p's
// upload "up-r" was replicated from s3://b/p to s3://m/x, keeping its
// objects' LastModified, an hour before it was recorded, and deleted at
// s3://b/p. A run with --adopt books nothing of it: the entry stays open,
// replica, and the data there isn't adopted. --moved-at with a TIME the run
// can't book exits 2, changing nothing; one from when the entry was
// recorded to the snapshot books the move then.
func TestBudgetReconcile_AReplicatedMove(t *testing.T) {
	sibling := reconcileStore(t)
	written := time.Now().Add(-time.Hour)
	recordUploadAt(t, "p", "up-r", "s3://b/p", cargoconfig.StorageClassGlacierIR, 1000, 2)
	recorded := time.Now()
	f := &fakeBuckets{pageSize: 1000}
	f.put("m", "x/uploads/up-r/shard-0/chunk-0.tar.zst", 500, s3types.ObjectStorageClassGlacierIr, written)
	f.put("m", "x/uploads/up-r/shard-1/chunk-1.tar.zst", 500, s3types.ObjectStorageClassGlacierIr, written)
	f.put("m", "x/uploads/up-r/manifest.json.gz", 300, s3types.ObjectStorageClassStandard, written)
	o := reconcileOptions{project: "p", locations: []string{"s3://m/x"}, adopt: true, apply: true}

	out, err := reconcileRun(t, f, o)
	require.NoError(t, err, out)
	assert.Contains(t, out, "replica")
	assert.Contains(t, out, "a copy made by S3 Replication keeps the LastModified of what it copies")
	assert.Contains(t, out, "--moved-at up-r=TIME")
	entries := accrualEntryOf(t, "up-r")
	require.Len(t, entries, 1, "nothing is adopted")
	assert.Empty(t, entries[0].Closes, "the entry stays open")

	before := fileBytes(t, sibling)
	for name, at := range map[string]string{
		"before the entry was recorded": "up-r=" + written.UTC().Format(time.RFC3339),
		"after the snapshot":            "up-r=" + time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"an upload with no move":        "up-z=" + recorded.UTC().Format(time.RFC3339Nano),
	} {
		o := o
		o.movedAt = []string{at}
		out, err := reconcileRun(t, f, o)
		require.ErrorIs(t, err, ErrUsage, name)
		require.ErrorIs(t, err, cost.ErrMovedAt, name)
		assert.Contains(t, err.Error(), "nothing was changed", name)
		assert.Empty(t, out, name)
	}
	assert.Equal(t, before, fileBytes(t, sibling), "nothing written")

	o.movedAt = []string{"up-r=" + recorded.UTC().Format(time.RFC3339Nano)}
	out, err = reconcileRun(t, f, o)
	require.NoError(t, err, out)
	assert.Contains(t, out, "moved_closed")
	assert.Contains(t, out, "moved_opened")
	entries = accrualEntryOf(t, "up-r")
	require.Len(t, entries, 2)
	for _, e := range entries {
		switch e.Location {
		case "s3://b/p":
			end, closed := e.ClosedAt()
			require.True(t, closed, "the entry at s3://b/p is closed")
			assert.True(t, end.Equal(recorded), "closed when the copy was made: %s", end)
		case "s3://m/x":
			assert.True(t, e.Start.Equal(recorded), "opened from when the copy was made: %s", e.Start)
			assert.Equal(t, "p", e.Project)
		default:
			t.Errorf("an entry at %q", e.Location)
		}
	}
}

// TestBudgetReconcile_MovedAtUsage: a --moved-at the command can't read, one
// naming an upload twice, or one without --adopt, exits 2 before it lists
// anything (#1979 review, round 3).
func TestBudgetReconcile_MovedAtUsage(t *testing.T) {
	reconcileStore(t)
	for name, tc := range map[string]struct {
		adopt    bool
		movedAt  []string
		contains string
	}{
		"without --adopt":       {movedAt: []string{"up-a=2027-01-31"}, contains: "--moved-at dates a move that a run with --adopt books; give --adopt"},
		"no TIME":               {adopt: true, movedAt: []string{"up-a"}, contains: `--moved-at "up-a" isn't UPLOAD=TIME`},
		"no upload":             {adopt: true, movedAt: []string{"=2027-01-31"}, contains: `--moved-at "=2027-01-31" isn't UPLOAD=TIME`},
		"a TIME that isn't":     {adopt: true, movedAt: []string{"up-a=yesterday"}, contains: `TIME "yesterday" isn't an RFC 3339 time`},
		"an upload named twice": {adopt: true, movedAt: []string{"up-a=2027-01-31", "up-a=2027-02-01"}, contains: `--moved-at names upload "up-a" twice`},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeBuckets{}
			_, err := reconcileRun(t, f, reconcileOptions{project: "p", adopt: tc.adopt, movedAt: tc.movedAt, locations: []string{"s3://b/p"}})
			require.ErrorIs(t, err, ErrUsage)
			assert.Contains(t, err.Error(), tc.contains)
			assert.Empty(t, f.listed, "nothing is listed")
		})
	}
	got, err := parseMovedAt([]string{"up-a=2027-01-31", "up-b=2027-01-31T09:30:00+02:00"})
	require.NoError(t, err)
	assert.Equal(t, map[string]time.Time{
		"up-a": time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC),
		"up-b": time.Date(2027, 1, 31, 7, 30, 0, 0, time.UTC),
	}, got, "a date is midnight UTC, and a time is in UTC")
}
