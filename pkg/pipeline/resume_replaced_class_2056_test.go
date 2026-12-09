package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
)

// fakeHeads is a headObjectAPI that counts the HeadObjects started and
// answers each with answer.
type fakeHeads struct {
	calls  atomic.Int64
	answer func(ctx context.Context, key string) (*s3.HeadObjectOutput, error)
}

func (f *fakeHeads) HeadObject(ctx context.Context, in *s3.HeadObjectInput,
	_ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.calls.Add(1)
	return f.answer(ctx, aws.ToString(in.Key))
}

// replacedKeys is n keys of replaced chunks, sorted, as deleteReplaced gives
// them.
func replacedKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("p/uploads/u/shard-1/chunk-%03d.tar.zst", i)
	}
	return keys
}

// TestReplacedClasses_NoHeadOnceTheBoundRunsOut pins #2056 review round 3
// (N2). Once the HEADs' bound ran out, replacedClasses still started a
// HeadObject for every key left, each failing at once on the expired bound.
// It starts none now: the keys left are unread, booked in the class
// configured, and the one warning counts them.
func TestReplacedClasses_NoHeadOnceTheBoundRunsOut(t *testing.T) {
	heads := &fakeHeads{answer: func(ctx context.Context, _ string) (*s3.HeadObjectOutput, error) {
		<-ctx.Done() // a HEAD that never answers
		return nil, ctx.Err()
	}}
	p := sweepPipeline(time.Now())
	p.config.S3StorageClass = "GLACIER_IR"
	keys := replacedKeys(5 * replacedHeads)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond) // the HEADs get half
	defer cancel()
	var classes map[string]types.StorageClass
	var gone map[string]bool
	stderr := captureStderr(t, func() { classes, _, gone = p.replacedClasses(ctx, heads, keys) })
	t.Log(stderr)
	assert.Equal(t, int64(replacedHeads), heads.calls.Load(), "only the HEADs in flight when the bound ran out")
	assert.Empty(t, gone)
	assert.Len(t, classes, len(keys))
	for _, k := range keys {
		assert.Equal(t, types.StorageClassGlacierIr, classes[k], k)
	}
	assert.Equal(t, 1, strings.Count(stderr, "Could not read the storage class"), "one warning")
	assert.Contains(t, stderr, fmt.Sprintf("Could not read the storage class of %d stored objects this resume "+
		"deletes (the first of them: ", len(keys)))
	assert.Contains(t, stderr, "context deadline exceeded")
}

// headFailure is the error the SDK returns for a HEAD S3 answers status,
// with msg.
func headFailure(status int, msg string) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: errors.New(msg)}}
}

// TestReplacedClasses_TheWarningNamesADenial pins #2056 review round 3 (N3).
// The one warning named the error of whichever unread key finished first,
// so a 5xx could hide the 403 that says a policy needs fixing. It names the
// first S3 denied when it denied any, or the first, and says which.
func TestReplacedClasses_TheWarningNamesADenial(t *testing.T) {
	failing := func(statuses ...int) func(context.Context, string) (*s3.HeadObjectOutput, error) {
		keys := replacedKeys(len(statuses))
		return func(_ context.Context, key string) (*s3.HeadObjectOutput, error) {
			status := statuses[slices.Index(keys, key)]
			if status == http.StatusForbidden {
				time.Sleep(50 * time.Millisecond) // the denial finishes last
			}
			return nil, headFailure(status, fmt.Sprintf("cargoship-test 2056 status %d", status))
		}
	}
	for _, tc := range []struct {
		name     string
		statuses []int
		says     string
	}{
		{"a denial among other failures", []int{http.StatusInternalServerError, http.StatusForbidden,
			http.StatusServiceUnavailable}, "deletes (the first of them S3 denied: https response error StatusCode: 403"},
		{"failures with no denial", []int{http.StatusInternalServerError, http.StatusInternalServerError},
			"deletes (the first of them: https response error StatusCode: 500"},
		{"one failure", []int{http.StatusServiceUnavailable}, "deletes (https response error StatusCode: 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sweepPipeline(time.Now())
			p.config.S3StorageClass = "GLACIER_IR"
			heads := &fakeHeads{answer: failing(tc.statuses...)}
			keys := replacedKeys(len(tc.statuses))
			stderr := captureStderr(t, func() { p.replacedClasses(context.Background(), heads, keys) })
			t.Log(stderr)
			assert.Equal(t, 1, strings.Count(stderr, "Could not read the storage class"), "one warning")
			assert.Contains(t, stderr, tc.says)
		})
	}
}
