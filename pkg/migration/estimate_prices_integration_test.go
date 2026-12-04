//go:build integration

package migration

import (
	"archive/tar"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateMigration_PricesTheClassAndTheChunks pins #1443: `migrate
// --dry-run` priced storage as STANDARD at $0.023 whatever --storage-class
// said, and its upload line was ShardCount x $0.005, a price per 1,000 PUTs
// charged once per shard. Both come from the one table now (#237): the
// class's storage price, and one PUT per chunk at the class's PUT price.
func TestEstimateMigration_PricesTheClassAndTheChunks(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	key := fmt.Sprintf("legacy/estimate-%d.tar.gz", time.Now().UnixNano())
	putTarGz(t, client, key, []entry{
		{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test estimate a"},
		{tar.Header{Name: "data/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test estimate b"},
	})
	req := &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/estimated", migrateBucket),
		Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 8,
		StorageClass: "DEEP_ARCHIVE", DryRun: true, Quiet: true,
	}
	source, err := ParseS3URL(req.SourceArchive)
	require.NoError(t, err)

	est, err := NewMigrator(&MigratorConfig{S3Client: client}).EstimateMigration(ctx, req, source)
	require.NoError(t, err)

	const gib = 1 << 30
	class := awsconfig.StorageClassDeepArchive
	chunks := max(est.EstimatedChunks, 1)
	assert.InDelta(t, float64(est.EstimatedUncompressedSize)/gib*pricingfallback.StoragePrice(class), est.EstimatedStorageCost, 1e-12,
		"storage is priced in --storage-class, not STANDARD")
	assert.InDelta(t, float64(chunks)/1000*pricingfallback.PutRequestPrice(class), est.EstimatedUploadCost, 1e-12,
		"one PUT per chunk at the class's price per 1,000, not $0.005 per shard")
	assert.InDelta(t, float64(est.SourceArchiveSize)/gib*pricingfallback.InternetEgressUSDPerGB, est.EstimatedDownloadCost, 1e-12)
	assert.Equal(t, "DEEP_ARCHIVE", est.StorageClass)

	// The CLI's Pricer is a costs.Calculator, net of the contract pricing.
	contract := pricing.NewContract(&awsconfig.PricingConfig{Discounts: []awsconfig.Discount{{Name: "EDP", Percent: 10}}})
	net, err := NewMigrator(&MigratorConfig{S3Client: client, Pricer: costs.NewCalculator("us-east-1").WithContract(contract)}).
		EstimateMigration(ctx, req, source)
	require.NoError(t, err)
	assert.InDelta(t, 0.9*est.EstimatedStorageCost, net.EstimatedStorageCost, 1e-15)
	assert.InDelta(t, 0.9*est.EstimatedUploadCost, net.EstimatedUploadCost, 1e-15)
	assert.InDelta(t, 0.9*est.EstimatedDownloadCost, net.EstimatedDownloadCost, 1e-15)

	req.StorageClass = "COLD"
	_, err = NewMigrator(&MigratorConfig{S3Client: client}).EstimateMigration(ctx, req, source)
	assert.ErrorContains(t, err, `unknown storage class "COLD"`)
}
