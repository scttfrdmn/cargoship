//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLifecycle_FlagsTheOperationIgnoresAreRefused pins #2212: `lifecycle
// --remove --prefix x` ignored --prefix and removed every CargoShip rule in
// the bucket, the template applied to another prefix included, and said
// "removed successfully". --export, --import and showing the rules took a
// --prefix too, and --list-templates a --bucket and a --region, and ignored
// them. Each is now a usage error, refused before the bucket is read.
func TestLifecycle_FlagsTheOperationIgnoresAreRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	out, err := e.lifecycleCmd(t, "--prefix", "y", "--template", "archive-optimization")
	require.NoError(t, err, out)
	rules := func(t *testing.T) []string {
		t.Helper()
		got, gerr := e.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
		require.NoError(t, gerr, "the bucket's rules are gone")
		var ids []string
		for _, r := range got.Rules {
			ids = append(ids, aws.ToString(r.ID))
		}
		return ids
	}
	applied := rules(t)
	require.NotEmpty(t, applied)

	exported := filepath.Join(t.TempDir(), "policy.json")
	out, err = e.lifecycleCmd(t, "--export", exported)
	require.NoError(t, err, out)
	notWritten := filepath.Join(t.TempDir(), "not-written.json")

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"--remove --prefix", []string{"--remove", "--prefix", "x"}, "--prefix applies only with --template"},
		{"--remove --prefix \"\"", []string{"--remove", "--prefix", ""}, "--prefix applies only with --template"},
		{"--export --prefix", []string{"--export", notWritten, "--prefix", "y"}, "--prefix applies only with --template"},
		{"--import --prefix", []string{"--import", exported, "--prefix", "y"}, "--prefix applies only with --template"},
		{"show --prefix", []string{"--prefix", "y"}, "--prefix applies only with --template"},
		{"--list-templates --bucket", []string{"--list-templates"}, "--list-templates reads no bucket"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := e.lifecycleCmd(t, tt.args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, out, "successfully")
			assert.Equal(t, applied, rules(t), "the bucket's rules changed")
			_, statErr := os.Stat(notWritten)
			assert.True(t, os.IsNotExist(statErr), "an export was written")
		})
	}

	t.Run("--list-templates alone still lists", func(t *testing.T) {
		var buf bytes.Buffer
		c := NewLifecycleCmd()
		c.SetArgs([]string{"--list-templates"})
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		var runErr error
		listed := captureStdout(t, func() { runErr = c.Execute() })
		require.NoError(t, runErr, buf.String())
		assert.Contains(t, listed, "archive-optimization")
	})
	t.Run("--remove alone still removes", func(t *testing.T) {
		out, err := e.lifecycleCmd(t, "--remove")
		require.NoError(t, err, out)
		_, gerr := e.s3.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
		require.Error(t, gerr, "the managed rules are removed")
		assert.True(t, strings.Contains(gerr.Error(), "NoSuchLifecycleConfiguration"), "%v", gerr)
	})
}
