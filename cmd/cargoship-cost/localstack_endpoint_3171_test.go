package main

import (
	"bytes"
	"context"
	"flag"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestSetupRun_RefusesLocalstackEndpointAlone_3171 pins #3171: cargoship-cost
// took LOCALSTACK_ENDPOINT for the endpoint when AWS_ENDPOINT_URL was unset
// (LoadAWSConfig), and no longer reads it. Set alone, it is refused, exit 2,
// as cargoship refuses it, saying to set AWS_ENDPOINT_URL: ignored, every
// request would go to AWS rather than to the emulator it names. setupRun
// makes no request.
func TestSetupRun_RefusesLocalstackEndpointAlone_3171(t *testing.T) {
	regionEnv(t, "us-west-2")
	for _, name := range []string{"config", "region", "aws-profile", "storage-class"} {
		setFlag(t, name, flag.Lookup(name).DefValue)
	}
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("LOCALSTACK_ENDPOINT", "http://localhost:4566")

	var stderr bytes.Buffer
	run, code, err := setupRun(context.Background(), &stderr)
	if run != nil {
		t.Logf("the endpoint is %q", aws.ToString(run.aws.BaseEndpoint))
	}
	require.Error(t, err)
	assert.Equal(t, exitUsage, code, "%v", err)
	assert.Contains(t, err.Error(), "LOCALSTACK_ENDPOINT")
	assert.Contains(t, err.Error(), "set AWS_ENDPOINT_URL")
	assert.ErrorIs(t, err, cargoconfig.ErrLocalstackEndpoint)
}
