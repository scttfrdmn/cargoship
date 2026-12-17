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
			// INTELLIGENT_TIERING's monitoring fee on the 1,024 objects
			// assumed, $0.0026, rounds away at 2 digits here;
			// TestLifecycleEstimateSize_CountsTheMonitoringFee checks it.
			// Any other class's is the most the 1,024 objects can cost
			// there (#2469).
			optimized := float64(100 * pricingfallback.StoragePrice(final))
			if final != config.StorageClassIntelligentTiering {
				optimized = transitionBound2469(final, 1024, 100)
			}
			for _, want := range []string{
				"Savings estimate",
				"Region: us-west-2",
				fmt.Sprintf("STANDARD: $%.2f/month", current),
				fmt.Sprintf("%s: at most $%.2f/month", final, optimized),
				fmt.Sprintf("Monthly savings: at least $%.2f (", current-optimized),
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

	// The review of #2467, N-c: with the count assumed, the most
	// INTELLIGENT_TIERING's monitoring fee can be is net of the contract
	// too: 1,000 GB holds 8,192,000 objects of 128 KiB.
	bound := 8192000 * pricingfallback.IntelligentTieringMonitoringFee / 1000
	for _, tc := range []struct {
		template string
		want     []string
	}{
		{"archive-optimization", nil},
		{"intelligent-tiering", []string{fmt.Sprintf("the fee is at most $%.4f/month net (list $%.4f, savings $%.4f), "+
			"with every object at 128 KB.\n", 0.9*bound, bound, 0.1*bound)}},
	} {
		t.Run(tc.template, func(t *testing.T) {
			out, _, err := runLifecycleCmd(t, "--bucket", "b", "--prefix", "backup", "--template", tc.template, "--estimate-size", "1000")
			require.NoError(t, err)
			list := 1000 * pricingfallback.StoragePrice(config.StorageClassStandard)
			assert.Contains(t, out, fmt.Sprintf("STANDARD: $%.2f/month net (list $%.2f, savings $%.2f)", 0.9*list, list, 0.1*list))
			assert.Contains(t, out, "Discounts applied: EDP")
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
		})
	}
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
		// #2444
		{"negative --estimate-objects", []string{"--bucket", "b", "--prefix", "p", "--template", "intelligent-tiering", "--estimate-size", "100", "--estimate-objects", "-1"}, "--estimate-objects -1: give a count of 0 or more"},
		{"--estimate-objects alone", []string{"--bucket", "b", "--prefix", "p", "--template", "intelligent-tiering", "--estimate-objects", "10"}, "--estimate-objects goes with --estimate-size"},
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

// TestLifecycleEstimateSize_CountsTheMonitoringFee pins #2444: the estimate
// of a template that moves chunks to INTELLIGENT_TIERING left out the
// class's monitoring fee, $0.0025 per 1,000 objects of 128 KB or more a
// month, so a bucket of such objects was estimated low. It is counted on the
// objects --estimate-objects gives, else on one per 100 MiB, as the budget
// gate assumes for a chunked upload, and on no more than the size holds at
// 128 KB each.
func TestLifecycleEstimateSize_CountsTheMonitoringFee(t *testing.T) {
	unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	withLifecycleAWS(t, readOnlyLifecycleBucket{t: t}, "us-east-1")
	storage := float64(100 * pricingfallback.StoragePrice(config.StorageClassIntelligentTiering))
	fee := func(objects int64) float64 {
		return float64(objects) * pricingfallback.IntelligentTieringMonitoringFee / 1000
	}

	// The review of #2467: one object per 100 MiB is low for a prefix of
	// smaller objects, 100 times at 1 MiB, so an assumed count says so, and
	// says the most the fee can be: 100 GB holds 819,200 objects of 128 KiB.
	assumedLow := "   One per 100 MiB is low for smaller objects, as a direct upload's files or a small incremental " +
		"version's chunks are: the fee is at most " + fmt.Sprintf("$%.4f", fee(819200)) +
		"/month, with every object at 128 KB.\n" +
		"   For the count, pass --estimate-objects the prefix's object count from S3's listing or Storage Lens, " +
		"which counts every version's chunks; the Objects line of `cargoship estimate` on the source counts one full upload.\n"
	for _, tc := range []struct {
		name    string
		args    []string
		objects int64
		on      string
		savings string
	}{
		// The savings is minus the fee, $0.0026, which rounds to $0.00,
		// not $-0.00.
		{"assumed", nil, 1024, "on 1024 objects, assumed one per 100 MiB\n" + assumedLow,
			"   Monthly savings: at least $0.00 (-0.1%)\n"},
		{"given", []string{"--estimate-objects", "400000"}, 400000, "on 400000 objects\n",
			"   Monthly savings: at least $-1.00 (-43.5%)\n"},
		// 100 GB holds 819,200 objects of 128 KiB: the rest are smaller, and
		// pay no fee.
		{"more than the size holds", []string{"--estimate-objects", "1000000"}, 819200,
			"on 819200 of the 1000000 objects, as many as 100.0 GB holds at 128 KB each\n",
			"   Monthly savings: at least $-2.05 (-89.0%)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut, err := runLifecycleCmd(t, append([]string{"--bucket", "b", "--prefix", "backup", "--template",
				"intelligent-tiering", "--estimate-size", "100"}, tc.args...)...)
			require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", out, errOut)
			assert.Contains(t, out, fmt.Sprintf("After the last transition, in INTELLIGENT_TIERING: at most $%.2f/month, on ",
				storage+fee(tc.objects)))
			assert.Contains(t, out, fmt.Sprintf("Of that, the INTELLIGENT_TIERING monitoring fee: $%.4f/month, %s",
				fee(tc.objects), tc.on))
			if tc.args != nil {
				assert.NotContains(t, out, "is low for smaller objects", "a count given is the count")
			}
			assert.Contains(t, out, tc.savings)
			assert.Contains(t, out, "priced at its Frequent Access tier, STANDARD's price, the most it costs")
			assert.Contains(t, out, "Not counted: retrieval, transition requests and minimum storage durations.\n")
			assert.Contains(t, errOut, "INTELLIGENT_TIERING monitoring priced from CargoShip's built-in table")
		})
	}
}
