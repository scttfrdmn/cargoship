package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipPolicy_FIPSRegionIsItsPartitions pins round 2 of the #1770
// review: --region us-gov-west-1-fips, or AWS_REGION=fips-us-gov-west-1,
// gave a policy for arn:aws: while the S3 client sends its requests to
// GovCloud.
func TestGhostshipPolicy_FIPSRegionIsItsPartitions(t *testing.T) {
	configHome(t, "")
	for _, region := range []string{"us-gov-west-1-fips", "fips-us-gov-west-1"} {
		t.Run("--region "+region, func(t *testing.T) {
			policyAllIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1", "--region", region), "aws-us-gov")
		})
	}
	t.Run("AWS_REGION", func(t *testing.T) {
		t.Setenv("AWS_REGION", "fips-us-gov-west-1")
		policyAllIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1"), "aws-us-gov")
	})
}

// TestGhostshipPolicy_InvalidRegionSaysWhatSetIt pins round 2 of the #1770
// review: a region not written as one was refused without saying where it
// came from. With no --region on the command line, it may be the
// environment's, the profile's or the config file's.
func TestGhostshipPolicy_InvalidRegionSaysWhatSetIt(t *testing.T) {
	keyDir := t.TempDir()
	_, err := runGhostship(t, "config-keygen", "--out", keyDir)
	require.NoError(t, err)
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	for _, tc := range []struct {
		name, config string
		env          map[string]string
		profile      string // an AWS config file's [profile p1] region
		flags        []string
		want         string
	}{
		{name: "--region", flags: []string{"--region", "CN-NORTH-1"}, want: `--region sets the region: not an AWS region name: "CN-NORTH-1"`},
		{name: "AWS_REGION", env: map[string]string{"AWS_REGION": "CN-NORTH-1"}, want: "AWS_REGION sets the region: not an AWS region name"},
		{name: "AWS_DEFAULT_REGION", env: map[string]string{"AWS_DEFAULT_REGION": "us-gov-west-1 "},
			want: "AWS_DEFAULT_REGION sets the region: not an AWS region name"},
		// #1792: the SDK reads AWS_REGION first, so with both set it is the one
		// named. Nothing set both, so the other order passed.
		{name: "AWS_REGION over AWS_DEFAULT_REGION", env: map[string]string{"AWS_REGION": "CN-NORTH-1", "AWS_DEFAULT_REGION": "us-west-2"},
			want: `AWS_REGION sets the region: not an AWS region name: "CN-NORTH-1"`},
		{name: "the profile", env: map[string]string{"AWS_PROFILE": "p1"}, profile: "Us-Gov-West-1",
			want: `the AWS profile sets the region: not an AWS region name: "Us-Gov-West-1"`},
		{name: "aws.region", config: "aws:\n  region: CN-NORTH-1\n", want: "aws.region in "},
	} {
		for _, cmdArgs := range [][]string{
			{"iam-policy", "s3://b/nas", "--writer-id", "w1"},
			{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub},
		} {
			t.Run(cmdArgs[0]+", "+tc.name, func(t *testing.T) {
				configHome(t, tc.config)
				if tc.profile != "" {
					awsConfig := filepath.Join(t.TempDir(), "aws-config")
					require.NoError(t, os.WriteFile(awsConfig, []byte("[profile p1]\nregion = "+tc.profile+"\n"), 0o600))
					t.Setenv("AWS_CONFIG_FILE", awsConfig)
				}
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				args := append(append([]string{}, cmdArgs...), tc.flags...)
				if cmdArgs[0] == "init" {
					args = append(args, "--out", filepath.Join(t.TempDir(), "bundle"))
				}
				out, err := runGhostship(t, args...)
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.Contains(t, err.Error(), tc.want)
				if tc.config != "" {
					assert.Contains(t, err.Error(), ".cargoship.yaml sets the region", "the config file is named")
				}
			})
		}
	}
}

// policyAllIn asserts that every ARN of the writer policy is in partition.
func policyAllIn(t *testing.T, policy []byte, partition string) {
	t.Helper()
	res := policyResources(t, policy)
	require.NotEmpty(t, res)
	for sid, arns := range res {
		for _, arn := range strings.Split(arns, ",") {
			assert.True(t, strings.HasPrefix(arn, "arn:"+partition+":"), "%s: %s is not in %s", sid, arn, partition)
		}
	}
}
