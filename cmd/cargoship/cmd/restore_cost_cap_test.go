package cmd

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// classS3 reports every key as a size-byte object of class with no restore,
// and counts RestoreObject calls.
type classS3 struct {
	class    s3types.StorageClass
	size     int64
	restores int
}

func (f *classS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{StorageClass: f.class, ContentLength: aws.Int64(f.size)}, nil
}

func (f *classS3) RestoreObject(context.Context, *s3.RestoreObjectInput, ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	f.restores++
	return &s3.RestoreObjectOutput{}, nil
}

func chunkKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("chunk-%04d.tar.zst", i)
	}
	return keys
}

// TestGlacierPreflight_CapCountsEveryRetrievalFee (#1442): --max-restore-cost
// is compared with everything the restore bills. 1,000 GLACIER chunks of 10
// MiB at Expedited bill $10.29 ($10 of it restore requests), and 100 GiB of
// GLACIER_IR bills $3.00 to read; both were estimated under $1 and let
// through a $1 cap.
func TestGlacierPreflight_CapCountsEveryRetrievalFee(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name   string
		client *classS3
		keys   []string
		tier   s3pkg.RestoreTier
	}{
		{"GLACIER restore requests", &classS3{class: s3types.StorageClassGlacier, size: 10 << 20}, chunkKeys(1000), s3pkg.RestoreTierExpedited},
		{"GLACIER_IR retrieval", &classS3{class: s3types.StorageClassGlacierIr, size: 1 << 30}, chunkKeys(100), s3pkg.RestoreTierStandard},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gr := s3pkg.NewGlacierRestorer(tt.client, 0)
			_, err := glacierPreflight(ctx, io.Discard, gr, "b", keysRun(tt.keys), tt.tier, 1.0)
			require.ErrorContains(t, err, "exceeds --max-restore-cost")
			assert.Zero(t, tt.client.restores, "an aborted restore must not have requested a retrieval")
		})
	}
}
