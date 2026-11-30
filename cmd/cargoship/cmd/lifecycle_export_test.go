package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
)

// fakeLifecycleBucket is one bucket's lifecycle configuration.
type fakeLifecycleBucket struct {
	rules []types.LifecycleRule
	has   bool
}

func (f *fakeLifecycleBucket) PutBucketLifecycleConfiguration(_ context.Context, in *s3.PutBucketLifecycleConfigurationInput, _ ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error) {
	f.rules, f.has = in.LifecycleConfiguration.Rules, true
	return &s3.PutBucketLifecycleConfigurationOutput{}, nil
}

func (f *fakeLifecycleBucket) GetBucketLifecycleConfiguration(context.Context, *s3.GetBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error) {
	if !f.has {
		return nil, &smithy.GenericAPIError{Code: "NoSuchLifecycleConfiguration"}
	}
	return &s3.GetBucketLifecycleConfigurationOutput{Rules: f.rules}, nil
}

func (f *fakeLifecycleBucket) DeleteBucketLifecycle(context.Context, *s3.DeleteBucketLifecycleInput, ...func(*s3.Options)) (*s3.DeleteBucketLifecycleOutput, error) {
	f.rules, f.has = nil, false
	return &s3.DeleteBucketLifecycleOutput{}, nil
}

// exportFixtureRules covers the rule shapes a bucket can hold, several of which
// CargoShip's template format has no field for.
func exportFixtureRules() []types.LifecycleRule {
	return []types.LifecycleRule{
		{
			ID: aws.String("cargoship-archive-optimization"), Status: types.ExpirationStatusEnabled,
			Filter: &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
				Prefix: aws.String("backup/"),
				Tags:   []types.Tag{{Key: aws.String("cargoship-object"), Value: aws.String("chunk")}},
			}},
			Transitions: []types.Transition{
				{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassGlacierIr},
				{Days: aws.Int32(180), StorageClass: types.TransitionStorageClassDeepArchive},
			},
		},
		{
			ID: aws.String("finance-expire-logs"), Status: types.ExpirationStatusEnabled,
			Filter: &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
				Prefix:                aws.String("logs/"),
				ObjectSizeGreaterThan: aws.Int64(1 << 20),
				Tags: []types.Tag{
					{Key: aws.String("team"), Value: aws.String("finance")},
					{Key: aws.String("class"), Value: aws.String("log")},
				},
			}},
			Expiration:                  &types.LifecycleExpiration{Days: aws.Int32(30)},
			NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(7), NewerNoncurrentVersions: aws.Int32(2)},
			NoncurrentVersionTransitions: []types.NoncurrentVersionTransition{
				{NoncurrentDays: aws.Int32(1), StorageClass: types.TransitionStorageClassStandardIa},
			},
		},
		{
			ID: aws.String("ops-dated"), Status: types.ExpirationStatusDisabled,
			Filter:      &types.LifecycleRuleFilter{Prefix: aws.String("")},
			Transitions: []types.Transition{{Date: aws.Time(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), StorageClass: types.TransitionStorageClassGlacier}},
		},
		{
			ID: aws.String("ops-markers"), Status: types.ExpirationStatusEnabled,
			Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("tmp/")},
			Expiration:                     &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)},
			AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(7)},
		},
	}
}

// TestLifecycleExport_RoundTrips pins #996: --export wrote an empty rule list
// ("Would need conversion logic") while printing "Rules: N", and the docs
// recommend it as a backup before applying a template. Exported from one
// bucket and imported into another, every rule must come back as it was.
func TestLifecycleExport_RoundTrips(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "policy.json")
	src := &fakeLifecycleBucket{rules: exportFixtureRules(), has: true}
	captureStdout(t, func() {
		require.NoError(t, exportLifecyclePolicy(ctx, lifecycle.NewManager(src, "src"), file))
	})
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	for _, r := range src.rules {
		assert.Contains(t, string(data), aws.ToString(r.ID), "the export is missing rule %s", aws.ToString(r.ID))
	}

	dst := &fakeLifecycleBucket{}
	captureStdout(t, func() {
		require.NoError(t, importLifecyclePolicy(ctx, lifecycle.NewManager(dst, "dst"), file))
	})
	assert.Equal(t, exportFixtureRules(), dst.rules, "the imported rules differ from the exported ones")
}

// TestLifecycleImport_KeepsOtherRules: restoring an export merges like applying
// a template (#920). A rule on the bucket that the export doesn't name stays.
func TestLifecycleImport_KeepsOtherRules(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "policy.json")
	src := &fakeLifecycleBucket{rules: exportFixtureRules()[:1], has: true}
	captureStdout(t, func() {
		require.NoError(t, exportLifecyclePolicy(ctx, lifecycle.NewManager(src, "src"), file))
	})

	other := types.LifecycleRule{ID: aws.String("research-keep"), Status: types.ExpirationStatusEnabled,
		Filter: &types.LifecycleRuleFilter{Prefix: aws.String("research/")}, Expiration: &types.LifecycleExpiration{Days: aws.Int32(90)}}
	dst := &fakeLifecycleBucket{rules: []types.LifecycleRule{other}, has: true}
	captureStdout(t, func() {
		require.NoError(t, importLifecyclePolicy(ctx, lifecycle.NewManager(dst, "dst"), file))
	})
	assert.Equal(t, []types.LifecycleRule{other, exportFixtureRules()[0]}, dst.rules)
}
