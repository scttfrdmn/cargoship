package cmd

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRequestCounter_CountsAsS3Bills: a balance's requests are booked at the
// tier S3 bills each at (#1473): a DELETE and an abort are free, a LIST is
// apart from the PUTs, and the rest are GETs. Those of a manifest, a partial
// manifest or a compaction backup, which are STANDARD whatever the data's
// class, are apart from the data's (#1960 review, N2).
func TestRequestCounter_CountsAsS3Bills(t *testing.T) {
	const chunk = "p/uploads/u1/shard-1/chunk-rebalance-5.tar.zst"
	var c requestCounter
	for _, op := range []string{"PutObject", "CopyObject", "UploadPart", "CreateMultipartUpload", "CompleteMultipartUpload",
		"ListObjectsV2", "ListObjectsV2", "GetObject", "HeadObject", "GetObject", "DeleteObject", "DeleteObjects", "AbortMultipartUpload"} {
		c.count(op, chunk)
	}
	assert.Equal(t, cost.AccrualRequests{Puts: 5, Lists: 2, Gets: 3}, c.requests())
	assert.Equal(t, cost.AccrualRequests{}, (*requestCounter)(nil).requests())

	var m requestCounter
	for _, r := range []struct{ op, key string }{
		{"PutObject", "p/uploads/u1/manifest.json.gz"},
		{"GetObject", "p/uploads/u1/manifest.json.gz"},
		{"GetObject", "p/uploads/u0/manifest.encrypted.json.gz"},
		{"HeadObject", "p/uploads/u1/manifest.partial.json.gz"},
		{"CopyObject", "p/uploads/u1/manifest.json.gz" + preCompactBackupSuffix},
		{"GetObject", chunk},
		{"GetObject", ""},
	} {
		m.count(r.op, r.key)
	}
	assert.Equal(t, cost.AccrualRequests{StandardPuts: 2, StandardGets: 3, Gets: 2}, m.requests(),
		"a manifest's at STANDARD's tiers; a chunk's, or one naming no key, at the data's")
}

// TestObjectKeyOf: the key a request names, from its input, or "" for none.
func TestObjectKeyOf(t *testing.T) {
	k := aws.String("p/uploads/u1/manifest.json.gz")
	for name, in := range map[string]any{
		"get":      &s3.GetObjectInput{Key: k},
		"head":     &s3.HeadObjectInput{Key: k},
		"put":      &s3.PutObjectInput{Key: k},
		"copy":     &s3.CopyObjectInput{Key: k},
		"create":   &s3.CreateMultipartUploadInput{Key: k},
		"part":     &s3.UploadPartInput{Key: k},
		"complete": &s3.CompleteMultipartUploadInput{Key: k},
	} {
		assert.Equal(t, *k, objectKeyOf(in), name)
	}
	assert.Empty(t, objectKeyOf(&s3.ListObjectsV2Input{Bucket: aws.String("b")}))
	assert.Empty(t, objectKeyOf(&s3.GetObjectInput{}))
	assert.Empty(t, objectKeyOf(nil))
}

// TestRebalanceOf: a balance's new chunks are recorded with the range of the
// IDs it wrote, as the listing after it finds them, and its requests with
// what it read of its source chunks; and they aren't when they can't be
// told.
func TestRebalanceOf(t *testing.T) {
	const (
		own   = "p/uploads/u1/shard-0/chunk-0.tar.zst"
		new5  = "p/uploads/u1/shard-1/chunk-rebalance-5.tar.zst"
		new6  = "p/uploads/u1/shard-2/chunk-rebalance-6.tar.zst"
		new7  = "p/uploads/u1/shard-3/chunk-rebalance-7.tar.zst"
		other = "p/uploads/u1/shard-3/other.bin"
	)
	ia := "STANDARD_IA"
	u := uploadAt{prefix: "p", id: "u1"}
	counter := &requestCounter{reqs: cost.AccrualRequests{Puts: 3, Gets: 2}}
	rec := func(keys ...string) *rebalanceRecord {
		return &rebalanceRecord{bucket: "b", upload: u, newKeys: keys, counter: counter, region: "us-west-2",
			sources: []pipeline.SourceChunk{{Size: 100}, {Size: 50}},
			before:  map[string]listedObject{own: {ia, 100}, new5: {ia, 10}, new6: {ia, 20}, new7: {ia, 30}}}
	}

	rb, why := rec(new5, new6, new7).rebalanceOf(map[string]listedObject{new5: {ia, 10}, new6: {ia, 20}, new7: {ia, 30}}, []string{own})
	assert.Empty(t, why)
	assert.Equal(t, cost.ChunkRange{From: 5, To: 7}, rb.Chunks)
	assert.Equal(t, ia, rb.Class)
	assert.Equal(t, int64(60), rb.Bytes)
	assert.Equal(t, int64(3), rb.Objects)
	assert.Equal(t, &pricingfallback.SmallObjects{Objects: 3, Bytes: 60}, rb.Small, "each new chunk's size, so it is billed as S3 bills it (#2608)")
	assert.Equal(t, "s3://b/p", rb.Location)
	assert.Equal(t, "us-west-2", rb.Region)
	assert.Equal(t, cost.AccrualRequests{Puts: 3, Gets: 2, RetrievedBytes: 150}, rb.Requests)
	if assert.NotNil(t, rb.Vacated) {
		assert.Equal(t, cost.CloseRebalance, rb.Vacated.Reason)
		assert.Equal(t, map[string]cost.DeletedClass{ia: {DeletedBytes: 100, DeletedObjects: 1, RemainingBytes: 60, RemainingObjects: 3}}, rb.Vacated.Classes)
		assert.Len(t, rb.Vacated.Chunks, 3, "the new chunks, left, for their cohort")
	}

	// One new chunk not listed after: the range is still the IDs written.
	rb, why = rec(new5, new6, new7).rebalanceOf(map[string]listedObject{own: {ia, 100}, new5: {ia, 10}, new7: {ia, 30}}, nil)
	assert.Empty(t, why)
	assert.Equal(t, cost.ChunkRange{From: 5, To: 7}, rb.Chunks)
	assert.Equal(t, int64(2), rb.Objects)
	assert.Equal(t, &pricingfallback.SmallObjects{Objects: 2, Bytes: 40}, rb.Small, "of the chunks listed")
	assert.Nil(t, rb.Vacated, "nothing confirmed deleted")

	for name, tc := range map[string]struct {
		keys  []string
		after map[string]listedObject
	}{
		"none listed":         {[]string{new5}, map[string]listedObject{own: {ia, 100}}},
		"in two classes":      {[]string{new5, new6}, map[string]listedObject{new5: {ia, 10}, new6: {"STANDARD", 20}}},
		"not a balance chunk": {[]string{other}, map[string]listedObject{other: {ia, 10}}},
	} {
		_, why := rec(tc.keys...).rebalanceOf(tc.after, nil)
		assert.NotEmpty(t, why, name)
	}
}
