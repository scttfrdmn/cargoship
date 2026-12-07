package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestSyncParent_BalancedSince pins the evidence #1847's review round 2
// takes for a balance since a pruned version was recorded: a chunk under
// the root named as a balance names its chunks, that the dataset and the
// record don't name, and that S3 lists as written at the record's time or
// after. S3 lists times to the second, so a tie counts.
func TestSyncParent_BalancedSince(t *testing.T) {
	const id = "20261207-00000000000000c3"
	own := "p/uploads/" + id + "/"
	since := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	balance := own + "shard-1/chunk-rebalance-7.tar.zst"
	tests := []struct {
		name     string
		modified map[string]time.Time
		named    map[string]bool
		since    time.Time
		want     bool
	}{
		{name: "stored after", modified: map[string]time.Time{balance: since.Add(time.Second)}, since: since, want: true},
		{name: "stored in the same second", modified: map[string]time.Time{balance: since}, since: since, want: true},
		{name: "stored before", modified: map[string]time.Time{balance: since.Add(-time.Second)}, since: since},
		{name: "named", modified: map[string]time.Time{balance: since.Add(time.Second)},
			named: map[string]bool{balance: true}, since: since},
		{name: "a chunk named as an upload's own", since: since,
			modified: map[string]time.Time{own + "shard-1/chunk-7.tar.zst": since.Add(time.Second)}},
		{name: "a stray", since: since,
			modified: map[string]time.Time{own + ".DS_Store": since.Add(time.Second)}},
		{name: "a balance's name under another upload's root", since: since,
			modified: map[string]time.Time{"p/uploads/20261207-00000000000000d4/shard-1/chunk-rebalance-7.tar.zst": since.Add(time.Second)}},
		{name: "a record without a time counts any", modified: map[string]time.Time{balance: since.Add(-time.Hour)}, want: true},
		{name: "a record without a time, and only a named one", modified: map[string]time.Time{balance: since},
			named: map[string]bool{balance: true}},
		{name: "listed without times", since: since},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &syncParent{bucket: "b", prefix: "p", uploadID: id, modified: tt.modified}
			named := tt.named
			if named == nil {
				named = map[string]bool{}
			}
			assert.Equal(t, tt.want, p.balancedSince(named, tt.since))
		})
	}
}

// TestSyncParent_Newest: the time a record keeps is the latest S3 listed
// under the version's roots, and none when it wasn't listed with times.
func TestSyncParent_Newest(t *testing.T) {
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	p := &syncParent{modified: map[string]time.Time{
		"a": at.Add(-time.Hour), "b": at, "c": at.Add(-time.Minute),
	}}
	assert.True(t, p.newest().Equal(at))
	assert.True(t, (&syncParent{}).newest().IsZero())
}
