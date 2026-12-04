package cost

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1443: budget and cost mediums in pkg/aws/cost.

// blipPricingClient fails its first fail GetProducts calls (a network blip),
// then answers from the fixture, counting every call.
type blipPricingClient struct {
	*fixturePricingClient
	fail  int32
	calls atomic.Int32
}

func (b *blipPricingClient) GetProducts(ctx context.Context, in *pricing.GetProductsInput, opts ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	if b.calls.Add(1) <= b.fail {
		return nil, errors.New("dial tcp: i/o timeout")
	}
	return b.fixturePricingClient.GetProducts(ctx, in, opts...)
}

// ageCache makes every cached price d older.
func ageCache(pm *PricingManager, d time.Duration) {
	pm.cache.mu.Lock()
	defer pm.cache.mu.Unlock()
	for k, v := range pm.cache.data {
		v.Timestamp = v.Timestamp.Add(-d)
		pm.cache.data[k] = v
	}
}

// TestFallbackPrice_RetriesLiveAfterAFailure: one failed Price List lookup is
// cached as the table's price only briefly, as pricing.Service caches a failed
// fetch (15 minutes), not for the 24-hour cache duration. A long-lived agent
// otherwise priced from the table for a day after one network blip, and with
// require_live_pricing refused every cycle for that day.
func TestFallbackPrice_RetriesLiveAfterAFailure(t *testing.T) {
	ctx := context.Background()
	client := &blipPricingClient{fixturePricingClient: newFixturePricingClient(t), fail: 1}
	pm := newTestPricingManager(t, client)
	pm.warn = func(pricingfallback.Fallback) {}

	_, err := pm.getStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	require.Equal(t, "fallback", pm.storagePriceSource(config.StorageClassStandard, "us-east-1"), "the blip falls back")

	// Within the failure window the fallback is reused: no lookup per price (#657).
	ageCache(pm, 5*time.Minute)
	_, err = pm.getStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, int32(1), client.calls.Load(), "a fallback is reused for a while, not looked up again at once")

	// After it, live is tried again, and answers.
	ageCache(pm, 11*time.Minute)
	got, err := pm.getStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, "aws_api", pm.storagePriceSource(config.StorageClassStandard, "us-east-1"),
		"16 minutes after one failed lookup, the price must be read live again, not taken from the table for 24 hours")
	assert.InDelta(t, 0.023, got, 1e-9)
}

// TestForecast_IdleDaysCount: $10 on three days 30 days apart is $30 over 61
// calendar days, about $0.50 a day. The models indexed only the days with
// records, as if they were consecutive, so they saw $10 a day and forecast
// $330 for 30 days on; the burn rate was $10 a day.
func TestForecast_IdleDaysCount(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.Local)
	reporter := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	for _, back := range []int{60, 30, 0} {
		reporter.RecordCost(CostRecord{Timestamp: now.AddDate(0, 0, -back), ProjectID: "p", Cost: 10, Currency: "USD"})
	}
	fe := NewForecastEngine(reporter)
	fe.now = func() time.Time { return now }

	f, err := fe.GenerateForecast("p", ForecastModelLinear, 30)
	require.NoError(t, err)
	assert.Equal(t, 61, f.HistoricalDays, "61 calendar days, not the 3 with records")
	assert.InDelta(t, 40, f.Predicted30Days, 10, "$30 over 61 days runs at about $0.50/day, not $10")

	// The ensemble's Holt and moving-average parts follow the last day's $10,
	// as they are meant to; they no longer see $10 every day.
	f, err = fe.GenerateForecast("p", ForecastModelEnsemble, 30)
	require.NoError(t, err)
	assert.Less(t, f.Predicted30Days, 150.0)

	burn, err := fe.AnalyzeBurnRate("p", 90)
	require.NoError(t, err)
	assert.InDelta(t, 30.0/61, burn.AverageDailyRate, 1e-9, "the burn rate is over calendar days, idle ones included")
}

// TestForecast_IdleDaysUpToYesterday: the series runs through the last
// complete day, so a project that stopped spending 20 days ago is forecast at
// its real pace, not as if it were still spending $1 a day.
func TestForecast_IdleDaysUpToYesterday(t *testing.T) {
	now := time.Date(2026, 3, 20, 9, 0, 0, 0, time.Local) // spans the US DST change
	reporter := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	for back := 40; back >= 20; back-- {
		reporter.RecordCost(CostRecord{Timestamp: now.AddDate(0, 0, -back), ProjectID: "p", Cost: 1, Currency: "USD"})
	}
	fe := NewForecastEngine(reporter)
	fe.now = func() time.Time { return now }

	f, err := fe.GenerateForecast("p", ForecastModelLinear, 30)
	require.NoError(t, err)
	assert.Equal(t, 40, f.HistoricalDays, "40 days ago through yesterday: today has no record yet")
	assert.Less(t, f.Predicted30Days, 45.0, "idle for 20 days: the pace is well under the $1/day ($51 in 30 days) it was")
}

// failingSaveStore loads empty and refuses every save, as an S3 store whose
// credentials lack s3:PutObject does.
type failingSaveStore struct{}

func (failingSaveStore) Load() (LedgerState, Token, error) {
	return LedgerState{Version: StoreVersion}, "", nil
}
func (failingSaveStore) Save(LedgerState, Token) error {
	return errors.New("AccessDenied: not authorized to perform s3:PutObject")
}

// TestRecordCompletedUpload_ReturnsTheSaveError: a ledger save that fails is
// returned, so the callers' "cost tracking failed" warnings fire. It returned
// nil after one log line, and the spend was lost.
func TestRecordCompletedUpload_ReturnsTheSaveError(t *testing.T) {
	m, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, failingSaveStore{})
	require.NoError(t, err)
	err = m.RecordCompletedUpload(context.Background(), "f", gib, 1, config.StorageClassStandard, "us-east-1", "job", "p", nil)
	require.Error(t, err, "the spend wasn't saved; the caller must hear of it")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.InDelta(t, 0.023, m.GetReporter().GetProjectCosts("p"), 1e-3, "it still counts in this process")
}
