//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uploadedURL uploads smallTree under prefix with args and returns the
// upload's s3://bucket/prefix/uploads/ID.
func (e *uploadEmulator) uploadedURL(t *testing.T, prefix string, args ...string) string {
	t.Helper()
	_, err := e.upload(t, smallTree(t), prefix, args...)
	require.NoError(t, err)
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))
}

// TestDownload_RefusesTwoSelections pins #1461: --files, --pattern and
// --shard-ids each select the files, and the first one set won, so `--files
// a.txt --pattern '*.sh'` downloaded a.txt and ignored the pattern. Two of
// them are a usage error, and nothing is downloaded.
func TestDownload_RefusesTwoSelections(t *testing.T) {
	e := newUploadEmulator(t)
	url := e.uploadedURL(t, "dl-1461", "--direct-upload=false")
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--files", "a.txt", "--pattern", "*.sh"}, "--files and --pattern each select"},
		{[]string{"--pattern", "*.txt", "--shard-ids", "0"}, "--pattern and --shard-ids each select"},
		{[]string{"--files", "a.txt", "--pattern", "*", "--shard-ids", "0"}, "--files and --pattern and --shard-ids each select"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out := t.TempDir()
			res, err := runOut(t, NewDownloadCmd(), append([]string{url, out, "--region", testRegion}, tt.args...)...)
			require.Error(t, err, res)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			entries, rerr := os.ReadDir(out)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "nothing may be downloaded")
		})
	}
}

// TestLifecycle_RefusesTwoOperations pins #1461: --list-templates, --remove,
// --export, --import and --template each choose the operation, and the first
// one set won, so `--template bogus --prefix p --remove` removed every
// CargoShip rule. Two of them are a usage error, and the rules are untouched.
func TestLifecycle_RefusesTwoOperations(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	rule := types.LifecycleRule{
		ID: aws.String("cargoship-archive-optimization"), Status: types.ExpirationStatusEnabled,
		Filter:      &types.LifecycleRuleFilter{Prefix: aws.String("p/")},
		Transitions: []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassGlacierIr}},
	}
	_, err := e.s3.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(e.bucket), LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{rule}}})
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "policy.json")
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--template", "bogus", "--prefix", "p", "--remove"}, "--remove and --template each choose"},
		{[]string{"--export", file, "--remove"}, "--remove and --export each choose"},
		{[]string{"--import", file, "--template", "archive-optimization", "--prefix", "p"}, "--import and --template each choose"},
		{[]string{"--list-templates", "--remove"}, "--list-templates and --remove each choose"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out, err := e.lifecycleCmd(t, tt.args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			got, gerr := e.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
			require.NoError(t, gerr, "the bucket's rules are gone")
			require.Len(t, got.Rules, 1)
			assert.Equal(t, "cargoship-archive-optimization", aws.ToString(got.Rules[0].ID))
		})
	}
}

// TestBalance_JSONWithRebalanceRefused pins #1461: `balance --dry-run
// --format json` (and --execute) printed text tables on stdout, where a script
// expected JSON. The rebalance report is text only, so the pair is a usage
// error, refused before the manifest is read.
func TestBalance_JSONWithRebalanceRefused(t *testing.T) {
	e := newUploadEmulator(t)
	url := e.uploadedURL(t, "bal-1461", "--direct-upload=false")
	for _, mode := range []string{"--dry-run", "--execute"} {
		t.Run(mode, func(t *testing.T) {
			out, err := runOut(t, NewBalanceCmd(), url, mode, "--format", "json", "--region", testRegion)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--format json reports the balance analysis only, and "+mode)
		})
	}
	out, err := runOut(t, NewBalanceCmd(), url, "--format", "json", "--region", testRegion)
	require.NoError(t, err, "the JSON analysis still works: %s", out)
}
