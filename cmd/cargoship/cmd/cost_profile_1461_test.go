package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadAWSConfigForCost_ReadsTheConfigFile pins #1461: the cost commands
// and the dashboard's cost views loaded AWS config with the built-in default
// profile and region (us-east-1), so the config file's aws.profile and
// aws.region were ignored, and an s3:// budget store was read under another
// identity than the budget gates use. They now resolve both as every other
// command does (#989): the flag, then the environment, then the file.
func TestLoadAWSConfigForCost_ReadsTheConfigFile(t *testing.T) {
	ctx := context.Background()
	profiles := "[profile research]\nregion = ap-south-1\naws_access_key_id = AKIDRESEARCH\naws_secret_access_key = secret\n"

	t.Run("aws.profile selects the profile", func(t *testing.T) {
		configHome(t, "aws:\n  profile: research\n")
		path := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(path, []byte(profiles), 0o600))
		t.Setenv("AWS_CONFIG_FILE", path)
		awsCfg, cc, err := loadAWSConfigForCost(ctx, "")
		require.NoError(t, err)
		creds, err := awsCfg.Credentials.Retrieve(ctx)
		require.NoError(t, err)
		assert.Equal(t, "AKIDRESEARCH", creds.AccessKeyID, "the research profile's credentials")
		assert.Equal(t, "ap-south-1", awsCfg.Region, "the research profile's region")
		assert.Equal(t, "ap-south-1", cc.Region, "costs are priced in the region the config resolved")
	})
	t.Run("a missing aws.profile names the config file", func(t *testing.T) {
		configHome(t, "aws:\n  profile: no-such-profile\n")
		_, _, err := loadAWSConfigForCost(ctx, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `.cargoship.yaml sets aws.profile "no-such-profile"`)
	})
	t.Run("aws.region applies when nothing else names one", func(t *testing.T) {
		configHome(t, "aws:\n  region: eu-west-2\n")
		awsCfg, cc, err := loadAWSConfigForCost(ctx, "")
		require.NoError(t, err)
		assert.Equal(t, "eu-west-2", awsCfg.Region)
		assert.Equal(t, "eu-west-2", cc.Region)
	})
	t.Run("AWS_REGION beats aws.region", func(t *testing.T) {
		configHome(t, "aws:\n  region: eu-west-2\n")
		t.Setenv("AWS_REGION", "us-east-2")
		awsCfg, _, err := loadAWSConfigForCost(ctx, "")
		require.NoError(t, err)
		assert.Equal(t, "us-east-2", awsCfg.Region)
	})
	t.Run("--region beats both", func(t *testing.T) {
		configHome(t, "aws:\n  region: eu-west-2\n")
		t.Setenv("AWS_REGION", "us-east-2")
		awsCfg, cc, err := loadAWSConfigForCost(ctx, "ca-central-1")
		require.NoError(t, err)
		assert.Equal(t, "ca-central-1", awsCfg.Region)
		assert.Equal(t, "ca-central-1", cc.Region)
	})
}
