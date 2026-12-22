package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSamePriorRoot pins which prior keys (#1637) of a chunk in a pruned
// version's root prune leaves to deletablePriors, as v0.54.0 did (#2734):
// those where a balance before #1637 stored its chunk, under the prefix
// "uploads" or in a bucket named so.
func TestSamePriorRoot(t *testing.T) {
	const id = "20261222-0123456789abcdef"
	const chunk = "shard-0/chunk-rebalance-0.tar.zst"
	for _, tc := range []struct {
		name, prefix, key, prior string
		want                     bool
	}{
		{name: "the prefix uploads", prefix: "uploads", key: "uploads/uploads/" + id + "/" + chunk,
			prior: "uploads/" + id + "/" + chunk, want: true},
		{name: "a bucket named uploads", prefix: "p", key: "p/uploads/" + id + "/" + chunk,
			prior: "p/" + id + "/" + chunk, want: true},
		{name: "a bucket named uploads, at its root", key: "uploads/" + id + "/" + chunk, prior: id + "/" + chunk,
			want: true},
		{name: "another upload's root", prefix: "p", key: "p/uploads/" + id + "/" + chunk,
			prior: "p/20261222-fedcba9876543210/" + chunk},
		{name: "the bucket stripped with the ID", key: "uploads/" + id + "/" + chunk, prior: chunk},
		{name: "not a balance's chunk", key: "uploads/" + id + "/notes/2734.txt", prior: id + "/notes/2734.txt"},
		{name: "a chunk outside the uploads tree", prefix: "p", key: "q/uploads/" + id + "/" + chunk,
			prior: "p/" + id + "/" + chunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, samePriorRoot(tc.prefix, tc.key, tc.prior))
		})
	}
}
