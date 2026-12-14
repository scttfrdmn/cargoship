//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	substrate "github.com/scttfrdmn/substrate/emulator"
)

// s3DateTransport sets each response's Date header by now, the emulator's
// clock. The emulator dates objects by its time controller, but its HTTP
// server sends this host's time as the Date, which S3 never does: S3's Date
// and its LastModified are one clock.
type s3DateTransport struct {
	next http.RoundTripper
	now  func() time.Time
}

func (d s3DateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.next.RoundTrip(r)
	if err == nil {
		resp.Header.Set("Date", d.now().UTC().Format(http.TimeFormat))
	}
	return resp, err
}

// skewedS3 starts an emulator of its own whose clock runs skew from this
// host's, as S3's does from a host whose clock is off (#2182), and returns a
// client of it, whose responses carry the emulator's Date, in a new bucket.
func skewedS3(t *testing.T, skew time.Duration) (*s3.Client, string) {
	t.Helper()
	cfg := substrate.DefaultConfig()
	cfg.Server.ReadTimeout, cfg.Server.WriteTimeout = "0", "0"
	cfg.Server.Address = "127.0.0.1:0"
	cfg.EventStore.Enabled = false
	cfg.Log.Level = "error"
	state := substrate.NewMemoryStateManager()
	tc := substrate.NewTimeController(time.Now().Add(skew))
	registry := substrate.NewPluginRegistry()
	logger := substrate.NewDefaultLogger(slog.LevelError, false)
	store := substrate.NewEventStore(cfg.EventStore.ToEventStoreConfig(), substrate.WithTimeController(tc))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, substrate.RegisterDefaultPlugins(ctx, registry, state, tc, logger, store, nil))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := substrate.NewServer(*cfg, registry, store, state, tc, logger)
	go func() { _ = srv.Serve(ctx, ln) }()
	url := fmt.Sprintf("http://%s", ln.Addr())
	require.Eventually(t, func() bool {
		resp, err := http.Get(url + "/health") //nolint:noctx
		if err == nil {
			_ = resp.Body.Close()
		}
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	client := s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(url),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *s3.Options) {
		o.UsePathStyle = true
		o.HTTPClient = &http.Client{Transport: s3DateTransport{next: http.DefaultTransport, now: tc.Now}}
	})
	bucket := fmt.Sprintf("sweep-clock-%d", time.Now().UnixNano())
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)
	return client, bucket
}

// halfPastASecond waits until this host's clock is half a second into a
// second, and returns that time, which carries the monotonic clock.
func halfPastASecond() time.Time {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1500 * time.Millisecond)))
	return time.Now()
}

// TestSweep_TheCutoffIsS3sClock pins #2203. A resume's sweep took its
// cutoff, the second it leaves what S3 dates at or after, from this host's
// clock, and left what it kept for its date with no word, and uncounted.
//
//   - S3 behind this host: a run that started after this one stored an
//     object S3 dated before the host's cutoff, and the sweep deleted it, as
//     a stopped run's. It is kept now, and said and counted.
//   - S3 ahead of this host: a stopped run's last object, stored just before
//     this run started, was dated in the host's start second or later, and
//     kept with no word, billed and counted nowhere. It is swept now, or
//     kept, said and counted.
//
// The sweep's cutoff is S3's clock at the run's start, worked out from the
// Date S3 sent its listing with.
func TestSweep_TheCutoffIsS3sClock(t *testing.T) {
	const skew = 900 * time.Millisecond
	sweep := func(t *testing.T, client *s3.Client, bucket string, started time.Time) (*Pipeline, string) {
		t.Helper()
		p := &Pipeline{config: &PipelineConfig{S3Bucket: bucket, S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
			UseRealS3: true, Quiet: true}, runStarted: started}
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), client, &manifest.Manifest{}) })
		return p, stderr
	}
	put := func(t *testing.T, client *s3.Client, bucket, key string) {
		t.Helper()
		_, err := client.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(key), Body: strings.NewReader("cargoship-test 2203")})
		require.NoError(t, err)
	}
	stored := func(t *testing.T, client *s3.Client, bucket, key string) bool {
		t.Helper()
		_, err := client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(key)})
		return err == nil
	}
	counted := map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 19, Stored: 19, Objects: 1}}

	t.Run("S3 behind: a run that started meanwhile keeps what it stored", func(t *testing.T) {
		client, bucket := skewedS3(t, -skew)
		const key = "p/uploads/u/shard-1/chunk-77.tar.zst"
		started := halfPastASecond()
		put(t, client, bucket, key) // by a run that started after this one
		p, stderr := sweep(t, client, bucket, started)
		assert.True(t, stored(t, client, bucket, key), "the sweep must keep what S3 dates after this run started")
		assert.Zero(t, p.swept.Objects)
		assert.Equal(t, counted, p.undeleted, "and count it")
		assert.Contains(t, stderr, "s3://"+bucket+"/"+key)
		assert.Contains(t, stderr, "the second this resume started by S3's clock")
	})

	t.Run("S3 ahead: a stopped run's last object is swept, or said and counted", func(t *testing.T) {
		client, bucket := skewedS3(t, skew)
		const key = "p/uploads/u/shard-1/chunk-78.tar.zst"
		halfPastASecond()
		put(t, client, bucket, key) // by the stopped run, just before this one started
		p, stderr := sweep(t, client, bucket, time.Now())
		if stored(t, client, bucket, key) {
			assert.Equal(t, counted, p.undeleted, "an object the sweep keeps for its date is counted")
			assert.Contains(t, stderr, "s3://"+bucket+"/"+key)
			assert.Contains(t, stderr, "the second this resume started by S3's clock")
		} else {
			assert.Equal(t, int64(1), p.swept.Objects)
			assert.Empty(t, p.undeleted)
		}
	})
}
