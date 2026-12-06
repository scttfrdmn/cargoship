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
		// #1770 review: .amazonaws.com in every partition, as the AWS KMS guide says.
		assert.Contains(t, string(policy), `"s3.*.amazonaws.com"`, "kms:ViaService names S3 by .amazonaws.com in China too")
		assert.NotContains(t, string(policy), "amazonaws.com.cn")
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
		{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub},
	} {
		for _, tc := range []struct {
			name  string
			flags []string
			want  string
		}{
			{"a key in another partition", []string{"--region", "us-west-2",
				"--kms-key-arn", "arn:aws-us-gov:kms:us-gov-west-1:111122223333:key/abcd"}, "different AWS partitions"},
			// #1770 review: no test failed when isWriterPolicyUsage dropped it.
			{"a key in an unknown partition", []string{"--kms-key-arn", "arn:aws-gov:kms:us-gov-west-1:111122223333:key/abcd"},
				`unknown AWS partition "aws-gov"`},
			// #1770 review: each was taken to be in aws.
			{"an upper-case --region", []string{"--region", "CN-NORTH-1"}, "not an AWS region name"},
			{"a --region with a space", []string{"--region", "cn-north-1 "}, "not an AWS region name"},
		} {
			t.Run(args[0]+", "+tc.name, func(t *testing.T) {
				a := append(append([]string{}, args...), tc.flags...)
				if args[0] == "init" {
					a = append(a, "--out", filepath.Join(t.TempDir(), "bundle")) // one per row
				}
				out, err := runGhostship(t, a...)
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	}
}

// pinShellRegion sets the shell's region to us-east-1 for a test that wants
// the aws partition: with neither --region nor --kms-key-arn, a writer
// policy's partition is AWS_REGION's (#1763).
func pinShellRegion(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "")
}

// TestPolicyTests_DontReadTheShellsRegion: the tests that want the aws
// partition pass whatever the shell's region is (#1770 review: they failed
// with AWS_REGION in GovCloud or China).
func TestPolicyTests_DontReadTheShellsRegion(t *testing.T) {
	for _, region := range []string{"cn-north-1", "us-gov-west-1"} {
		t.Run(region, func(t *testing.T) {
			t.Setenv("AWS_REGION", region)
			t.Setenv("AWS_DEFAULT_REGION", region)
			t.Run("MatchesInit", TestGhostshipIAMPolicy_MatchesInit)
			t.Run("DataPrefix", TestIAMPolicyDataPrefix)
		})
	}
}

// TestGhostshipPolicy_RefusesAProfileItCantLoad pins the #1770 review: a
// --profile, or the config file's aws.profile, that names no profile fell
// back to us-east-1, so the policy was made for aws with exit 0 whatever
// partition the writer is in.
func TestGhostshipPolicy_RefusesAProfileItCantLoad(t *testing.T) {
	keyDir := t.TempDir()
	_, err := runGhostship(t, "config-keygen", "--out", keyDir)
	require.NoError(t, err)
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	initArgs := func() []string {
		return []string{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")}
	}
	const fileProfile = "aws:\n  profile: nosuch-1770\n"
	for _, tc := range []struct {
		name, config string
		args         []string
		want         string
	}{
		{"init --profile", "", append(initArgs(), "--profile", "nosuch-1770"), "nosuch-1770"},
		{"init, the config file's aws.profile", fileProfile, initArgs(), `sets aws.profile "nosuch-1770"`},
		{"iam-policy, the config file's aws.profile", fileProfile,
			[]string{"iam-policy", "s3://b/nas", "--writer-id", "w1"}, `sets aws.profile "nosuch-1770"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome(t, tc.config)
			out, err := runGhostship(t, tc.args...)
			require.Error(t, err, "a profile that can't be loaded gave a policy for aws:\n%s", out)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	// With --region, the profile isn't read for the partition.
	t.Run("init --profile --region", func(t *testing.T) {
		configHome(t, "")
		_, err := runGhostship(t, append(initArgs(), "--profile", "nosuch-1770", "--region", "cn-north-1")...)
		require.NoError(t, err)
	})
}
