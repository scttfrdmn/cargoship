//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
)

// s3Clock reads the time S3 dates what it stores at: it stores an object in
// a bucket of its own, which no test lists, and gives the time it is listed
// as last modified at, to the second, as S3 lists it.
//
// It is not this machine's clock. The in-process emulator dates an object by
// the wall time it started at plus the monotonic time since, so over a long
// run it can fall behind the wall clock, and a wait for a later second on
// time.Now could end while S3 still dated a write in the second before
// (#2604).
type s3Clock struct {
	s3     *s3.Client
	bucket string
}

// newS3Clock gives a clock that reads the emulator's time, in a bucket of
// its own that is dropped when t ends.
func newS3Clock(t *testing.T) *s3Clock {
	t.Helper()
	require.NotEmpty(t, substrateURL, "needs the emulator")
	cfg := aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}
	c := &s3Clock{s3: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true }),
		bucket: fmt.Sprintf("s3-clock-2604-%d", time.Now().UnixNano())}
	_, err := c.s3.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(c.bucket)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, c.s3, c.bucket)
	return c
}

// now gives the second S3 dates an object stored now in.
func (c *s3Clock) now(t *testing.T) time.Time {
	t.Helper()
	ctx := context.Background()
	_, err := c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(c.bucket), Key: aws.String("probe"),
		Body: strings.NewReader("cargoship-test 2604")})
	require.NoError(t, err)
	head, err := c.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.bucket), Key: aws.String("probe")})
	require.NoError(t, err)
	return aws.ToTime(head.LastModified).Truncate(time.Second)
}

// past waits until both clocks the tests compare times from are in a later
// second than at: S3's, which dates what it stores, and this machine's,
// which dates what the CLI records. So whatever is stored or recorded after
// it returns is dated after at by either clock.
func (c *s3Clock) past(t *testing.T, at time.Time) {
	t.Helper()
	at = at.Truncate(time.Second)
	deadline := time.Now().Add(10 * time.Second)
	for !time.Now().Truncate(time.Second).After(at) || !c.now(t).After(at) {
		require.True(t, time.Now().Before(deadline), "S3's clock and this machine's are past %v", at)
		time.Sleep(20 * time.Millisecond)
	}
}

// nextSecond waits until S3's clock and this machine's are both in a later
// second than either reads now.
func (c *s3Clock) nextSecond(t *testing.T) {
	t.Helper()
	at := time.Now()
	if s := c.now(t); s.After(at) {
		at = s
	}
	c.past(t, at)
}

// laggingS3Clock sets the emulator's clock behind this machine's by lag
// until t ends, as a long run can leave it (#2604).
func laggingS3Clock(t *testing.T, lag time.Duration) {
	t.Helper()
	set := func(at time.Time) error {
		body, err := json.Marshal(map[string]string{"time": at.UTC().Format(time.RFC3339Nano)})
		if err != nil {
			return err
		}
		resp, err := http.Post(substrateURL+"/v1/control/time", "application/json", bytes.NewReader(body))
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("set the emulator's clock: %s", resp.Status)
		}
		return nil
	}
	require.NoError(t, set(time.Now().Add(-lag)))
	t.Cleanup(func() { require.NoError(t, set(time.Now())) })
}

// TestS3Clock_ALaterSecondIsS3s pins #2604. A test that writes over an
// object in a later second than it was stored in, so S3 lists the new one
// as last modified after it, waited for the later second by this
// machine's clock. The emulator's clock had fallen behind it over a long
// run, the write was dated in the same second, and the test's own check
// that the older object lists as last modified first failed. It waits by
// S3's clock, so on a clock 700 ms behind, each write lists after the one
// before.
func TestS3Clock_ALaterSecondIsS3s(t *testing.T) {
	e := newUploadEmulator(t)
	laggingS3Clock(t, 700*time.Millisecond)
	ctx := context.Background()
	key := "s3-clock-2604/object"
	stored := func() time.Time {
		t.Helper()
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader("cargoship-test 2604")})
		require.NoError(t, err)
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		return aws.ToTime(head.LastModified).Truncate(time.Second)
	}
	for i := range 5 {
		before := stored()
		inALaterSecond2081(t, e, key)
		after := stored()
		require.True(t, after.After(before), "write %d: listed as last modified at %v, after %v", i, after, before)
	}
}
