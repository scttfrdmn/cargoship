package s3

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// #1442: the retrieval estimate restore's --max-restore-cost and dry run use
// counts every fee a restore bills: the restore requests, the per-GB retrieval
// of the archive classes, and the per-GB retrieval of GLACIER_IR, STANDARD_IA
// and ONEZONE_IA reads. The rates are the recorded Price List's
// (pkg/aws/pricing/testdata/*.recorded.json; TestRecordedRestorePrices_
// AgreeWithTheTable checks the table against them).

// objectsOf returns n keys of class, each size bytes.
func objectsOf(class s3types.StorageClass, n int, size int64) (map[string]*s3sdk.HeadObjectOutput, []string) {
	heads := make(map[string]*s3sdk.HeadObjectOutput, n)
	keys := make([]string, 0, n)
	for i := range n {
		k := fmt.Sprintf("%s-%04d.tar.zst", class, i)
		heads[k] = &s3sdk.HeadObjectOutput{StorageClass: class, ContentLength: aws.Int64(size)}
		keys = append(keys, k)
	}
	return heads, keys
}

const mib = int64(1024 * 1024)

// TestCheck_CountsRestoreRequestFees: 1,000 GLACIER chunks of 10 MiB at
// Expedited bill $10.00 of restore requests ($10 per 1,000) and $0.29 of
// retrieval ($0.03 per GB). The estimate was $0.29.
func TestCheck_CountsRestoreRequestFees(t *testing.T) {
	heads, keys := objectsOf(s3types.StorageClassGlacier, 1000, 10*mib)
	report, err := NewGlacierRestorer(&mockGlacierClient{heads: heads}, 0).
		Check(context.Background(), "b", keys, RestoreTierExpedited)
	require.NoError(t, err)

	perGB := 1000 * 10.0 / 1024 * 0.03 // 9.77 GB at $0.03
	assert.InDelta(t, 10.0+perGB, report.EstimatedCostUSD, 1e-9,
		"the estimate must include 1,000 Expedited restore requests at $10 per 1,000")
}

// TestCheck_RestoreRequestFeesByClassAndTier: each class and tier's request
// fee, per 1,000: GLACIER Standard $0.05, Bulk $0; DEEP_ARCHIVE Standard
// $0.10, Bulk $0.025.
func TestCheck_RestoreRequestFeesByClassAndTier(t *testing.T) {
	for _, tt := range []struct {
		class    s3types.StorageClass
		tier     RestoreTier
		requests float64 // per 1,000
		perGB    float64
	}{
		{s3types.StorageClassGlacier, RestoreTierStandard, 0.05, 0.01},
		{s3types.StorageClassGlacier, RestoreTierBulk, 0, 0},
		{s3types.StorageClassDeepArchive, RestoreTierStandard, 0.10, 0.02},
		{s3types.StorageClassDeepArchive, RestoreTierBulk, 0.025, 0.0025},
	} {
		t.Run(string(tt.class)+"/"+string(tt.tier), func(t *testing.T) {
			heads, keys := objectsOf(tt.class, 2000, 512*mib)
			report, err := NewGlacierRestorer(&mockGlacierClient{heads: heads}, 0).
				Check(context.Background(), "b", keys, tt.tier)
			require.NoError(t, err)
			want := 2*tt.requests + 1000*tt.perGB // 2,000 requests; 1,000 GB
			assert.InDelta(t, want, report.EstimatedCostUSD, 1e-9)
		})
	}
}

// TestCheck_CountsInstantAndInfrequentAccessRetrieval: GLACIER_IR,
// STANDARD_IA and ONEZONE_IA objects are readable at once, but each GB read
// bills a retrieval fee: $0.03 (Retrieval-GIR) and $0.01 (Retrieval-SIA,
// Retrieval-ZIA). They were counted at $0; STANDARD reads are free.
func TestCheck_CountsInstantAndInfrequentAccessRetrieval(t *testing.T) {
	gib := 1024 * mib
	for _, tt := range []struct {
		class s3types.StorageClass
		want  float64 // 100 GiB
	}{
		{s3types.StorageClassGlacierIr, 3.00},
		{s3types.StorageClassStandardIa, 1.00},
		{s3types.StorageClassOnezoneIa, 1.00},
		{s3types.StorageClassStandard, 0},
		{s3types.StorageClassIntelligentTiering, 0},
	} {
		t.Run(string(tt.class), func(t *testing.T) {
			heads, keys := objectsOf(tt.class, 100, gib)
			report, err := NewGlacierRestorer(&mockGlacierClient{heads: heads}, 0).
				Check(context.Background(), "b", keys, RestoreTierStandard)
			require.NoError(t, err)
			assert.True(t, report.AllAccessible(), "nothing to restore")
			assert.InDelta(t, tt.want, report.EstimatedCostUSD, 1e-9)
		})
	}
}

// TestCheck_RetrievalFeesNetOfTheContract: the request fee and the IR
// retrieval fee are net of the contract (#1398): a retrieval discount takes
// half off both, and a retrieval_per_gb override replaces GLACIER_IR's per-GB
// fee but not GLACIER's request fee.
func TestCheck_RetrievalFeesNetOfTheContract(t *testing.T) {
	gib := 1024 * mib
	heads, keys := objectsOf(s3types.StorageClassGlacier, 1000, 10*mib)
	ir, irKeys := objectsOf(s3types.StorageClassGlacierIr, 10, gib)
	for k, v := range ir {
		heads[k] = v
	}
	keys = append(keys, irKeys...)
	client := &mockGlacierClient{heads: heads}

	half := NewGlacierRestorer(client, 0)
	half.Contract = pricing.NewContract(&config.PricingConfig{
		Discounts: []config.Discount{{Name: "PPA retrieval", Percent: 50, Components: []string{config.PriceComponentRetrieval}}},
	})
	report, err := half.Check(context.Background(), "b", keys, RestoreTierExpedited)
	require.NoError(t, err)
	list := 10.0 + 1000*10.0/1024*0.03 + 10*0.03
	assert.InDelta(t, list, report.RetrievalListNet.ListCost, 1e-9)
	assert.InDelta(t, list/2, report.EstimatedCostUSD, 1e-9)
	assert.Equal(t, []string{"PPA retrieval"}, report.DiscountsApplied)

	override := 0.001
	ov := NewGlacierRestorer(client, 0)
	ov.Contract = pricing.NewContract(&config.PricingConfig{
		PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassGlacierIR: {RetrievalPerGB: &override}},
	})
	report, err = ov.Check(context.Background(), "b", keys, RestoreTierExpedited)
	require.NoError(t, err)
	assert.InDelta(t, 10.0+1000*10.0/1024*0.03+10*0.001, report.EstimatedCostUSD, 1e-9)
}
