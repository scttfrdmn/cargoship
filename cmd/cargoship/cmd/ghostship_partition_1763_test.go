package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipPolicy_ARNsAreInTheRegionsPartition pins #1763 in the two
// commands that write a writer policy: iam-policy and init (whose policy
// --mint attaches) named the aws partition in every S3 ARN, so in aws-cn or
// aws-us-gov the policy granted no S3 access. --region, or the KMS key ARN,
// gives the partition; a region and a key in different partitions are a
// usage error.
func TestGhostshipPolicy_ARNsAreInTheRegionsPartition(t *testing.T) {
	configHome(t, "")
	keyDir := t.TempDir()
	_, err := runGhostship(t, "config-keygen", "--out", keyDir)
	require.NoError(t, err)
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	allIn := func(t *testing.T, policy []byte, partition string) {
		t.Helper()
		res := policyResources(t, policy)
		require.NotEmpty(t, res)
		for sid, arns := range res {
			for _, arn := range strings.Split(arns, ",") {
				assert.True(t, strings.HasPrefix(arn, "arn:"+partition+":"), "%s: %s is not in %s", sid, arn, partition)
			}
		}
	}

	t.Run("iam-policy --region", func(t *testing.T) {
		allIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1", "--region", "us-gov-west-1"), "aws-us-gov")
		allIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1", "--region", "cn-north-1", "--write-only"), "aws-cn")
	})
	t.Run("iam-policy, the key's partition", func(t *testing.T) {
		policy := iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1", "--write-only",
			"--kms-key-arn", "arn:aws-cn:kms:cn-north-1:111122223333:key/abcd")
		allIn(t, policy, "aws-cn")
		assert.Contains(t, string(policy), `"s3.*.amazonaws.com.cn"`, "kms:ViaService must name S3 in China")
	})
	t.Run("iam-policy, the region the SDK finds", func(t *testing.T) {
		configHome(t, "aws:\n  region: cn-north-1\n")
		allIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1"), "aws-cn")
		t.Setenv("AWS_REGION", "us-gov-east-1") // the environment beats the file
		allIn(t, iamPolicyStdout(t, "s3://b/nas", "--writer-id", "w1"), "aws-us-gov")
	})
	t.Run("init --region", func(t *testing.T) {
		bundle := filepath.Join(t.TempDir(), "bundle")
		_, err := runGhostship(t, "init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub, "--out", bundle,
			"--region", "us-gov-west-1")
		require.NoError(t, err)
		policy, err := os.ReadFile(filepath.Join(bundle, "iam-policy.json"))
		require.NoError(t, err)
		allIn(t, policy, "aws-us-gov")
	})
	for _, args := range [][]string{
		{"iam-policy", "s3://b/nas", "--writer-id", "w1"},
		{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
	} {
		t.Run(args[0]+", a key in another partition", func(t *testing.T) {
			out, err := runGhostship(t, append(args, "--region", "us-west-2",
				"--kms-key-arn", "arn:aws-us-gov:kms:us-gov-west-1:111122223333:key/abcd")...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "different AWS partitions")
		})
	}
}
