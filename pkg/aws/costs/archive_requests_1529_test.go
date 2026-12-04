package costs

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

const mib = int64(1) << 20

// chunks is n archives of size bytes each, in class.
func chunks(n int, size int64, class config.StorageClass) []s3.Archive {
	a := make([]s3.Archive, n)
	for i := range a {
		a[i] = s3.Archive{Key: "chunk", Size: size, StorageClass: class}
	}
	return a
}

// TestEstimateArchives_EveryChunksRequests pins #1529: the upload cost was one
// PUT an archive, whatever its size. Upload sends a chunk of 16 MiB or more as
// a multipart upload, a create, one part per 64 MiB and a complete, and
// DEEP_ARCHIVE bills the create and the parts at a price of their own.
func TestEstimateArchives_EveryChunksRequests(t *testing.T) {
	put := func(class config.StorageClass) float64 { return pricingfallback.PutRequestPrice(class) / 1000 }
	part := func(class config.StorageClass) float64 { return pricingfallback.PartRequestPrice(class) / 1000 }
	std, deep := config.StorageClassStandard, config.StorageClassDeepArchive
	tests := []struct {
		name     string
		archives []s3.Archive
		want     float64
	}{
		{"small chunks are a PUT each", chunks(3, 10*mib, std), 3 * put(std)},
		{"three 400 MiB chunks: create, 7 parts, complete each", chunks(3, 400*mib, std), 3 * 9 * put(std)},
		{"DEEP_ARCHIVE: the complete a PUT, the create and parts apart", chunks(1, 400*mib, deep), put(deep) + 8*part(deep)},
		{"by class", append(chunks(1, 400*mib, std), chunks(1, 400*mib, deep)...), 9*put(std) + put(deep) + 8*part(deep)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			est, err := NewOfflineCalculator("us-east-1").EstimateArchives(context.Background(), tt.archives)
			if err != nil {
				t.Fatal(err)
			}
			if !near(est.TotalUploadCost, tt.want) {
				t.Errorf("TotalUploadCost = %v, want %v", est.TotalUploadCost, tt.want)
			}
		})
	}

	// The table of every class prices the same requests.
	est, err := NewOfflineCalculator("us-east-1").EstimateArchives(context.Background(), chunks(2, 400*mib, std))
	if err != nil {
		t.Fatal(err)
	}
	if want := 2 * 9 * put(config.StorageClassGlacierIR); !near(est.RequestCosts.GlacierIR, want) {
		t.Errorf("GLACIER_IR request cost = %v, want %v", est.RequestCosts.GlacierIR, want)
	}
	if want := 2 * (put(deep) + 8*part(deep)); !near(est.RequestCosts.DeepArchive, want) {
		t.Errorf("DEEP_ARCHIVE request cost = %v, want %v", est.RequestCosts.DeepArchive, want)
	}
}

// TestPartRequestRate_Live: DEEP_ARCHIVE's part price is read from the
// recorded Price List, AmazonS3GlacierDeepArchive's UploadPart, and every
// other class's is its PUT price.
func TestPartRequestRate_Live(t *testing.T) {
	testdata := filepath.Join("..", "pricing", "testdata")
	client := newFixturePricingClient(t,
		filepath.Join(testdata, "pricelist-s3-storage-us-east-1.recorded.json"),
		filepath.Join(testdata, "pricelist-s3-api-request-us-east-1.recorded.json"),
		filepath.Join(testdata, "pricelist-s3-deeparchive-us-east-1.recorded.json"),
		filepath.Join(testdata, "pricelist-glacier-us-east-1.recorded.json"),
		filepath.Join(testdata, "pricelist-datatransfer-out-us-east-1.recorded.json"))
	c := NewCalculatorWithPricing("us-east-1", pricing.NewService(client))
	ctx := context.Background()
	if got := c.PartRequestRate(ctx, config.StorageClassDeepArchive).List; !near(got, 0.005) {
		t.Errorf("DEEP_ARCHIVE part = %v per 1,000, want 0.005", got)
	}
	if got, want := c.PartRequestRate(ctx, config.StorageClassStandardIA).List, c.PutRequestRate(ctx, config.StorageClassStandardIA).List; !near(got, want) {
		t.Errorf("STANDARD_IA part = %v, want its PUT %v", got, want)
	}
	key := string(config.StorageClassDeepArchive) + " " + pricingfallback.VerbPart
	if src := c.PriceSources()[pricingfallback.ComponentRequests][key]; src != pricingfallback.SourceLive {
		t.Errorf("%s source = %q, want live", key, src)
	}
}
