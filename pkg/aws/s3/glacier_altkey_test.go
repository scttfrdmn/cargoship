package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sparseGlacierClient answers HeadObject only for the keys it holds and 404s
// the rest the way S3 does, so a test can tell which key Check looked at.
type sparseGlacierClient struct {
	heads    map[string]*s3.HeadObjectOutput
	headErr  error            // returned for every missing key instead of NotFound
	keyErrs  map[string]error // returned for these keys, held or not
	asked    []string
	restored []string
}

func (c *sparseGlacierClient) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	c.asked = append(c.asked, *in.Key)
	if err := c.keyErrs[*in.Key]; err != nil {
		return nil, err
	}
	out, ok := c.heads[*in.Key]
	if !ok {
		if c.headErr != nil {
			return nil, c.headErr
		}
		return nil, &s3types.NotFound{}
	}
	cp := *out
	return &cp, nil
}

func (c *sparseGlacierClient) RestoreObject(_ context.Context, in *s3.RestoreObjectInput, _ ...func(*s3.Options)) (*s3.RestoreObjectOutput, error) {
	c.restored = append(c.restored, *in.Key)
	return &s3.RestoreObjectOutput{}, nil
}

// slashed is an AltKeys like the one restore passes for an archive with a
// prefix: "p/<rest>" has its pre-#1012 location "p//<rest>" (#1105) and, under
// a prefix whose resolution changed in #1637, the key "<rest>".
func slashed(key string) []string {
	rest, ok := strings.CutPrefix(key, "p/")
	if !ok {
		return nil
	}
	return []string{"p//" + rest, rest}
}

// TestCheck_AltKeysFindTheLegacyLocation is the #1105 pre-flight: a chunk that
// exists only at its pre-#1012 "p//" key is found there, and everything after
// the check (the request, the saved job's keys) uses that key.
func TestCheck_AltKeysFindTheLegacyLocation(t *testing.T) {
	c := &sparseGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"p//uploads/u/shard-0/chunk-0.tar.zst": {StorageClass: s3types.StorageClassStandard, ContentLength: aws.Int64(10)},
		"p//uploads/u/shard-0/chunk-1.tar.zst": {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(10)},
	}}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed

	report, err := gr.Check(context.Background(), "b", []string{
		"p/uploads/u/shard-0/chunk-0.tar.zst",
		"p/uploads/u/shard-0/chunk-1.tar.zst",
	}, RestoreTierStandard)
	require.NoError(t, err)
	assert.Equal(t, []string{"p//uploads/u/shard-0/chunk-0.tar.zst"}, report.Accessible)
	assert.Equal(t, []string{"p//uploads/u/shard-0/chunk-1.tar.zst"}, report.Frozen)
	assert.Equal(t, []string{"p//uploads/u/shard-0/chunk-0.tar.zst", "p//uploads/u/shard-0/chunk-1.tar.zst"}, report.Keys())

	require.NoError(t, gr.RequestRestore(context.Background(), "b", report, RestoreTierStandard))
	assert.Equal(t, []string{"p//uploads/u/shard-0/chunk-1.tar.zst"}, c.restored, "retrieval must be requested where the object is")
}

// TestCheck_AltKeysTriesEveryLocation (#1637): an archive can have a chunk at
// its second other location, after the first, and one of them can fail with
// an error that is not NotFound. Check looks at each until one holds the chunk.
func TestCheck_AltKeysTriesEveryLocation(t *testing.T) {
	const key, first, second = "p/uploads/u/shard-0/chunk-0.tar.zst", "p//uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-0.tar.zst"
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	for _, tt := range []struct {
		name    string
		keyErrs map[string]error
	}{
		{"the first is NotFound", nil},
		{"the first fails otherwise", map[string]error{first: slowDown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &sparseGlacierClient{keyErrs: tt.keyErrs, heads: map[string]*s3.HeadObjectOutput{
				second: {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(10)},
			}}
			gr := NewGlacierRestorer(c, 0)
			gr.AltKeys = slashed

			report, err := gr.Check(context.Background(), "b", []string{key}, RestoreTierStandard)
			require.NoError(t, err)
			assert.Equal(t, []string{key, first, second}, c.asked)
			assert.Equal(t, []string{second}, report.Frozen)
			require.NoError(t, gr.RequestRestore(context.Background(), "b", report, RestoreTierStandard))
			assert.Equal(t, []string{second}, c.restored, "retrieval must be requested where the object is")
		})
	}
}

// TestCheck_AltKeysMissEverywhereStaysLoud: a chunk at none of its keys fails
// the check, as a NotFound naming every key, unless a key failed with another
// error, which is reported instead.
func TestCheck_AltKeysMissEverywhereStaysLoud(t *testing.T) {
	c := &sparseGlacierClient{}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed

	_, err := gr.Check(context.Background(), "b", []string{"p/uploads/u/chunk-0.tar.zst"}, RestoreTierStandard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"p/uploads/u/chunk-0.tar.zst"`)
	assert.Contains(t, err.Error(), `"p//uploads/u/chunk-0.tar.zst"`)
	assert.Contains(t, err.Error(), `"uploads/u/chunk-0.tar.zst"`)
	assert.True(t, isNotFound(err), "a miss at every key is still a NotFound")

	// A 403 at another location, after a 404 at the key, is a miss there too:
	// the chunk is missing, as cost and the pre-flight report it, not refused.
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	c = &sparseGlacierClient{keyErrs: map[string]error{"p//uploads/u/chunk-0.tar.zst": denied}}
	gr = NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed
	_, err = gr.Check(context.Background(), "b", []string{"p/uploads/u/chunk-0.tar.zst"}, RestoreTierStandard)
	require.Error(t, err)
	assert.True(t, isNotFound(err), "a 404 at the key and a 403 elsewhere is a NotFound: %v", err)
	assert.Equal(t, []string{"p/uploads/u/chunk-0.tar.zst", "p//uploads/u/chunk-0.tar.zst", "uploads/u/chunk-0.tar.zst"}, c.asked)

	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	c = &sparseGlacierClient{keyErrs: map[string]error{"uploads/u/chunk-0.tar.zst": slowDown}}
	gr = NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed
	_, err = gr.Check(context.Background(), "b", []string{"p/uploads/u/chunk-0.tar.zst"}, RestoreTierStandard)
	require.Error(t, err)
	assert.ErrorIs(t, err, slowDown)
	assert.Contains(t, err.Error(), `"uploads/u/chunk-0.tar.zst"`)
}

// TestCheck_AltKeysKeepTheKeysDenial pins #1691 item 2 for the pre-flight:
// when S3 refused the HEAD at the chunk's key and another of its keys then
// failed some other way, that failure was reported and the denial, the real
// problem, disappeared. The key's denial is the error now, with the other
// failure as context.
func TestCheck_AltKeysKeepTheKeysDenial(t *testing.T) {
	const key = "p/uploads/u/chunk-0.tar.zst"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	c := &sparseGlacierClient{keyErrs: map[string]error{key: denied, "p//uploads/u/chunk-0.tar.zst": slowDown}}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed
	_, err := gr.Check(context.Background(), "b", []string{key}, RestoreTierStandard)
	require.Error(t, err)
	assert.ErrorIs(t, err, denied, "the key's denial is the error")
	assert.ErrorIs(t, err, slowDown, "with the other key's failure as context")
	assert.True(t, isAccessDenied(err))
	assert.Contains(t, err.Error(), fmt.Sprintf("HeadObject %q: %v", key, denied))
	assert.Less(t, strings.Index(err.Error(), "denied"), strings.Index(err.Error(), "SlowDown"), "the denial comes first: %v", err)
}

// TestCheck_AltKeysOnAMiss: a NotFound, or an AccessDenied, which S3 returns
// for a missing key to a caller without s3:ListBucket (#1637), sends Check to
// the other locations. When none holds the chunk, a 403 at its key is reported
// as it is. Without AltKeys nothing changes.
func TestCheck_AltKeysOnAMiss(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	const key = "p/uploads/u/chunk-0.tar.zst"
	tests := []struct {
		name    string
		headErr error
		altKeys func(string) []string
		asked   []string
	}{
		{"access denied", denied, slashed, []string{key, "p//uploads/u/chunk-0.tar.zst", "uploads/u/chunk-0.tar.zst"}},
		{"no AltKeys", nil, nil, []string{key}},
		{"AltKeys has no other location", nil, func(string) []string { return nil }, []string{key}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &sparseGlacierClient{headErr: tt.headErr}
			gr := NewGlacierRestorer(c, 0)
			gr.AltKeys = tt.altKeys
			_, err := gr.Check(context.Background(), "b", []string{key}, RestoreTierStandard)
			require.Error(t, err)
			assert.Equal(t, tt.asked, c.asked)
			if tt.headErr != nil {
				assert.ErrorIs(t, err, tt.headErr)
				assert.Equal(t, fmt.Sprintf("HeadObject %q: %v", key, tt.headErr), err.Error(), "the key's 403, as it is")
			}
		})
	}
}

// TestCheck_AltKeysPastAccessDenied: a chunk whose key S3 answers 403, as it
// does a missing key without s3:ListBucket, is found at another of its keys.
func TestCheck_AltKeysPastAccessDenied(t *testing.T) {
	const key, second = "p/uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-0.tar.zst"
	denied := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	c := &sparseGlacierClient{headErr: denied, heads: map[string]*s3.HeadObjectOutput{
		second: {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(10)},
	}}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKeys = slashed

	report, err := gr.Check(context.Background(), "b", []string{key}, RestoreTierStandard)
	require.NoError(t, err)
	assert.Equal(t, []string{key, "p//uploads/u/shard-0/chunk-0.tar.zst", second}, c.asked)
	assert.Equal(t, []string{second}, report.Frozen)
}

func TestIsAccessDenied(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"AccessDenied", &smithy.GenericAPIError{Code: "AccessDenied"}, true},
		{"Forbidden, a HEAD's 403", &smithy.GenericAPIError{Code: "Forbidden"}, true},
		{"a 403 response", &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}}, Err: errors.New("denied")}}, true},
		{"NotFound", &s3types.NotFound{}, false},
		{"plain error", errors.New("AccessDenied"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isAccessDenied(tt.err))
		})
	}
}

func TestIsNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"NotFound", &s3types.NotFound{}, true},
		{"NoSuchKey", &s3types.NoSuchKey{}, true},
		{"API NotFound code", &smithy.GenericAPIError{Code: "NotFound"}, true},
		{"API 404 code", &smithy.GenericAPIError{Code: "404"}, true},
		{"access denied", &smithy.GenericAPIError{Code: "AccessDenied"}, false},
		{"plain error", errors.New("NotFound"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNotFound(tt.err))
		})
	}
}
