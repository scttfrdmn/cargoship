package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

const (
	outer2687  = "20261221-aaaaaaaaaaaaaaaa"
	inner2687  = "20261221-bbbbbbbbbbbbbbbb"
	nested2687 = "nest/uploads/" + outer2687 + "/nested"
)

// nestedLedger2687 is a ledger with an open entry of the outer upload at
// nest, and one of the inner upload at innerAt.
func nestedLedger2687(innerAt string) cost.AccrualLedger {
	return cost.AccrualLedger{Entries: []cost.AccrualEntry{
		{UploadID: outer2687, Location: cost.UploadLocation("b", "nest")},
		{UploadID: inner2687, Location: innerAt},
	}}
}

// TestUploadOwners_ANestedUploadsObjectIsItsOwn pins #2687. An upload
// stored under another upload's root, at <prefix>/uploads/<A>/nested, has
// its objects at keys whose outermost upload is A, and an object was taken
// for the outermost upload its key may be one of that the budget store has
// an open entry of: A. So `delete` of the inner upload closed A's entries
// with what it deleted and left the inner upload's open, and a balance of
// it closed A's entry with the chunk it vacated. The inner upload whose
// open entry records that location is the object's.
func TestUploadOwners_ANestedUploadsObjectIsItsOwn(t *testing.T) {
	chunk := nested2687 + "/uploads/" + inner2687 + "/shard-0/chunk-0.tar.zst"
	outerChunk := "nest/uploads/" + outer2687 + "/shard-0/chunk-0.tar.zst"
	for _, tc := range []struct {
		name    string
		innerAt string
		want    string
	}{
		{"its entry records its location", cost.UploadLocation("b", nested2687), inner2687},
		// A direct upload of a tree that mirrors a bucket stores the inner
		// upload's objects as its own files (#1941 review r3): the inner
		// upload's entry is where the bucket mirrored stores it.
		{"its entry records another location", cost.UploadLocation("b", "elsewhere"), outer2687},
		{"its entry records another bucket", cost.UploadLocation("other", nested2687), outer2687},
		{"its entry records no location", "", outer2687},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := nestedLedger2687(tc.innerAt)
			o := newUploadOwners(uploadsWithOpenEntries(l)).withLocated(locatedOpenEntries(l, "b"))
			u, ok := o.of(chunk)
			assert.True(t, ok)
			assert.Equal(t, tc.want, u.id, "the owner of %s", chunk)
			u, _ = o.of(outerChunk)
			assert.Equal(t, outer2687, u.id, "the outer upload's own chunk")
		})
	}
}

// TestRebalanceRecord_ClosesNoOuterEntryWithANestedUploadsChunk: of a
// balance of the inner upload, what it vacated closed the outer upload's
// entry too (#1941 F2's close of the other uploads its vacated chunks are
// objects of), though the inner upload's own deletion books it (#2687).
func TestRebalanceRecord_ClosesNoOuterEntryWithANestedUploadsChunk(t *testing.T) {
	vacated := nested2687 + "/uploads/" + inner2687 + "/shard-0/chunk-0.tar.zst"
	written := nested2687 + "/uploads/" + inner2687 + "/shard-1/chunk-rebalance-7.tar.zst"
	outerChunk := "nest/uploads/" + outer2687 + "/shard-0/chunk-0.tar.zst"
	inner := uploadAt{prefix: nested2687, id: inner2687}
	uploads := withUploadsOf([]uploadAt{inner}, []string{vacated})
	r := &rebalanceRecord{bucket: "b", upload: uploads[0], others: uploads[1:],
		before: map[string]listedObject{
			outerChunk: {class: "STANDARD_IA", size: 1 << 20},
			vacated:    {class: "STANDARD_IA", size: 1 << 10},
			written:    {class: "STANDARD_IA", size: 1 << 10},
		}}
	after := map[string]listedObject{outerChunk: r.before[outerChunk], written: r.before[written]}
	assert.Equal(t, []uploadAt{{prefix: "nest", id: outer2687}}, r.others, "the outer upload is one the vacated chunk may be an object of")

	ds := r.othersVacated(nestedLedger2687(cost.UploadLocation("b", nested2687)), after, []string{vacated})

	assert.Empty(t, ds, "the vacated chunk is the inner upload's, which its own deletion books")
}
