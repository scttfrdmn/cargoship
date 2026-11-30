package s3

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sparseGlacierClient answers HeadObject only for the keys it holds and 404s
// the rest the way S3 does, so a test can tell which key Check looked at.
type sparseGlacierClient struct {
	heads    map[string]*s3.HeadObjectOutput
	headErr  error // returned for every missing key instead of NotFound
	asked    []string
	restored []string
}

func (c *sparseGlacierClient) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	c.asked = append(c.asked, *in.Key)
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

// slashed is the AltKey restore passes: "p/<rest>" -> "p//<rest>".
func slashed(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "p/")
	if !ok {
		return "", false
	}
	return "p//" + rest, true
}

// TestCheck_AltKeyFindsTheLegacyLocation is the #1105 pre-flight: a chunk that
// exists only at its pre-#1012 "p//" key is found there, and everything after
// the check (the request, the saved job's keys) uses that key.
func TestCheck_AltKeyFindsTheLegacyLocation(t *testing.T) {
	c := &sparseGlacierClient{heads: map[string]*s3.HeadObjectOutput{
		"p//uploads/u/shard-0/chunk-0.tar.zst": {StorageClass: s3types.StorageClassStandard, ContentLength: aws.Int64(10)},
		"p//uploads/u/shard-0/chunk-1.tar.zst": {StorageClass: s3types.StorageClassGlacier, ContentLength: aws.Int64(10)},
	}}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKey = slashed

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

// TestCheck_AltKeyMissAtBothStaysLoud: a chunk at neither key fails the check,
// as a NotFound naming both keys.
func TestCheck_AltKeyMissAtBothStaysLoud(t *testing.T) {
	c := &sparseGlacierClient{}
	gr := NewGlacierRestorer(c, 0)
	gr.AltKey = slashed

	_, err := gr.Check(context.Background(), "b", []string{"p/uploads/u/chunk-0.tar.zst"}, RestoreTierStandard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"p/uploads/u/chunk-0.tar.zst"`)
	assert.Contains(t, err.Error(), `"p//uploads/u/chunk-0.tar.zst"`)
	assert.True(t, isNotFound(err), "a miss at both is still a NotFound")
}

// TestCheck_AltKeyOnlyOnNotFound: only a NotFound sends Check to the other
// location. An access error is reported as is, and without AltKey nothing
// changes.
func TestCheck_AltKeyOnlyOnNotFound(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	tests := []struct {
		name    string
		headErr error
		altKey  func(string) (string, bool)
	}{
		{"access denied", denied, slashed},
		{"no AltKey", nil, nil},
		{"AltKey has no other location", nil, func(string) (string, bool) { return "", false }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &sparseGlacierClient{headErr: tt.headErr}
			gr := NewGlacierRestorer(c, 0)
			gr.AltKey = tt.altKey
			_, err := gr.Check(context.Background(), "b", []string{"p/uploads/u/chunk-0.tar.zst"}, RestoreTierStandard)
			require.Error(t, err)
			assert.Equal(t, []string{"p/uploads/u/chunk-0.tar.zst"}, c.asked, "only the resolved key may be asked for")
			if tt.headErr != nil {
				assert.True(t, errors.Is(err, tt.headErr) || strings.Contains(err.Error(), "AccessDenied"))
			}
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
