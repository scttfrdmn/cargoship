package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestTransporterClose_EndsItsGoroutines pins #1991 without a run: Close on
// a transporter from NewPipelineTransporter ends the goroutines it started
// as it was built, and a second Close, as a second Run makes, is harmless.
// The basic transporter, which isn't wrapped, and the optimized one start
// none. Nothing here sends a request; the client's endpoint is a closed
// local port all the same.
func TestTransporterClose_EndsItsGoroutines(t *testing.T) {
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:1")})
	for _, typ := range []TransporterType{TransporterBasic, TransporterStaging, TransporterAdaptive, TransporterOptimized} {
		t.Run(string(typ), func(t *testing.T) {
			current := goleak.IgnoreCurrent()
			tr, err := NewPipelineTransporter(TransporterConfig{
				Type: typ, S3Client: client,
				S3Config: awsconfig.S3Config{Bucket: "cargoship-test-1991", MultipartChunkSize: 5 << 20, Concurrency: 2},
			})
			require.NoError(t, err)
			if a, ok := tr.(*transporterAdapter); ok {
				require.NoError(t, a.Close())
				require.NoError(t, a.Close(), "a second Close")
			}
			assert.NoError(t, goleak.Find(current), "goroutines left running after Close")
		})
	}
}
