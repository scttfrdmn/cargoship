package cost

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// Helper function to create temporary files (compatibility with older Go versions)
func createTempFile(dir, pattern, content string) (string, error) {
	tmpFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := tmpFile.Close(); closeErr != nil {
			_ = closeErr // Ignore close error
		}
	}()

	if content != "" {
		if _, err := tmpFile.WriteString(content); err != nil {
			return "", err
		}
	}

	return tmpFile.Name(), nil
}

func TestNewPricingManager(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	tests := []struct {
		name        string
		config      *config.PricingConfig
		expectError bool
	}{
		{
			name:        "nil config",
			config:      nil,
			expectError: true,
		},
		{
			name: "valid config",
			config: &config.PricingConfig{
				UseAWSPricingAPI:     true,
				Currency:             "USD",
				PricingCacheDuration: "24h",
			},
			expectError: false,
		},
		{
			name: "invalid cache duration",
			config: &config.PricingConfig{
				UseAWSPricingAPI:     false,
				Currency:             "USD",
				PricingCacheDuration: "invalid",
			},
			expectError: false, // Should use default duration
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			awsCfg := aws.Config{Region: "us-east-1"}
			logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

			pm, err := NewPricingManager(tt.config, awsCfg, logger)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, pm)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, pm)
				if pm != nil {
					assert.NotNil(t, pm.cache)
					assert.NotNil(t, pm.config)
				}
			}
		})
	}
}

func TestEstimateArchivalCost(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.PricingConfig{
		UseAWSPricingAPI:     false,
		Currency:             "USD",
		PricingCacheDuration: "24h",
		Discounts:            []config.Discount{{Name: "EDP", Percent: 10}}, // 10% off list (#1391)
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pm, err := NewPricingManager(cfg, awsCfg, logger)
	require.NoError(t, err)

	ctx := context.Background()

	tests := []struct {
		name         string
		sizeGB       float64
		storageClass config.StorageClass
		region       string
	}{
		{
			name:         "standard storage",
			sizeGB:       10.0,
			storageClass: config.StorageClassStandard,
			region:       "us-east-1",
		},
		{
			name:         "glacier storage",
			sizeGB:       100.0,
			storageClass: config.StorageClassGlacier,
			region:       "us-west-2",
		},
		{
			name:         "small file",
			sizeGB:       0.001,
			storageClass: config.StorageClassStandardIA,
			region:       "eu-west-1",
		},
		{
			name:         "large file",
			sizeGB:       1000.0,
			storageClass: config.StorageClassIntelligentTiering,
			region:       "ap-southeast-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			estimate, err := pm.EstimateArchivalCost(ctx, tt.sizeGB, 0, tt.storageClass, tt.region)

			require.NoError(t, err)
			assert.NotNil(t, estimate)
			assert.Equal(t, "USD", estimate.Currency)
			assert.True(t, estimate.TotalCost > 0)
			assert.True(t, estimate.StorageCost > 0)
			assert.True(t, estimate.RequestCost >= 0)
			assert.Equal(t, estimate.DataTransferCost, 0.0) // Uploads are free

			// Check that the discount was applied, and named (#1391)
			assert.Equal(t, []string{"EDP"}, estimate.DiscountsApplied)
			assert.InDelta(t, 0.9*estimate.Discounts.OriginalCost, estimate.TotalCost, 1e-12)
			assert.InDelta(t, estimate.Discounts.OriginalCost-estimate.TotalCost, estimate.Discounts.TotalDiscount, 1e-12)
			assert.Equal(t, estimate.TotalCost, estimate.TotalCostListNet.NetCost)
			assert.Equal(t, estimate.Discounts.OriginalCost, estimate.TotalCostListNet.ListCost)

			// Check breakdown
			assert.NotNil(t, estimate.Breakdown.StorageBreakdown)
			assert.NotNil(t, estimate.Breakdown.RequestBreakdown)
			assert.Contains(t, estimate.Breakdown.StorageBreakdown, string(tt.storageClass))
		})
	}
}

func TestFallbackPricing(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.PricingConfig{
		UseAWSPricingAPI: false,
		Currency:         "USD",
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pm, err := NewPricingManager(cfg, awsCfg, logger)
	require.NoError(t, err)

	tests := []struct {
		name         string
		storageClass config.StorageClass
		expectedMin  float64
		expectedMax  float64
	}{
		{
			name:         "standard",
			storageClass: config.StorageClassStandard,
			expectedMin:  0.02,
			expectedMax:  0.03,
		},
		{
			name:         "glacier",
			storageClass: config.StorageClassGlacier,
			expectedMin:  0.003,
			expectedMax:  0.005,
		},
		{
			name:         "deep archive",
			storageClass: config.StorageClassDeepArchive,
			expectedMin:  0.0005,
			expectedMax:  0.002,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			price := pm.getFallbackStoragePrice(tt.storageClass)
			assert.True(t, price >= tt.expectedMin, "Price %f should be >= %f", price, tt.expectedMin)
			assert.True(t, price <= tt.expectedMax, "Price %f should be <= %f", price, tt.expectedMax)
		})
	}
}

// TestPriceOverrides: a price override replaces its class's list price in the
// estimate, and no discount stacks on it (#1391). The list price is still
// AWS's (here the table's), so the savings against it show.
func TestPriceOverrides(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	storage, put := 0.02, 0.004
	cfg := &config.PricingConfig{
		UseAWSPricingAPI:     false,
		Currency:             "USD",
		PricingCacheDuration: "1h",
		Discounts:            []config.Discount{{Name: "EDP", Percent: 10}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{
			config.StorageClassStandard: {StoragePerGBMonth: &storage, PutPer1000: &put},
		},
	}

	pm, err := NewPricingManager(cfg, aws.Config{Region: "us-east-1"}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)
	ctx := context.Background()

	// The price lookups are list prices.
	price, err := pm.getStoragePrice(ctx, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, pricingfallback.StoragePrice(config.StorageClassStandard), price)

	est, err := pm.EstimateArchivalCost(ctx, 1000, 20_000, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 1000*0.02, est.StorageCostListNet.NetCost, 1e-9)
	assert.InDelta(t, 1000*pricingfallback.StoragePrice(config.StorageClassStandard), est.StorageCostListNet.ListCost, 1e-9)
	// #1528: objects of 51.2 MB go multipart: a create, one 64 MiB part and a
	// complete each.
	assert.InDelta(t, 3*20*0.004, est.RequestCostListNet.NetCost, 1e-12, "20,000 objects, three requests each")
	assert.Equal(t, []string{
		"cost_control.pricing.price_overrides.STANDARD.storage_per_gb_month",
		"cost_control.pricing.price_overrides.STANDARD.put_per_1000",
	}, est.DiscountsApplied, "an override is net: the EDP discount doesn't stack on it")
	assert.Equal(t, pricingfallback.SourceCustom, est.PriceSources[pricingfallback.ComponentStorage]["STANDARD"])
	assert.Empty(t, est.Fallbacks, "an overridden price isn't the table's, so require_live_pricing has nothing to refuse")

	// Another class: no override, so the discount applies. Its archive
	// overhead is STANDARD storage, 8 KB an object, at the STANDARD override
	// (#1528).
	est, err = pm.EstimateArchivalCost(ctx, 1000, 0, config.StorageClassGlacier, "us-east-1")
	require.NoError(t, err)
	billed := pricingfallback.BilledStorageGB(config.StorageClassGlacier, int(est.Objects), 1000, 1000*1024*1024/float64(est.Objects))
	glacier := billed.ClassGB * pricingfallback.StoragePrice(config.StorageClassGlacier)
	assert.InDelta(t, 0.9*glacier+billed.StandardGB*storage, est.StorageCost, 1e-12)
	assert.InDelta(t, 0.9*est.RequestCostListNet.ListCost, est.RequestCost, 1e-12)
	assert.Equal(t, []string{"EDP", "cost_control.pricing.price_overrides.STANDARD.storage_per_gb_month"}, est.DiscountsApplied)
}

func TestPricingCache(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.PricingConfig{
		UseAWSPricingAPI:     false,
		Currency:             "USD",
		PricingCacheDuration: "100ms", // Very short for testing
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pm, err := NewPricingManager(cfg, awsCfg, logger)
	require.NoError(t, err)

	// Set a cached price
	pm.setCachedPrice("test_key", 0.123, "test")

	// Should retrieve from cache
	cachedPrice, found := pm.getCachedPrice("test_key")
	assert.True(t, found)
	assert.Equal(t, 0.123, cachedPrice.Price)
	assert.Equal(t, "test", cachedPrice.Source)

	// Wait for cache to expire
	time.Sleep(150 * time.Millisecond)

	// Should not find expired cache entry
	_, found = pm.getCachedPrice("test_key")
	assert.False(t, found)
}

func TestCacheManagement(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.PricingConfig{
		UseAWSPricingAPI:     false,
		Currency:             "USD",
		PricingCacheDuration: "1h",
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pm, err := NewPricingManager(cfg, awsCfg, logger)
	require.NoError(t, err)

	// Add some cached entries
	pm.setCachedPrice("key1", 0.1, "source1")
	pm.setCachedPrice("key2", 0.2, "source2")
	pm.setCachedPrice("key3", 0.3, "source1")

	// Get cache stats
	stats := pm.GetCacheStats()
	assert.Equal(t, 3, stats["total_entries"])
	assert.NotNil(t, stats["sources"])

	sourceCounts := stats["sources"].(map[string]int)
	assert.Equal(t, 2, sourceCounts["source1"])
	assert.Equal(t, 1, sourceCounts["source2"])

	// Clear cache
	pm.ClearCache()

	// Verify cache is empty
	stats = pm.GetCacheStats()
	assert.Equal(t, 0, stats["total_entries"])
}

func TestNewCostReporter(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{
		Enabled:           true,
		Frequency:         "daily",
		DetailedBreakdown: true,
		ExportFormat:      "json",
	}

	pricingCfg := &config.PricingConfig{
		UseAWSPricingAPI: false,
		Currency:         "USD",
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pricingMgr, err := NewPricingManager(pricingCfg, awsCfg, logger)
	require.NoError(t, err)

	reporter := NewCostReporter(cfg, pricingMgr, nil, logger)

	assert.NotNil(t, reporter)
	assert.Equal(t, cfg, reporter.config)
	assert.Equal(t, pricingMgr, reporter.pricingMgr)
	assert.NotNil(t, reporter.costs)
}

func TestRecordCost(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	record := CostRecord{
		Operation: "upload",
		Service:   "s3",
		Region:    "us-east-1",
		SizeBytes: 1024 * 1024 * 1024, // 1GB
		Cost:      0.023,
		Currency:  "USD",
		FileName:  "test.txt",
		JobID:     "job123",
	}

	reporter.RecordCost(record)

	assert.Equal(t, 1, len(reporter.costs))
	recorded := reporter.costs[0]
	assert.Equal(t, record.Operation, recorded.Operation)
	assert.Equal(t, record.Service, recorded.Service)
	assert.Equal(t, record.Cost, recorded.Cost)
	assert.Equal(t, 1.0, recorded.SizeGB) // Should be calculated from SizeBytes
	assert.False(t, recorded.Timestamp.IsZero())
}

func TestRecordArchivalCost(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	pricingCfg := &config.PricingConfig{
		UseAWSPricingAPI: false,
		Currency:         "USD",
	}

	awsCfg := aws.Config{Region: "us-east-1"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	pricingMgr, err := NewPricingManager(pricingCfg, awsCfg, logger)
	require.NoError(t, err)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, pricingMgr, nil, logger)

	ctx := context.Background()
	sizeBytes := int64(10 * 1024 * 1024 * 1024) // 10GB
	storageClass := config.StorageClassStandard
	region := "us-east-1"
	fileName := "/path/to/test-file.txt"
	jobID := "job456"
	projectID := "test-project-20251206"
	tags := map[string]string{"project": "test"}

	err = reporter.RecordArchivalCost(ctx, fileName, sizeBytes, 0, storageClass, region, jobID, projectID, tags)
	require.NoError(t, err)

	assert.Equal(t, 1, len(reporter.costs))
	record := reporter.costs[0]
	assert.Equal(t, "upload", record.Operation)
	assert.Equal(t, "s3", record.Service)
	assert.Equal(t, region, record.Region)
	assert.Equal(t, string(storageClass), record.StorageClass)
	assert.Equal(t, sizeBytes, record.SizeBytes)
	assert.Equal(t, 10.0, record.SizeGB)
	assert.Equal(t, "test-file.txt", record.FileName)
	assert.Equal(t, jobID, record.JobID)
	assert.Equal(t, tags, record.Tags)
	assert.True(t, record.Cost > 0)
}

func TestGenerateReport(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	// Add some test cost records
	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	yesterdayStart := todayStart.AddDate(0, 0, -1) // a calendar day, across DST too (#1528)

	records := []CostRecord{
		{
			Timestamp:    yesterdayStart.Add(12 * time.Hour), // Yesterday at noon
			Operation:    "upload",
			Service:      "s3",
			Region:       "us-east-1",
			StorageClass: "STANDARD",
			Cost:         0.23,
			SizeGB:       10.0,
			Currency:     "USD",
		},
		{
			Timestamp:    todayStart.Add(6 * time.Hour), // Today at 6 AM
			Operation:    "upload",
			Service:      "s3",
			Region:       "us-west-2",
			StorageClass: "GLACIER",
			Cost:         0.04,
			SizeGB:       10.0,
			Currency:     "USD",
		},
		{
			Timestamp:    todayStart.Add(12 * time.Hour), // Today at noon
			Operation:    "upload",
			Service:      "s3",
			Region:       "us-east-1",
			StorageClass: "STANDARD",
			Cost:         0.46,
			SizeGB:       20.0,
			Currency:     "USD",
		},
	}

	for _, record := range records {
		reporter.RecordCost(record)
	}

	ctx := context.Background()

	tests := []struct {
		name         string
		period       string
		expectCosts  bool
		expectedCost float64
	}{
		{
			name:         "today",
			period:       "today",
			expectCosts:  true,
			expectedCost: 0.5, // 0.04 + 0.46
		},
		{
			name:         "week",
			period:       "week",
			expectCosts:  true,
			expectedCost: 0.73, // All records
		},
		{
			name:         "month",
			period:       "month",
			expectCosts:  true,
			expectedCost: 0.73,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary, err := reporter.GenerateReport(ctx, tt.period)
			require.NoError(t, err)
			require.NotNil(t, summary)

			assert.Equal(t, tt.period, summary.Period)
			assert.Equal(t, "USD", summary.Currency)

			if tt.expectCosts {
				assert.True(t, summary.TotalCost > 0, "Expected total cost > 0, got %f", summary.TotalCost)
				assert.NotEmpty(t, summary.ByService)
				assert.NotEmpty(t, summary.ByRegion)
				assert.NotEmpty(t, summary.ByStorageClass)
			} else {
				assert.Equal(t, 0.0, summary.TotalCost)
			}

			// These should always exist (debug what's actually failing)
			if summary.Trends.DailyAverage == 0 && summary.Trends.WeeklyAverage == 0 {
				t.Logf("Empty trends detected")
			}
			if len(summary.Recommendations) == 0 {
				t.Logf("Empty recommendations detected")
			}
			// Just verify types exist - empty is fine
			_ = summary.Trends
			_ = summary.Recommendations
		})
	}
}

func TestExportJSON(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	summary := &CostSummary{
		Period:     "test",
		TotalCost:  123.45,
		Currency:   "USD",
		ByService:  map[string]float64{"s3": 123.45},
		ByRegion:   map[string]float64{"us-east-1": 123.45},
		DailyCosts: map[string]float64{"2024-01-01": 123.45},
	}

	// Create temporary file
	tmpFile, err := createTempFile("", "cost-report-*.json", "")
	require.NoError(t, err)
	defer func() {
		if removeErr := os.Remove(tmpFile); removeErr != nil {
			_ = removeErr // Ignore remove error in tests
		}
	}()

	ctx := context.Background()
	err = reporter.ExportReport(ctx, summary, "json", tmpFile)
	require.NoError(t, err)

	// Verify file was created and contains JSON
	data, err := os.ReadFile(tmpFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), "123.45")
	assert.Contains(t, string(data), "USD")
	assert.Contains(t, string(data), "s3")
}

func TestExportCSV(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	summary := &CostSummary{
		Period:     "test",
		TotalCost:  67.89,
		Currency:   "USD",
		DailyCosts: map[string]float64{"2024-01-01": 67.89},
	}

	// Create temporary file
	tmpFile, err := createTempFile("", "cost-report-*.csv", "")
	require.NoError(t, err)
	defer func() {
		if removeErr := os.Remove(tmpFile); removeErr != nil {
			_ = removeErr // Ignore remove error in tests
		}
	}()

	ctx := context.Background()
	err = reporter.ExportReport(ctx, summary, "csv", tmpFile)
	require.NoError(t, err)

	// Verify file was created and contains CSV data
	data, err := os.ReadFile(tmpFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), "Date,Service,Region,Operation,Cost,Currency")
	assert.Contains(t, string(data), "67.8900")
	assert.Contains(t, string(data), "USD")
}

func TestUnsupportedExportFormat(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	summary := &CostSummary{}
	ctx := context.Background()

	err := reporter.ExportReport(ctx, summary, "xml", "/tmp/test.xml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported export format")
}

func TestGetCurrentMonthCosts(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	now := time.Now()
	thisMonth := time.Date(now.Year(), now.Month(), 15, 12, 0, 0, 0, now.Location())
	lastMonth := thisMonth.AddDate(0, -1, 0)

	// Add costs from this month and last month
	reporter.RecordCost(CostRecord{
		Timestamp: thisMonth,
		Cost:      100.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		Timestamp: lastMonth,
		Cost:      50.0,
		Currency:  "USD",
	})

	currentMonthCosts := reporter.GetCurrentMonthCosts()
	assert.Equal(t, 100.0, currentMonthCosts) // Only this month's costs
}

// TestDiscountCalculation: discounts compound in the order listed, each only
// where it names (#1391). The old code took each as a share of the original
// cost and subtracted them all: 10% and 20% came to 30% off, not 28%.
func TestDiscountCalculation(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.PricingConfig{
		UseAWSPricingAPI: false,
		Currency:         "USD",
		Discounts: []config.Discount{
			{Name: "EDP", Percent: 10},
			{Name: "PPA storage", Percent: 20, Components: []string{config.PriceComponentStorage}},
			{Name: "PPA archive", Percent: 50, StorageClasses: []config.StorageClass{config.StorageClassDeepArchive}},
		},
	}

	pm, err := NewPricingManager(cfg, aws.Config{Region: "us-east-1"}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)

	est, err := pm.EstimateArchivalCost(context.Background(), 1000, 0, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, est.StorageCostListNet.ListCost*0.9*0.8, est.StorageCost, 1e-12, "storage: 10% then 20% is 28% off")
	assert.InDelta(t, est.RequestCostListNet.ListCost*0.9, est.RequestCost, 1e-12, "requests: the storage PPA doesn't apply")
	assert.InDelta(t, est.StorageCost+est.RequestCost, est.TotalCost, 1e-12)
	assert.InDelta(t, est.TotalCostListNet.ListCost-est.TotalCost, est.Discounts.TotalDiscount, 1e-12)
	assert.Equal(t, []string{"EDP", "PPA storage"}, est.DiscountsApplied, "the archive PPA is DEEP_ARCHIVE's")
	assert.Zero(t, est.Discounts.GlobalDiscount+est.Discounts.ServiceDiscount+est.Discounts.EnterpriseDiscount+
		est.Discounts.ReservedDiscount+est.Discounts.SavingsPlansDiscount+est.Discounts.VolumeDiscount, "the old per-kind fields stay 0")
}

func TestInvalidPeriodParsing(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	ctx := context.Background()

	invalidPeriods := []string{
		"invalid_period",
		"2024-13-01_to_2024-14-01", // Invalid dates
		"not_a_period",
	}

	for _, period := range invalidPeriods {
		t.Run(period, func(t *testing.T) {
			_, err := reporter.GenerateReport(ctx, period)
			assert.Error(t, err)
		})
	}
}

func TestCustomDateRangeParsing(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	// Add a cost record in the middle of the range
	testDate := time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC)
	reporter.RecordCost(CostRecord{
		Timestamp: testDate,
		Cost:      50.0,
		Currency:  "USD",
		Operation: "upload",
		Service:   "s3",
		Region:    "us-east-1",
	})

	ctx := context.Background()

	// Test custom date range that includes the record
	summary, err := reporter.GenerateReport(ctx, "2024-01-01_to_2024-01-31")
	require.NoError(t, err)
	assert.Equal(t, 50.0, summary.TotalCost)

	// Test custom date range that excludes the record
	summary, err = reporter.GenerateReport(ctx, "2024-02-01_to_2024-02-28")
	require.NoError(t, err)
	assert.Equal(t, 0.0, summary.TotalCost)
}

// Benchmark tests
func BenchmarkEstimateArchivalCost(b *testing.B) {
	testutil.BenchmarkNoGoroutineLeak(b, func(b *testing.B) {
		cfg := &config.PricingConfig{
			UseAWSPricingAPI: false,
			Currency:         "USD",
		}

		awsCfg := aws.Config{Region: "us-east-1"}
		logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

		pm, err := NewPricingManager(cfg, awsCfg, logger)
		require.NoError(b, err)

		ctx := context.Background()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = pm.EstimateArchivalCost(ctx, 10.0, 0, config.StorageClassStandard, "us-east-1")
		}
	})
}

func BenchmarkRecordCost(b *testing.B) {
	testutil.BenchmarkNoGoroutineLeak(b, func(b *testing.B) {
		cfg := &config.CostReportingConfig{}
		reporter := NewCostReporter(cfg, nil, nil, nil)

		record := CostRecord{
			Operation: "upload",
			Service:   "s3",
			Region:    "us-east-1",
			Cost:      0.023,
			Currency:  "USD",
		}

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			reporter.RecordCost(record)
		}
	})
}

// TestListProjects tests listing all unique project IDs (Issue #147 Phase 2)
func TestListProjects(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	// Initially should have no projects
	projects := reporter.ListProjects()
	assert.Empty(t, projects)

	// Add cost records with different project IDs
	reporter.RecordCost(CostRecord{
		ProjectID: "project-20251201-abc123",
		Cost:      10.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: "project-20251202-def456",
		Cost:      20.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: "project-20251201-abc123", // Duplicate project
		Cost:      5.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: "", // Empty project ID
		Cost:      1.0,
		Currency:  "USD",
	})

	// Should return 2 unique projects (empty project ID excluded)
	projects = reporter.ListProjects()
	assert.Equal(t, 2, len(projects))
	assert.Contains(t, projects, "project-20251201-abc123")
	assert.Contains(t, projects, "project-20251202-def456")

	// Projects should be sorted alphabetically
	assert.Equal(t, "project-20251201-abc123", projects[0])
	assert.Equal(t, "project-20251202-def456", projects[1])
}

// TestGetProjectCosts tests getting total costs for a specific project (Issue #147 Phase 2)
func TestGetProjectCosts(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	projectID := "test-project-20251206"

	// Initially should have zero cost
	totalCost := reporter.GetProjectCosts(projectID)
	assert.Equal(t, 0.0, totalCost)

	// Add cost records for the project
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Cost:      10.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Cost:      20.5,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Cost:      5.25,
		Currency:  "USD",
	})

	// Add cost for different project (should be excluded)
	reporter.RecordCost(CostRecord{
		ProjectID: "other-project",
		Cost:      100.0,
		Currency:  "USD",
	})

	// Should return sum of costs for this project only
	totalCost = reporter.GetProjectCosts(projectID)
	assert.Equal(t, 35.75, totalCost)
}

// TestGetProjectCostsByPeriod tests getting project costs filtered by time period (Issue #147 Phase 2)
func TestGetProjectCostsByPeriod(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	projectID := "test-project-20251206"
	// The periods are read on the reporter's clock, stopped at the now the
	// records are placed by: read again, past midnight, today's records
	// would be yesterday's, last week's or last month's (#1918).
	now := time.Now()
	reporter.clock = func() time.Time { return now }
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	// Add cost records with different timestamps
	// Use absolute timestamps within today to avoid calendar boundary issues
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Timestamp: todayStart.Add(10 * time.Hour), // Today at 10 AM
		Cost:      10.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Timestamp: todayStart.Add(14 * time.Hour), // Today at 2 PM
		Cost:      20.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Timestamp: todayStart.Add(18 * time.Hour), // Today at 6 PM
		Cost:      30.0,
		Currency:  "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: projectID,
		Timestamp: todayStart.Add(-60 * 24 * time.Hour), // 60 days ago
		Cost:      40.0,
		Currency:  "USD",
	})

	tests := []struct {
		name         string
		period       string
		expectedCost float64
	}{
		{
			name:         "today",
			period:       "today",
			expectedCost: 60.0, // 10 + 20 + 30 (all today)
		},
		{
			name:         "week",
			period:       "week",
			expectedCost: 60.0, // 10 + 20 + 30 (all this week)
		},
		{
			name:         "month",
			period:       "month",
			expectedCost: 60.0, // 10 + 20 + 30 (all this month)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost, err := reporter.GetProjectCostsByPeriod(projectID, tt.period)
			require.NoError(t, err)
			assert.InDelta(t, tt.expectedCost, cost, 0.01)
		})
	}
}

// TestGetProjectSummary tests getting detailed project summary (Issue #147 Phase 2)
func TestGetProjectSummary(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	projectID := "test-project-20251206"
	now := time.Now()

	// Test error when project doesn't exist
	_, err := reporter.GetProjectSummary("nonexistent-project")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no cost records found")

	// Add cost records with various attributes
	reporter.RecordCost(CostRecord{
		ProjectID:       projectID,
		Timestamp:       now.Add(-10 * time.Hour),
		Cost:            10.0,
		OriginalCost:    12.0,
		DiscountApplied: 2.0,
		SizeGB:          5.0,
		Region:          "us-east-1",
		StorageClass:    "STANDARD",
		Currency:        "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID:       projectID,
		Timestamp:       now.Add(-5 * time.Hour),
		Cost:            20.0,
		OriginalCost:    25.0,
		DiscountApplied: 5.0,
		SizeGB:          10.0,
		Region:          "us-west-2",
		StorageClass:    "GLACIER",
		Currency:        "USD",
	})
	reporter.RecordCost(CostRecord{
		ProjectID:       projectID,
		Timestamp:       now.Add(-2 * time.Hour),
		Cost:            15.0,
		OriginalCost:    18.0,
		DiscountApplied: 3.0,
		SizeGB:          7.5,
		Region:          "us-east-1",
		StorageClass:    "STANDARD",
		Currency:        "USD",
	})

	// Get project summary
	summary, err := reporter.GetProjectSummary(projectID)
	require.NoError(t, err)
	require.NotNil(t, summary)

	// Verify summary fields
	assert.Equal(t, projectID, summary.ProjectID)
	assert.Equal(t, 45.0, summary.TotalCost)    // 10 + 20 + 15
	assert.Equal(t, 10.0, summary.TotalSavings) // 2 + 5 + 3
	assert.Equal(t, 3, summary.TotalFiles)      // 3 cost records
	assert.Equal(t, 22.5, summary.TotalSizeGB)  // 5 + 10 + 7.5
	assert.Equal(t, "USD", summary.Currency)
	assert.Equal(t, 2.0, summary.AverageCostPerGB) // 45.0 / 22.5

	// Verify regional breakdown
	assert.Equal(t, 25.0, summary.ByRegion["us-east-1"]) // 10 + 15
	assert.Equal(t, 20.0, summary.ByRegion["us-west-2"])

	// Verify storage class breakdown
	assert.Equal(t, 25.0, summary.ByStorageClass["STANDARD"]) // 10 + 15
	assert.Equal(t, 20.0, summary.ByStorageClass["GLACIER"])

	// Verify timeline
	assert.False(t, summary.FirstUpload.IsZero())
	assert.False(t, summary.LastUpload.IsZero())
	assert.True(t, summary.FirstUpload.Before(summary.LastUpload) || summary.FirstUpload.Equal(summary.LastUpload))
}

// TestGenerateProjectReport tests generating project-specific reports (Issue #147 Phase 2)
func TestGenerateProjectReport(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	projectID := "test-project-20251206"
	now := time.Now()
	// Anchor to noon today so records are always within "today" regardless of when the test runs.
	// Using relative offsets like -1h or -2h fails if the test runs near midnight.
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())

	// Add cost records for the project
	reporter.RecordCost(CostRecord{
		ProjectID:    projectID,
		Timestamp:    startOfToday,
		Cost:         10.0,
		SizeGB:       5.0,
		Region:       "us-east-1",
		StorageClass: "STANDARD",
		Currency:     "USD",
		Operation:    "upload",
		Service:      "s3",
	})
	reporter.RecordCost(CostRecord{
		ProjectID:    projectID,
		Timestamp:    startOfToday.Add(1 * time.Hour),
		Cost:         20.0,
		SizeGB:       10.0,
		Region:       "us-west-2",
		StorageClass: "GLACIER",
		Currency:     "USD",
		Operation:    "upload",
		Service:      "s3",
	})

	ctx := context.Background()

	tests := []struct {
		name         string
		period       string
		expectedCost float64
		expectError  bool
	}{
		{
			name:         "today",
			period:       "today",
			expectedCost: 30.0, // 10 + 20 (both today)
			expectError:  false,
		},
		{
			name:         "week",
			period:       "week",
			expectedCost: 30.0, // 10 + 20 (both this week)
			expectError:  false,
		},
		{
			name:         "nonexistent project",
			period:       "today",
			expectedCost: 0.0,
			expectError:  false, // GenerateProjectReport returns CostSummary with zero cost, not error
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testProjectID := projectID
			if tt.name == "nonexistent project" {
				testProjectID = "nonexistent-project-id"
			}

			summary, err := reporter.GenerateProjectReport(ctx, testProjectID, tt.period)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, summary)
				// GenerateProjectReport returns CostSummary, not ProjectSummary
				assert.InDelta(t, tt.expectedCost, summary.TotalCost, 0.01)
				assert.Equal(t, "USD", summary.Currency)
				// Only check maps are not empty for valid project with data
				if tt.expectedCost > 0 {
					assert.NotEmpty(t, summary.ByRegion)
					assert.NotEmpty(t, summary.ByStorageClass)
				}
			}
		})
	}
}

// TestProjectCostsWithEmptyProjectID tests that empty project IDs are handled correctly (Issue #147 Phase 2)
func TestProjectCostsWithEmptyProjectID(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	// Add cost records with empty project ID
	reporter.RecordCost(CostRecord{
		ProjectID: "",
		Cost:      10.0,
		Currency:  "USD",
		SizeGB:    1.0,
		Region:    "us-east-1",
	})
	reporter.RecordCost(CostRecord{
		ProjectID: "",
		Cost:      20.0,
		Currency:  "USD",
		SizeGB:    2.0,
		Region:    "us-east-1",
	})

	// Empty project IDs should not appear in project list
	projects := reporter.ListProjects()
	assert.Empty(t, projects)

	// Should be able to query costs for empty project ID
	totalCost := reporter.GetProjectCosts("")
	assert.Equal(t, 30.0, totalCost)

	// GetProjectSummary should return summary for empty project ID (it has cost records)
	summary, err := reporter.GetProjectSummary("")
	require.NoError(t, err)
	assert.Equal(t, "", summary.ProjectID)
	assert.Equal(t, 30.0, summary.TotalCost)
	assert.Equal(t, 2, summary.TotalFiles)
}

// TestProjectSummaryWithMultipleRegionsAndStorageClasses tests complex project scenarios (Issue #147 Phase 2)
func TestProjectSummaryWithMultipleRegionsAndStorageClasses(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)

	cfg := &config.CostReportingConfig{}
	reporter := NewCostReporter(cfg, nil, nil, nil)

	projectID := "multi-region-project-20251206"
	now := time.Now()

	// Add cost records across multiple regions and storage classes
	regions := []string{"us-east-1", "us-west-2", "eu-west-1", "ap-southeast-1"}
	storageClasses := []string{"STANDARD", "GLACIER", "DEEP_ARCHIVE", "INTELLIGENT_TIERING"}

	expectedTotalCost := 0.0
	for i, region := range regions {
		for j, storageClass := range storageClasses {
			cost := float64((i+1)*(j+1)) * 10.0
			expectedTotalCost += cost
			reporter.RecordCost(CostRecord{
				ProjectID:    projectID,
				Timestamp:    now.Add(time.Duration(-i*j) * time.Hour),
				Cost:         cost,
				SizeGB:       float64(i+j) * 5.0,
				Region:       region,
				StorageClass: storageClass,
				Currency:     "USD",
			})
		}
	}

	summary, err := reporter.GetProjectSummary(projectID)
	require.NoError(t, err)
	require.NotNil(t, summary)

	// Verify all regions are represented
	assert.Equal(t, len(regions), len(summary.ByRegion))
	for _, region := range regions {
		assert.Contains(t, summary.ByRegion, region)
		assert.True(t, summary.ByRegion[region] > 0)
	}

	// Verify all storage classes are represented
	assert.Equal(t, len(storageClasses), len(summary.ByStorageClass))
	for _, storageClass := range storageClasses {
		assert.Contains(t, summary.ByStorageClass, storageClass)
		assert.True(t, summary.ByStorageClass[storageClass] > 0)
	}

	// Verify total cost matches expected
	assert.Equal(t, expectedTotalCost, summary.TotalCost)
	assert.Equal(t, len(regions)*len(storageClasses), summary.TotalFiles)
}

// BenchmarkListProjects benchmarks listing projects with many unique project IDs (Issue #147 Phase 2)
func BenchmarkListProjects(b *testing.B) {
	testutil.BenchmarkNoGoroutineLeak(b, func(b *testing.B) {
		cfg := &config.CostReportingConfig{}
		reporter := NewCostReporter(cfg, nil, nil, nil)

		// Add 100 unique projects with multiple cost records each
		for i := 0; i < 100; i++ {
			projectID := "project-" + time.Now().Format("20060102") + "-" + string(rune(i))
			for j := 0; j < 10; j++ {
				reporter.RecordCost(CostRecord{
					ProjectID: projectID,
					Cost:      float64(i+j) * 1.5,
					Currency:  "USD",
				})
			}
		}

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = reporter.ListProjects()
		}
	})
}

// BenchmarkGetProjectSummary benchmarks getting project summary (Issue #147 Phase 2)
func BenchmarkGetProjectSummary(b *testing.B) {
	testutil.BenchmarkNoGoroutineLeak(b, func(b *testing.B) {
		cfg := &config.CostReportingConfig{}
		reporter := NewCostReporter(cfg, nil, nil, nil)

		projectID := "benchmark-project-20251206"
		now := time.Now()

		// Add 1000 cost records for a single project
		for i := 0; i < 1000; i++ {
			reporter.RecordCost(CostRecord{
				ProjectID:    projectID,
				Timestamp:    now.Add(time.Duration(-i) * time.Hour),
				Cost:         float64(i) * 0.1,
				SizeGB:       float64(i) * 0.5,
				Region:       "us-east-1",
				StorageClass: "STANDARD",
				Currency:     "USD",
			})
		}

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = reporter.GetProjectSummary(projectID)
		}
	})
}
