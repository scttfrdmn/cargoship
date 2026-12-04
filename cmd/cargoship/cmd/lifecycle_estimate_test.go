package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1446: `lifecycle --estimate-size` estimates and never writes to the bucket;
// without --template it is a usage error, not silently ignored.

// readOnlyLifecycleBucket is a bucket with no lifecycle configuration whose
// lifecycle writes fail the test.
type readOnlyLifecycleBucket struct{ t *testing.T }

func (b readOnlyLifecycleBucket) PutBucketLifecycleConfiguration(context.Context, *s3.PutBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.PutBucketLifecycleConfigurationOutput, error) {
	b.t.Errorf("PutBucketLifecycleConfiguration called: --estimate-size must not write to the bucket")
	return nil, errors.New("read-only bucket")
}

func (b readOnlyLifecycleBucket) GetBucketLifecycleConfiguration(context.Context, *s3.GetBucketLifecycleConfigurationInput, ...func(*s3.Options)) (*s3.GetBucketLifecycleConfigurationOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "NoSuchLifecycleConfiguration"}
}

func (b readOnlyLifecycleBucket) DeleteBucketLifecycle(context.Context, *s3.DeleteBucketLifecycleInput, ...func(*s3.Options)) (*s3.DeleteBucketLifecycleOutput, error) {
	b.t.Errorf("DeleteBucketLifecycle called: --estimate-size must not write to the bucket")
	return nil, errors.New("read-only bucket")
}

// withLifecycleAWS makes runLifecycle work through client, in a bucket in
// region, for the rest of t, and fails t if it reaches AWS another way.
func withLifecycleAWS(t *testing.T, client lifecycle.S3Client, region string) {
	t.Helper()
	orig := newLifecycleAWS
	newLifecycleAWS = func(context.Context, string, string) (lifecycleAWS, error) {
		return lifecycleAWS{client: client, bucketRegion: func(context.Context) string { return region }}, nil
	}
	t.Cleanup(func() { newLifecycleAWS = orig })
}

// runLifecycleCmd runs `cargoship lifecycle ARGS...` and returns its stdout and
// stderr.
func runLifecycleCmd(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewLifecycleCmd()
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	c.SilenceErrors = true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// finalClass is the class tmpl's last transition moves chunks to.
func finalClass(t *testing.T, tmpl lifecycle.PolicyTemplate) config.StorageClass {
	t.Helper()
	var final string
	for _, r := range tmpl.Rules {
		if n := len(r.Transitions); n > 0 {
			final = r.Transitions[n-1].StorageClass
		}
	}
	require.NotEmpty(t, final, "template %s has no transitions", tmpl.ID)
	return config.StorageClass(final)
}

func TestLifecycleEstimateSize_EstimatesOnly(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	withLifecycleAWS(t, readOnlyLifecycleBucket{t: t}, "us-west-2")

	for _, tmpl := range lifecycle.GetPredefinedTemplates() {
		t.Run(tmpl.ID, func(t *testing.T) {
			out, errOut, err := runLifecycleCmd(t, "--bucket", "b", "--prefix", "backup", "--template", tmpl.ID, "--estimate-size", "100")
			require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", out, errOut)

			final := finalClass(t, tmpl)
			// The conversions round each product, so the compiler can't fuse
			// one into the subtraction below (an FMA on arm64).
			current := float64(100 * pricingfallback.StoragePrice(config.StorageClassStandard))
			optimized := float64(100 * pricingfallback.StoragePrice(final))
			for _, want := range []string{
				"Savings estimate",
				"Region: us-west-2",
				fmt.Sprintf("STANDARD: $%.2f/month", current),
				fmt.Sprintf("%s: $%.2f/month", final, optimized),
				fmt.Sprintf("Monthly savings: $%.2f", current-optimized),
				"Nothing was applied",
			} {
				assert.Contains(t, out, want)
			}
			assert.NotContains(t, out, "applied successfully")
			// The Price List is unreachable from tests: each price is the
			// table's, and stderr says so.
			assert.Contains(t, errOut, "STANDARD storage priced from CargoShip's built-in table (verified "+pricingfallback.VerifiedOn)
			assert.Contains(t, errOut, string(final)+" storage priced from CargoShip's built-in table")
		})
	}
}

// TestLifecycleEstimateSize_NetOfTheContract: the estimate is net of the
// config file's contract pricing, with the list price and savings beside it.
func TestLifecycleEstimateSize_NetOfTheContract(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n"+edpConfig)
	withLifecycleAWS(t, readOnlyLifecycleBucket{t: t}, "us-east-1")

	out, _, err := runLifecycleCmd(t, "--bucket", "b", "--prefix", "backup", "--template", "archive-optimization", "--estimate-size", "1000")
	require.NoError(t, err)
	list := 1000 * pricingfallback.StoragePrice(config.StorageClassStandard)
	assert.Contains(t, out, fmt.Sprintf("STANDARD: $%.2f/month net (list $%.2f, savings $%.2f)", 0.9*list, list, 0.1*list))
	assert.Contains(t, out, "Discounts applied: EDP")
}

func TestLifecycleEstimateSize_UsageErrors(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	withLifecycleAWS(t, readOnlyLifecycleBucket{t: t}, "us-east-1")
	policy := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(policy, []byte(`{"Rules":[]}`), 0o600))

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"without --template", []string{"--bucket", "b", "--estimate-size", "100"}, "--estimate-size needs --template"},
		{"zero", []string{"--bucket", "b", "--prefix", "p", "--template", "archive-optimization", "--estimate-size", "0"}, "must be a size in GB above 0"},
		{"negative", []string{"--bucket", "b", "--prefix", "p", "--template", "archive-optimization", "--estimate-size", "-5"}, "must be a size in GB above 0"},
		{"not a number", []string{"--bucket", "b", "--prefix", "p", "--template", "archive-optimization", "--estimate-size", "NaN"}, "must be a size in GB above 0"},
		{"with --remove", []string{"--bucket", "b", "--remove", "--estimate-size", "100"}, "can't be combined with --remove"},
		{"with --export", []string{"--bucket", "b", "--export", policy, "--estimate-size", "100"}, "can't be combined with --export"},
		{"with --import", []string{"--bucket", "b", "--import", policy, "--estimate-size", "100"}, "can't be combined with --import"},
		{"with --list-templates", []string{"--list-templates", "--estimate-size", "100"}, "can't be combined with --list-templates"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := runLifecycleCmd(t, tt.args...)
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, ExitUsage, ExitCode(err), "a bad invocation exits 2")
			assert.False(t, strings.Contains(out, "applied successfully"), "nothing is applied")
		})
	}
}
