package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// tieredObject is one object tieringS3 reports.
type tieredObject struct {
	class   s3types.StorageClass
	archive s3types.ArchiveStatus
	size    int64
}

// tieringS3 reports each key as its object, with no restore, and counts
// RestoreObject calls.
type tieringS3 struct {
	objects  map[string]tieredObject
	restores int
}

func (f *tieringS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	o := f.objects[aws.ToString(in.Key)]
	return &s3.HeadObjectOutput{StorageClass: o.class, ArchiveStatus: o.archive, ContentLength: aws.Int64(o.size)}, nil
}

func (f *tieringS3) RestoreObject(context.Context, *s3.RestoreObjectInput, ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	f.restores++
	return &s3.RestoreObjectOutput{}, nil
}

// tieringObjects returns keys for n objects of o, added to objs.
func tieringObjects(objs map[string]tieredObject, prefix string, n int, o tieredObject) []string {
	keys := chunkKeys(n)
	for i := range keys {
		keys[i] = prefix + keys[i]
		objs[keys[i]] = o
	}
	return keys
}

// noFeeNote is what a restore says of INTELLIGENT_TIERING's retrieval (#1535).
const noFeeNote = "INTELLIGENT_TIERING retrieval: no fee, verified 2026-12-04"

// TestGlacierPreflight_IntelligentTieringArchiveIsNoFee pins #1535: a restore
// from INTELLIGENT_TIERING's archive tiers was estimated at $0 with a warning
// that its retrieval was "priced from CargoShip's built-in table", so $0 read
// as a price CargoShip didn't know. S3 bills none (the Price List, recorded
// 2026-12-04), and the pre-flight now says that, dated.
func TestGlacierPreflight_IntelligentTieringArchiveIsNoFee(t *testing.T) {
	ctx := context.Background()
	var stderr bytes.Buffer
	t.Cleanup(pricingfallback.SetWarningOutput(&stderr))

	objs := map[string]tieredObject{}
	keys := tieringObjects(objs, "aa/", 10, tieredObject{class: s3types.StorageClassIntelligentTiering,
		archive: s3types.ArchiveStatusArchiveAccess, size: 1 << 30})
	client := &tieringS3{objects: objs}
	plan, err := glacierPreflight(ctx, io.Discard, s3pkg.NewGlacierRestorer(client, 0), "b", keysRun(keys),
		s3pkg.RestoreTierExpedited, 0.01)
	require.NoError(t, err, "a free retrieval is under any cap")
	assert.Len(t, plan.report.Frozen, 10)
	assert.Zero(t, plan.report.EstimatedCostUSD)
	assert.Contains(t, stderr.String(), noFeeNote)
	assert.NotContains(t, stderr.String(), "INTELLIGENT_TIERING retrieval priced from CargoShip's built-in table")
}

// TestGlacierPreflight_CapNamesTheFreeRetrieval (#1535): when GLACIER chunks
// put a restore over --max-restore-cost, the refusal says the
// INTELLIGENT_TIERING chunks with them were counted at $0, and why.
func TestGlacierPreflight_CapNamesTheFreeRetrieval(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(pricingfallback.SetWarningOutput(&bytes.Buffer{}))

	objs := map[string]tieredObject{}
	keys := append(
		tieringObjects(objs, "g/", 1000, tieredObject{class: s3types.StorageClassGlacier, size: 10 << 20}),
		tieringObjects(objs, "aa/", 10, tieredObject{class: s3types.StorageClassIntelligentTiering,
			archive: s3types.ArchiveStatusArchiveAccess, size: 1 << 30})...)
	client := &tieringS3{objects: objs}
	_, err := glacierPreflight(ctx, io.Discard, s3pkg.NewGlacierRestorer(client, 0), "b", keysRun(keys),
		s3pkg.RestoreTierExpedited, 1.0)
	require.ErrorContains(t, err, "exceeds --max-restore-cost")
	assert.True(t, strings.Contains(err.Error(), "counted at $0: "+noFeeNote), err.Error())
	assert.Zero(t, client.restores, "an aborted restore must not have requested a retrieval")
}

// TestRetrievalCostLines (#1535): a restore's summary prints its retrieval
// cost when S3 bills one, and when the retrieval is one S3 doesn't bill, with
// a line saying so; nothing for a restore that retrieved neither.
func TestRetrievalCostLines(t *testing.T) {
	it := &s3pkg.AccessibilityReport{RetrievalClasses: []string{"INTELLIGENT_TIERING"}}
	mixed := &s3pkg.AccessibilityReport{RetrievalClasses: []string{"GLACIER", "INTELLIGENT_TIERING"}, EstimatedCostUSD: 1.5}
	glacier := &s3pkg.AccessibilityReport{RetrievalClasses: []string{"GLACIER"}, EstimatedCostUSD: 1.5}

	assert.Equal(t, "   Retrieval cost:    $0.0000 USD (Bulk tier)\n                      "+noFeeNote+"\n",
		retrievalCostLines(it, " (Bulk tier)"))
	assert.Equal(t, "   Retrieval cost:    $1.5000 USD\n                      "+noFeeNote+"\n", retrievalCostLines(mixed, ""))
	assert.Equal(t, "   Retrieval cost:    $1.5000 USD\n", retrievalCostLines(glacier, ""))
	assert.Empty(t, retrievalCostLines(&s3pkg.AccessibilityReport{}, ""))

	assert.Equal(t, map[string]string{"INTELLIGENT_TIERING": "2026-12-04"}, retrievalNoFeeJSON(mixed))
	assert.Nil(t, retrievalNoFeeJSON(glacier), "no retrieval_no_fee key without a free class")
}
