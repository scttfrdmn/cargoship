//go:build integration

package cmd

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lifecycleCmd runs `cargoship lifecycle --bucket BUCKET ARGS...` in-process.
func (e *uploadEmulator) lifecycleCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewLifecycleCmd()
	c.SetArgs(append([]string{"--bucket", e.bucket, "--region", testRegion}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// TestLifecycle_ExportImportRoundTrip pins #996 against the emulator: --export
// wrote an empty rule list, so a bucket "restored" from it had no rules. The
// lifecycle APIs need the emulator, so this skips without it.
func TestLifecycle_ExportImportRoundTrip(t *testing.T) {
	e := newUploadEmulator(t) // skips when substrateURL == ""
	ctx := context.Background()
	rules := []types.LifecycleRule{
		{
			ID: aws.String("cargoship-archive-optimization"), Status: types.ExpirationStatusEnabled,
			Filter: &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
				Prefix: aws.String("backup/"),
				Tags:   []types.Tag{{Key: aws.String("cargoship-object"), Value: aws.String("chunk")}},
			}},
			Transitions: []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassGlacierIr}},
		},
		{
			ID: aws.String("finance-expire-logs"), Status: types.ExpirationStatusEnabled,
			Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("logs/")},
			Expiration:                     &types.LifecycleExpiration{Days: aws.Int32(30)},
			AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(7)},
		},
	}
	_, err := e.s3.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(e.bucket), LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: rules}})
	require.NoError(t, err)
	before, err := e.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
	require.NoError(t, err)
	require.Len(t, before.Rules, 2)

	file := filepath.Join(t.TempDir(), "policy.json")
	out, err := e.lifecycleCmd(t, "--export", file)
	require.NoError(t, err, out)

	_, err = e.s3.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String(e.bucket)})
	require.NoError(t, err)

	out, err = e.lifecycleCmd(t, "--import", file)
	require.NoError(t, err, "importing the export failed: %s", out)
	after, err := e.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
	require.NoError(t, err)
	assert.Equal(t, before.Rules, after.Rules, "the restored rules differ from the exported ones")
}
