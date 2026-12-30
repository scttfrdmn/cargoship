package pipeline

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// TestS3MultiPrefixUploaderStage_StopsItsProberWithItsWorkers pins #1868 at
// the stage. With optimization on, the stage paces chunks through a BBR prober
// whose loop ticks at 10 Hz. It used to start the prober when it was built,
// and only Stop, which the pipeline never called, stopped it. Now a stage that
// is built but never started has no prober, and a started one's prober stops
// when its workers finish, whether its inputs closed or its run was cancelled.
// TestRun_StopsItsBBRProberHoweverItEnds checks the same through whole runs.
func TestS3MultiPrefixUploaderStage_StopsItsProberWithItsWorkers(t *testing.T) {
	newStage := func(t *testing.T) (*S3MultiPrefixUploaderStage, chan *Job, chan *Job) {
		t.Helper()
		in, out := make(chan *Job), make(chan *Job)
		s, err := NewS3MultiPrefixUploaderStage(&S3UploaderConfig{
			// It sends nothing; were it to, a closed local port refuses it
			// rather than real S3 taking it (#3074).
			S3Client: s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:0"),
				UsePathStyle: true}), Bucket: "b",
			EnableOptimization: true, CongestionControl: "bbr",
		}, map[string]<-chan *Job{"shard-0": in}, out, 1, nil, nil)
		require.NoError(t, err)
		return s, in, out
	}
	drain := func(out <-chan *Job) {
		for range out {
		}
	}

	t.Run("built, never started", func(t *testing.T) {
		testutil.RequireNoGoroutineLeak(t)
		newStage(t)
	})
	t.Run("its inputs closed", func(t *testing.T) {
		testutil.RequireNoGoroutineLeak(t)
		s, in, out := newStage(t)
		require.NoError(t, s.Start(context.Background()))
		close(in)
		drain(out)
	})
	t.Run("its run cancelled", func(t *testing.T) {
		testutil.RequireNoGoroutineLeak(t)
		s, _, out := newStage(t)
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, s.Start(ctx))
		cancel()
		drain(out)
	})
}
