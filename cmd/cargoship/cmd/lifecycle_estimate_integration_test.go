//go:build integration

package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
)

// TestLifecycleEstimateSize_LeavesTheBucketAlone pins #1446 against the
// emulator: `lifecycle --template T --estimate-size N` applied the template,
// replacing the bucket's CargoShip lifecycle rules, though the docs said to
// estimate before you apply. It now only estimates.
func TestLifecycleEstimateSize_LeavesTheBucketAlone(t *testing.T) {
	e := newUploadEmulator(t) // skips when substrateURL == ""
	for _, tmpl := range lifecycle.GetPredefinedTemplates() {
		t.Run(tmpl.ID, func(t *testing.T) {
			out, err := e.lifecycleCmd(t, "--prefix", "backup", "--template", tmpl.ID, "--estimate-size", "100")
			require.NoError(t, err, out)

			_, err = e.s3.GetBucketLifecycleConfiguration(context.Background(),
				&s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(e.bucket)})
			var apiErr smithy.APIError
			require.True(t, errors.As(err, &apiErr), "the estimate wrote a lifecycle configuration to the bucket (err %v)", err)
			assert.Equal(t, "NoSuchLifecycleConfiguration", apiErr.ErrorCode())
		})
	}
}
