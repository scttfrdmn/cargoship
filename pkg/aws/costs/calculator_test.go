package costs

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// Note: Testing pricing service integration requires interface changes
// For now, we focus on testing the fallback pricing paths

func TestNewCalculator(t *testing.T) {
	calc := NewCalculator("us-east-1")
	if calc == nil {
		t.Fatal("NewCalculator returned nil")
		return
	}

	if calc.region != "us-east-1" {
		t.Errorf("Expected region 'us-east-1', got %s", calc.region)
	}
}

func TestNewCalculatorWithPricing(t *testing.T) {
	// Test with nil pricing service
	calc := NewCalculatorWithPricing("us-west-2", nil)
	if calc == nil {
		t.Fatal("NewCalculatorWithPricing returned nil")
		return
	}

	if calc.region != "us-west-2" {
		t.Errorf("Expected region 'us-west-2', got %s", calc.region)
	}

	if calc.pricingService != nil {
		t.Error("Expected pricingService to be nil")
	}
}

func TestCalculateStorageCost(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name         string
		sizeGB       float64
		storageClass config.StorageClass
		wantMin      float64 // Minimum expected cost
		wantMax      float64 // Maximum expected cost
	}{
		{
			name:         "standard storage 10GB",
			sizeGB:       10.0,
			storageClass: config.StorageClassStandard,
			wantMin:      0.20, // Should be around $0.23
			wantMax:      0.30,
		},
		{
			name:         "deep archive 10GB",
			sizeGB:       10.0,
			storageClass: config.StorageClassDeepArchive,
			wantMin:      0.005, // Should be around $0.0099
			wantMax:      0.015,
		},
		{
			name:         "intelligent tiering 100GB",
			sizeGB:       100.0,
			storageClass: config.StorageClassIntelligentTiering,
			wantMin:      2.0, // Should be around $2.25
			wantMax:      2.5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateStorageCost(ctx, tt.sizeGB, tt.storageClass)

			if cost < tt.wantMin || cost > tt.wantMax {
				t.Errorf("calculateStorageCost() = %v, want between %v and %v",
					cost, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestCalculateTransferCost(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name   string
		sizeGB float64
		want   float64
	}{
		{
			name:   "under 1GB free tier",
			sizeGB: 0.5,
			want:   0.0,
		},
		{
			name:   "exactly 1GB free tier",
			sizeGB: 1.0,
			want:   0.0,
		},
		{
			name:   "5GB with 4GB chargeable",
			sizeGB: 5.0,
			want:   0.36, // 4GB * $0.09/GB
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateTransferCost(ctx, tt.sizeGB)

			if cost != tt.want {
				t.Errorf("calculateTransferCost() = %v, want %v", cost, tt.want)
			}
		})
	}
}

func TestCalculateTransferCostEdgeCases(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name   string
		sizeGB float64
		want   float64
	}{
		{
			name:   "exactly free tier boundary",
			sizeGB: 1.0,
			want:   0.0,
		},
		{
			name:   "just over free tier",
			sizeGB: 1.1,
			want:   0.009000000000000008, // 0.1GB * $0.09/GB (floating point precision)
		},
		{
			name:   "large transfer",
			sizeGB: 100.0,
			want:   8.91, // 99GB * $0.09/GB
		},
		{
			name:   "zero size",
			sizeGB: 0.0,
			want:   0.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateTransferCost(ctx, tt.sizeGB)

			if cost != tt.want {
				t.Errorf("calculateTransferCost() = %v, want %v", cost, tt.want)
			}
		})
	}
}

func TestCalculateRequestCostComprehensive(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name         string
		numRequests  int
		storageClass config.StorageClass
		wantMin      float64
		wantMax      float64
	}{
		{
			name:         "standard 1000 requests",
			numRequests:  1000,
			storageClass: config.StorageClassStandard,
			wantMin:      0.004,
			wantMax:      0.006,
		},
		{
			name:         "deep archive 500 requests",
			numRequests:  500,
			storageClass: config.StorageClassDeepArchive,
			wantMin:      0.020,
			wantMax:      0.030,
		},
		{
			name:         "intelligent tiering 2000 requests",
			numRequests:  2000,
			storageClass: config.StorageClassIntelligentTiering,
			wantMin:      0.008,
			wantMax:      0.012,
		},
		{
			name:         "zero requests",
			numRequests:  0,
			storageClass: config.StorageClassStandard,
			wantMin:      0.0,
			wantMax:      0.0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateRequestCost(ctx, tt.numRequests, tt.storageClass)

			if cost < tt.wantMin || cost > tt.wantMax {
				t.Errorf("calculateRequestCost() = %v, want between %v and %v",
					cost, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestEstimateArchives(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	archives := []s3.Archive{
		{
			Key:             "test1.tar.zst",
			Size:            1024 * 1024 * 1024, // 1GB
			StorageClass:    config.StorageClassStandard,
			OriginalSize:    2 * 1024 * 1024 * 1024, // 2GB original
			CompressionType: "zstd",
			AccessPattern:   "archive",
			RetentionDays:   365,
		},
		{
			Key:             "test2.tar.zst",
			Size:            512 * 1024 * 1024, // 512MB
			StorageClass:    config.StorageClassGlacier,
			OriginalSize:    1024 * 1024 * 1024, // 1GB original
			CompressionType: "zstd",
			AccessPattern:   "rare",
			RetentionDays:   1000,
		},
	}

	estimate, err := calc.EstimateArchives(ctx, archives)
	if err != nil {
		t.Fatalf("EstimateArchives() error = %v", err)
	}

	// Basic sanity checks
	if estimate.TotalSizeGB <= 0 {
		t.Error("Expected TotalSizeGB > 0")
	}

	if estimate.ArchiveCount != 2 {
		t.Errorf("Expected ArchiveCount = 2, got %d", estimate.ArchiveCount)
	}

	if estimate.Region != "us-east-1" {
		t.Errorf("Expected Region = 'us-east-1', got %s", estimate.Region)
	}

	// Storage costs should be reasonable
	if estimate.StorageCosts.Standard <= 0 {
		t.Error("Expected Standard storage cost > 0")
	}

	if estimate.StorageCosts.DeepArchive <= 0 {
		t.Error("Expected Deep Archive storage cost > 0")
	}

	// Deep Archive should be cheaper than Standard
	if estimate.StorageCosts.DeepArchive >= estimate.StorageCosts.Standard {
		t.Error("Expected Deep Archive to be cheaper than Standard")
	}

	// Total costs should be calculated
	if estimate.TotalMonthlyCost <= 0 {
		t.Error("Expected TotalMonthlyCost > 0")
	}

	if estimate.TotalAnnualCost != estimate.TotalMonthlyCost*12 {
		t.Error("TotalAnnualCost should be 12x TotalMonthlyCost")
	}

	// #451: S3 upload/ingress is free — the estimate must not bill transfer for
	// the upload, and the one-time upload cost is the PUT request cost alone.
	if estimate.TransferCosts.Total != 0 {
		t.Errorf("Expected upload transfer cost = 0 (S3 ingress is free), got %v", estimate.TransferCosts.Total)
	}
	// #995: each archive's requests are priced in its own class (one STANDARD,
	// one GLACIER), not every PUT at the STANDARD rate. #1529: each is a
	// multipart upload, a create, a part per 64 MiB and a complete: 18 for
	// 1 GiB, 10 for 512 MiB.
	wantUpload := (18*pricingfallback.PutRequestPrice(config.StorageClassStandard) +
		10*pricingfallback.PutRequestPrice(config.StorageClassGlacier)) / 1000
	if math.Abs(estimate.TotalUploadCost-wantUpload) > 1e-12 {
		t.Errorf("Expected TotalUploadCost = 18 STANDARD + 10 GLACIER requests (%v), got %v",
			wantUpload, estimate.TotalUploadCost)
	}
	if estimate.UploadRequests != 28 {
		t.Errorf("UploadRequests = %d, want 28", estimate.UploadRequests)
	}
	if estimate.StorageClass != "" {
		t.Errorf("archives in two classes: StorageClass = %q, want \"\"", estimate.StorageClass)
	}

	// Timestamp should be recent
	if time.Since(estimate.CalculatedAt) > time.Minute {
		t.Error("CalculatedAt timestamp should be recent")
	}
}

func TestGenerateRecommendations(t *testing.T) {
	calc := NewCalculator("us-east-1")

	// Test with large archive that should trigger Deep Archive recommendation
	archives := []s3.Archive{
		{
			Key:           "large-archive.tar.zst",
			Size:          2 * 1024 * 1024 * 1024, // 2GB (larger than 1GB threshold)
			AccessPattern: "archive",
			RetentionDays: 2000,
		},
	}

	estimate := &CostEstimate{
		TotalSizeGB: 10.0,
	}

	recommendations := calc.generateRecommendations(archives, estimate)

	if len(recommendations) == 0 {
		t.Error("Expected at least one recommendation for large archive")
	}

	// Should recommend something for archive access pattern and long retention
	foundRecommendation := false
	for _, rec := range recommendations {
		if rec.Type == "storage_class" || rec.Type == "lifecycle" {
			foundRecommendation = true
			break
		}
	}

	if !foundRecommendation {
		t.Error("Expected storage class or lifecycle recommendation for archival data")
	}
}

func TestGenerateRecommendationsComprehensive(t *testing.T) {
	calc := NewCalculator("us-east-1")

	tests := []struct {
		name          string
		archives      []s3.Archive
		totalSizeGB   float64
		expectedTypes []string
		minCount      int
	}{
		{
			name: "large archive with significant savings",
			archives: []s3.Archive{
				{
					Key:           "huge-archive.tar.zst",
					Size:          50 * 1024 * 1024 * 1024, // 50GB - savings: 50 * 0.02201 = ~$1.10/month
					AccessPattern: "archive",
					RetentionDays: 1000,
				},
			},
			totalSizeGB:   55.0,
			expectedTypes: []string{"storage_class", "lifecycle"},
			minCount:      2,
		},
		{
			name: "small archive - no deep archive recommendation",
			archives: []s3.Archive{
				{
					Key:           "small-archive.tar.zst",
					Size:          500 * 1024 * 1024, // 500MB < 1GB threshold
					AccessPattern: "archive",
					RetentionDays: 2000,
				},
			},
			totalSizeGB:   15.0,
			expectedTypes: []string{"lifecycle"},
			minCount:      1,
		},
		{
			name: "unknown access patterns - intelligent tiering",
			archives: []s3.Archive{
				{
					Key:           "unknown1.tar.zst",
					Size:          1024 * 1024 * 1024,
					AccessPattern: "unknown",
					RetentionDays: 100,
				},
				{
					Key:           "unknown2.tar.zst",
					Size:          1024 * 1024 * 1024,
					AccessPattern: "", // Empty pattern
					RetentionDays: 100,
				},
			},
			totalSizeGB:   15.0, // > 10GB threshold
			expectedTypes: []string{"storage_class"},
			minCount:      1,
		},
		{
			name: "no long-term retention - no lifecycle",
			archives: []s3.Archive{
				{
					Key:           "short-term.tar.zst",
					Size:          2 * 1024 * 1024 * 1024,
					AccessPattern: "frequent",
					RetentionDays: 30, // < 365 days
				},
			},
			totalSizeGB:   15.0,
			expectedTypes: []string{}, // No specific recommendations
			minCount:      0,
		},
		{
			name: "small total size - no intelligent tiering",
			archives: []s3.Archive{
				{
					Key:           "small-total.tar.zst",
					Size:          1024 * 1024 * 1024,
					AccessPattern: "unknown",
					RetentionDays: 100,
				},
			},
			totalSizeGB:   5.0, // < 10GB threshold
			expectedTypes: []string{},
			minCount:      0,
		},
		{
			name: "mixed access patterns - partial intelligent tiering",
			archives: []s3.Archive{
				{
					Key:           "known1.tar.zst",
					Size:          1024 * 1024 * 1024,
					AccessPattern: "frequent",
					RetentionDays: 100,
				},
				{
					Key:           "unknown1.tar.zst",
					Size:          1024 * 1024 * 1024,
					AccessPattern: "unknown",
					RetentionDays: 100,
				},
			},
			totalSizeGB:   15.0,       // > 10GB but only 50% unknown
			expectedTypes: []string{}, // < 50% unknown patterns
			minCount:      0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			estimate := &CostEstimate{
				TotalSizeGB: tt.totalSizeGB,
			}

			recommendations := calc.generateRecommendations(tt.archives, estimate)

			if len(recommendations) < tt.minCount {
				t.Errorf("Expected at least %d recommendations, got %d", tt.minCount, len(recommendations))
			}

			// Check for expected recommendation types
			foundTypes := make(map[string]bool)
			for _, rec := range recommendations {
				foundTypes[rec.Type] = true

				// Validate recommendation structure
				if rec.Description == "" {
					t.Error("Recommendation should have description")
				}
				if rec.EstimatedSavings < 0 {
					t.Error("Estimated savings should be non-negative")
				}
				if rec.Confidence < 0 || rec.Confidence > 1 {
					t.Error("Confidence should be between 0 and 1")
				}
				if rec.Impact == "" {
					t.Error("Recommendation should have impact level")
				}
			}

			for _, expectedType := range tt.expectedTypes {
				if !foundTypes[expectedType] {
					t.Errorf("Expected recommendation type %s not found", expectedType)
				}
			}
		})
	}
}

// Test edge cases for cost calculation functions to improve coverage

func TestCalculateStorageCostEdgeCases(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name         string
		sizeGB       float64
		storageClass config.StorageClass
		want         float64
	}{
		{
			name:         "zero size",
			sizeGB:       0.0,
			storageClass: config.StorageClassStandard,
			want:         0.0,
		},
		{
			name:         "all storage classes",
			sizeGB:       1.0,
			storageClass: config.StorageClassStandardIA,
			want:         0.0125,
		},
		{
			name:         "one zone IA",
			sizeGB:       1.0,
			storageClass: config.StorageClassOneZoneIA,
			want:         0.01,
		},
		{
			name:         "glacier",
			sizeGB:       1.0,
			storageClass: config.StorageClassGlacier,
			want:         0.0036, // the recorded Price List (#1277)
		},
		{
			name:         "unknown storage class defaults to standard",
			sizeGB:       1.0,
			storageClass: config.StorageClass("unknown"),
			want:         0.023, // Standard fallback
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateStorageCost(ctx, tt.sizeGB, tt.storageClass)
			if cost != tt.want {
				t.Errorf("calculateStorageCost() = %v, want %v", cost, tt.want)
			}
		})
	}
}

func TestCalculateRequestCostAllStorageClasses(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name         string
		numRequests  int
		storageClass config.StorageClass
		wantCost     float64
	}{
		{
			name:         "standard IA requests",
			numRequests:  1000,
			storageClass: config.StorageClassStandardIA,
			wantCost:     0.01,
		},
		{
			name:         "one zone IA requests",
			numRequests:  1000,
			storageClass: config.StorageClassOneZoneIA,
			wantCost:     0.01,
		},
		{
			name:         "glacier requests",
			numRequests:  1000,
			storageClass: config.StorageClassGlacier,
			wantCost:     0.03,
		},
		{
			name:         "deep archive requests",
			numRequests:  1000,
			storageClass: config.StorageClassDeepArchive,
			wantCost:     0.05,
		},
		{
			name:         "unknown storage class defaults to standard",
			numRequests:  1000,
			storageClass: config.StorageClass("unknown"),
			wantCost:     0.005, // Standard fallback
		},
		{
			name:         "fractional requests",
			numRequests:  500,
			storageClass: config.StorageClassStandard,
			wantCost:     0.0025, // 500/1000 * 0.005
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateRequestCost(ctx, tt.numRequests, tt.storageClass)
			if cost != tt.wantCost {
				t.Errorf("calculateRequestCost() = %v, want %v", cost, tt.wantCost)
			}
		})
	}
}

func TestCalculateTransferCostLargeTransfers(t *testing.T) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	tests := []struct {
		name   string
		sizeGB float64
		want   float64
	}{
		{
			name:   "very large transfer",
			sizeGB: 1000.0,
			want:   89.91, // (1000-1) * 0.09
		},
		{
			name:   "edge case exactly 1GB",
			sizeGB: 1.0,
			want:   0.0,
		},
		{
			name:   "tiny transfer",
			sizeGB: 0.001,
			want:   0.0,
		},
		{
			name:   "fractional GB over limit",
			sizeGB: 1.5,
			want:   0.045, // 0.5 * 0.09
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cost := calc.calculateTransferCost(ctx, tt.sizeGB)
			if cost != tt.want {
				t.Errorf("calculateTransferCost() = %v, want %v", cost, tt.want)
			}
		})
	}
}

func BenchmarkEstimateArchives(b *testing.B) {
	calc := NewCalculator("us-east-1")
	ctx := context.Background()

	// Create test archives
	archives := make([]s3.Archive, 100)
	for i := range archives {
		archives[i] = s3.Archive{
			Key:             fmt.Sprintf("archive-%d.tar.zst", i),
			Size:            int64(i+1) * 1024 * 1024, // 1MB to 100MB
			StorageClass:    config.StorageClassStandard,
			OriginalSize:    int64(i+1) * 2 * 1024 * 1024,
			CompressionType: "zstd",
			AccessPattern:   "unknown",
		}
	}

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_, err := calc.EstimateArchives(ctx, archives)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// TestEstimateArchives_TotalsUseTheArchivesClass pins #995: the totals were the
// cheapest of four classes whatever class the archives named, so
// estimate --storage-class changed nothing in the headline.
func TestEstimateArchives_TotalsUseTheArchivesClass(t *testing.T) {
	calc := NewCalculator("us-east-1")
	for _, class := range pricingfallback.Classes() {
		t.Run(string(class), func(t *testing.T) {
			archives := []s3.Archive{{Key: "a.tar.zst", Size: 10 << 30, StorageClass: class}}
			e, err := calc.EstimateArchives(context.Background(), archives)
			if err != nil {
				t.Fatal(err)
			}
			if e.StorageClass != class {
				t.Errorf("StorageClass = %q, want %q", e.StorageClass, class)
			}
			if want := 10 * pricingfallback.StoragePrice(class); math.Abs(e.TotalMonthlyCost-want) > 1e-9 {
				t.Errorf("TotalMonthlyCost = %v, want %v", e.TotalMonthlyCost, want)
			}
			// #1529: 10 GiB is a multipart upload of 160 parts.
			reqs := pricingfallback.RequestsToUpload(class, 1, 10<<30)
			want := (reqs.Puts*pricingfallback.PutRequestPrice(class) + reqs.Parts*pricingfallback.PartRequestPrice(class)) / 1000
			if math.Abs(e.TotalUploadCost-want) > 1e-12 {
				t.Errorf("TotalUploadCost = %v, want %v", e.TotalUploadCost, want)
			}
			if e.UploadRequests != 162 {
				t.Errorf("UploadRequests = %d, want 162: a create, 160 parts and a complete", e.UploadRequests)
			}
			if got := e.StorageCosts.For(class); math.Abs(got-e.TotalMonthlyCost) > 1e-9 {
				t.Errorf("the table's %s row (%v) disagrees with the headline (%v)", class, got, e.TotalMonthlyCost)
			}
		})
	}

	// An archive with no class is priced as STANDARD, upload's default.
	e, err := calc.EstimateArchives(context.Background(), []s3.Archive{{Key: "a", Size: 1 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	if e.StorageClass != config.StorageClassStandard {
		t.Errorf("no class: StorageClass = %q, want STANDARD", e.StorageClass)
	}
}
