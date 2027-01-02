package config

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoaders_RefuseLocalstackEndpointAlone_3171 pins #3171: LoadAWSConfig
// took LOCALSTACK_ENDPOINT for the endpoint when AWS_ENDPOINT_URL was unset,
// and no longer reads it. Set alone, it is refused by both loaders,
// cargoship-cost's and the CLI's, before the config is loaded: ignored, it
// would send every request to AWS rather than to the emulator it names. With
// the region given, neither loader makes a request.
func TestLoaders_RefuseLocalstackEndpointAlone_3171(t *testing.T) {
	ctx := context.Background()
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("LOCALSTACK_ENDPOINT", "http://localhost:4566")

	cfg, err := LoadAWSConfig(ctx, "", "us-east-1")
	require.Error(t, err, "LoadAWSConfig: the endpoint is %q", aws.ToString(cfg.BaseEndpoint))
	assert.Contains(t, err.Error(), "LOCALSTACK_ENDPOINT")
	assert.Contains(t, err.Error(), "set AWS_ENDPOINT_URL")
	assert.ErrorIs(t, err, ErrLocalstackEndpoint)

	_, _, err = LoadRegionalConfig(ctx, RegionalConfigOptions{Region: "us-east-1"})
	require.Error(t, err, "LoadRegionalConfig")
	assert.ErrorIs(t, err, ErrLocalstackEndpoint)

	// With AWS_ENDPOINT_URL set, it is the endpoint.
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	cfg, err = LoadAWSConfig(ctx, "", "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:1", aws.ToString(cfg.BaseEndpoint))
	_, _, err = LoadRegionalConfig(ctx, RegionalConfigOptions{Region: "us-east-1"})
	require.NoError(t, err)
}
