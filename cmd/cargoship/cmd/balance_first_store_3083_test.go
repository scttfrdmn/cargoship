package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestRequestCounter_KnowsWhenItFirstStoredData pins #3083: a balance's
// requests counter knows when it first sent a request that stores data, a
// new chunk, on this host's clock, which the balance's entry books the new
// chunks from. A LIST, a GET, a delete, a tag, a restore, and a manifest's
// PUT, which stores no data, don't count; a later store doesn't move it.
func TestRequestCounter_KnowsWhenItFirstStoredData(t *testing.T) {
	const chunk = "p/uploads/u1/shard-1/chunk-rebalance-5.tar.zst"
	var c requestCounter
	assert.True(t, c.firstStored().IsZero())
	assert.True(t, (*requestCounter)(nil).firstStored().IsZero())
	for _, r := range []struct{ op, key string }{
		{"ListObjectsV2", ""},
		{"GetObject", chunk},
		{"HeadObject", chunk},
		{"DeleteObject", chunk},
		{"PutObjectTagging", chunk},
		{"RestoreObject", chunk},
		{"PutObject", "p/uploads/u1/manifest.json.gz"},
	} {
		c.count(r.op, r.key)
	}
	require.True(t, c.firstStored().IsZero(), "nothing that stores data")

	for _, op := range []string{"PutObject", "CreateMultipartUpload", "UploadPart", "CopyObject", "UploadPartCopy"} {
		var s requestCounter
		before := time.Now()
		s.count(op, chunk)
		after := time.Now()
		first := s.firstStored()
		assert.WithinRange(t, first, before, after, op)
		s.count("PutObject", chunk)
		assert.Equal(t, first, s.firstStored(), "%s: the first", op)
	}
}

// TestRebalanceOf_GivesTheBalancesFirstStore: the balance is recorded with
// when its counter first stored data (#3083).
func TestRebalanceOf_GivesTheBalancesFirstStore(t *testing.T) {
	const new5 = "p/uploads/u1/shard-1/chunk-rebalance-5.tar.zst"
	counter := &requestCounter{}
	counter.count("PutObject", new5)
	rec := &rebalanceRecord{bucket: "b", upload: uploadAt{prefix: "p", id: "u1"}, newKeys: []string{new5}, counter: counter}
	rb, why := rec.rebalanceOf(map[string]listedObject{new5: {"STANDARD_IA", 10}}, nil)
	require.Empty(t, why)
	require.False(t, counter.firstStored().IsZero())
	assert.Equal(t, counter.firstStored(), rb.StoredFrom)
	assert.Equal(t, cost.AccrualRequests{Puts: 1}, rb.Requests)
}
