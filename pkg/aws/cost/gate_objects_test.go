package cost

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateArchivalCost_UnknownObjectCount: with no count the gate assumes
// objects of AssumedObjectBytes, each sent as a multipart upload.
func TestEstimateArchivalCost_UnknownObjectCount(t *testing.T) {
	pm := fallbackPricingManager(t)
	est, err := pm.EstimateArchivalCost(context.Background(), 10, 0, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	objects := AssumedObjects(10)
	assert.Equal(t, int64(103), objects, "10 GB in objects of 100 MB")
	assert.Equal(t, objects, est.Objects)
	assert.True(t, est.ObjectsAssumed)
	perObject := 2 + 2.0 // create, two 64 MiB parts, complete
	assert.InDelta(t, float64(objects)*perObject*pricingfallback.PutRequestPrice(config.StorageClassStandard)/1000, est.RequestCost, 1e-12)

	given, err := pm.EstimateArchivalCost(context.Background(), 10, 7, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, int64(7), given.Objects)
	assert.False(t, given.ObjectsAssumed)
}

// TestRecordedRequests_DeepArchiveParts: the part price is read live, from
// AmazonS3GlacierDeepArchive's UploadPart (the recorded Price List).
func TestRecordedRequests_DeepArchiveParts(t *testing.T) {
	pm := newTestPricingManager(t, newRecordedPricingClient(t))
	est, err := pm.EstimateArchivalCost(context.Background(), bytesToGB(400*mib), 1, config.StorageClassDeepArchive, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.00005+8*0.000005, est.RequestCost, 1e-12, "a PUT-priced complete and eight part-priced requests")
	assert.Equal(t, "aws_pricing_api",
		est.PriceSources[pricingfallback.ComponentRequests][string(config.StorageClassDeepArchive)+" "+pricingfallback.VerbPart])
	assert.Empty(t, est.Fallbacks)
}

// TestRecordOperationCost_TheObjectCount (#1528): the enforcement check priced
// every operation as objects of 100 MB, so 10 GB of INTELLIGENT_TIERING in
// 10,000 objects paid 103 objects' monitoring fee and requests. It gates and
// records on the count it is given.
func TestRecordOperationCost_TheObjectCount(t *testing.T) {
	ctx := context.Background()
	const objects = 10_000
	it := config.StorageClassIntelligentTiering

	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	counted, err := m.EstimateOperationCost(ctx, "upload", 10, objects, it, "us-east-1")
	require.NoError(t, err)
	assumed, err := m.EstimateOperationCost(ctx, "upload", 10, 0, it, "us-east-1")
	require.NoError(t, err)
	require.Greater(t, counted.TotalCost, assumed.TotalCost+0.05, "10,000 objects' fee and PUTs")

	// A budget between the two: the count is refused, the assumption isn't.
	budget := (counted.TotalCost + assumed.TotalCost) / 2
	require.NoError(t, m.SetProjectBudget("p", budget, 0, 0.8, 0.75))
	err = m.RecordOperationCost(ctx, "upload", "f", 10*gib, objects, it, "us-east-1", "j", "p", nil)
	var exceeded *BudgetExceededError
	assert.True(t, errors.As(err, &exceeded), "10,000 objects cost %.4f, over %.4f: %v", counted.TotalCost, budget, err)

	isolateBudgetStore(t)
	m, err = NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.RecordOperationCost(ctx, "upload", "f", 10*gib, objects, it, "us-east-1", "j", "p", nil))
	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	require.Len(t, stored.Records, 1)
	assert.InDelta(t, counted.TotalCost, stored.Records[0].Cost, 1e-12, "recorded as the 10,000 objects it stored")
}
