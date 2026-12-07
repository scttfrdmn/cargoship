package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
)

// TestShowCurrentPolicy_RendersEveryRuleShape pins #1921. `cargoship
// lifecycle --bucket B` shows the bucket's rules, which other tools (the
// console, Terraform) often write. It dereferenced optional fields: a
// date-based transition (Days nil) or a rule with no ID panicked it. It
// showed nothing for a filter by object size, a rule scoped by the
// deprecated top-level prefix, or one that applies to every object, and
// nothing for an expiration by date or of delete markers. Each shape is a
// bucket of its own here, so each renders, or panics, alone.
func TestShowCurrentPolicy_RendersEveryRuleShape(t *testing.T) {
	jan1 := aws.Time(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name string
		rule types.LifecycleRule
		says []string
	}{
		{
			name: "a date-based transition",
			rule: types.LifecycleRule{ID: aws.String("dated"), Status: types.ExpirationStatusEnabled,
				Filter:      &types.LifecycleRuleFilter{Prefix: aws.String("archive/")},
				Transitions: []types.Transition{{Date: jan1, StorageClass: types.TransitionStorageClassGlacier}}},
			says: []string{"🔧 Rule 1: dated\n", "   Prefix: archive/\n", "   Transitions:\n", "      • On 2027-01-01 → GLACIER\n"},
		},
		{
			// S3 refuses one, but a fake or a malformed export can hold it.
			name: "a transition with no time set",
			rule: types.LifecycleRule{ID: aws.String("untimed"), Status: types.ExpirationStatusEnabled,
				Transitions: []types.Transition{{StorageClass: types.TransitionStorageClassGlacier}}},
			says: []string{"      • With no time set → GLACIER\n"},
		},
		{
			name: "a rule with no ID",
			rule: types.LifecycleRule{Status: types.ExpirationStatusEnabled, Filter: &types.LifecycleRuleFilter{Prefix: aws.String("logs/")},
				Transitions: []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassStandardIa}}},
			says: []string{"🔧 Rule 1: (no ID)\n", "   Prefix: logs/\n", "      • After 30 days → STANDARD_IA\n"},
		},
		{
			name: "an empty filter",
			rule: types.LifecycleRule{ID: aws.String("all"), Status: types.ExpirationStatusDisabled,
				Filter: &types.LifecycleRuleFilter{}, Expiration: &types.LifecycleExpiration{Days: aws.Int32(365)}},
			says: []string{"🔧 Rule 1: all\n", "   Status: Disabled\n", "   Filter: every object\n", "   Expiration: After 365 days\n"},
		},
		{
			name: "an empty prefix",
			rule: types.LifecycleRule{ID: aws.String("root"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")}},
			says: []string{"   Filter: every object\n"},
		},
		{
			name: "no filter",
			rule: types.LifecycleRule{ID: aws.String("bare"), Status: types.ExpirationStatusEnabled},
			says: []string{"   Filter: every object\n"},
		},
		{
			name: "the deprecated top-level prefix",
			//lint:ignore SA1019 S3 still returns rules scoped so
			rule: types.LifecycleRule{ID: aws.String("legacy"), Status: types.ExpirationStatusEnabled, Prefix: aws.String("old/")}, //nolint:staticcheck // as above
			says: []string{"   Prefix: old/\n"},
		},
		{
			name: "a tag filter",
			rule: types.LifecycleRule{ID: aws.String("tagged"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{Tag: &types.Tag{Key: aws.String("team"), Value: aws.String("finance")}}},
			says: []string{"   Tag: team = finance\n"},
		},
		{
			name: "a size filter",
			rule: types.LifecycleRule{ID: aws.String("big"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{ObjectSizeGreaterThan: aws.Int64(1 << 20)}},
			says: []string{"   Size: over 1048576 bytes\n"},
		},
		{
			name: "an And filter",
			rule: types.LifecycleRule{ID: aws.String("and"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
					Prefix:                aws.String("data/"),
					Tags:                  []types.Tag{{Key: aws.String("class"), Value: aws.String("log")}},
					ObjectSizeGreaterThan: aws.Int64(128), ObjectSizeLessThan: aws.Int64(1 << 30),
				}}},
			says: []string{"   Prefix: data/\n", "   Tag: class = log\n", "   Size: over 128 bytes\n", "   Size: under 1073741824 bytes\n"},
		},
		{
			name: "an expiration by date",
			rule: types.LifecycleRule{ID: aws.String("expire-dated"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{Prefix: aws.String("tmp/")}, Expiration: &types.LifecycleExpiration{Date: jan1}},
			says: []string{"   Expiration: On 2027-01-01\n"},
		},
		{
			name: "an expiration of delete markers",
			rule: types.LifecycleRule{ID: aws.String("markers"), Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")}, Expiration: &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}},
			says: []string{"   Expiration: expired object delete markers\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &fakeLifecycleBucket{has: true, rules: []types.LifecycleRule{tc.rule}}
			var err error
			out := captureStdout(t, func() { err = showCurrentPolicy(context.Background(), lifecycle.NewManager(bucket, "b")) })
			require.NoError(t, err)
			assert.Contains(t, out, "   Rules: 1\n")
			for _, s := range tc.says {
				assert.Contains(t, out, s)
			}
			for _, bad := range []string{"%!", "<nil>", "0x"} {
				assert.NotContains(t, out, bad, "every field is rendered as a value")
			}
		})
	}
}
