package pipeline

import (
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNewPipelineTransporter_BuildsWithPartsOverTheDefaultCap pins I2 of
// #2510's review. The factory gave its staging and adaptive transporters a
// staging cap of 256 MiB, and TransporterConfig has no field for it. Since
// #2481 refuses a cap under one part, they failed to build with parts over
// 256 MiB: the error said to set MaxStagingMemoryMB, which a caller of the
// factory can't. The factory's cap fits one part at least. These
// transporters upload through the embedded basic transporter (#1044), so
// they don't stage; what changed for their callers is that they build.
func TestNewPipelineTransporter_BuildsWithPartsOverTheDefaultCap(t *testing.T) {
	for _, typ := range []TransporterType{TransporterStaging, TransporterAdaptive} {
		for _, part := range []int64{64 << 20, 512 << 20, 512<<20 + 1} {
			t.Run(fmt.Sprintf("%s, a part of %d bytes", typ, part), func(t *testing.T) {
				transporter, err := NewPipelineTransporter(TransporterConfig{
					Type:     typ,
					S3Client: mockS3ClientForTransporter(),
					S3Config: awsconfig.S3Config{Bucket: "test-bucket", MultipartChunkSize: part, Concurrency: 4},
					Logger:   slog.New(slog.DiscardHandler),
				})
				require.NoError(t, err, "a part of %d bytes", part)
				if c, ok := transporter.(io.Closer); ok {
					assert.NoError(t, c.Close())
				}
			})
		}
	}

	for part, want := range map[int64]int{
		64 << 20:       256,
		256 << 20:      256,
		256<<20 + 1:    257,
		512 << 20:      512,
		5 << 30:        5 << 10,
		512<<20 + 1<<9: 513,
	} {
		assert.Equal(t, want, factoryStagingCapMB(part), "a part of %d bytes", part)
	}
}
