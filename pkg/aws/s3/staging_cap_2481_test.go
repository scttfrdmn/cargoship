package s3

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNewStagingTransporter_RefusesACapUnderOnePart pins #2481's first
// half. Since #2477 the stager refuses a part that would take what it holds
// over MaxStagingMemoryMB, so with a cap under one part, 0 included, no full
// part was ever staged: staging was accepted, then every full part
// refused. Such a cap is refused when the transporter is made, as a part
// under 5 MiB is (#2025); staging off, the cap isn't the stager's, and
// isn't checked.
func TestNewStagingTransporter_RefusesACapUnderOnePart(t *testing.T) {
	const part = 16 << 20
	for _, tt := range []struct {
		name    string
		capMiB  int
		staging bool
		ok      bool
	}{
		{"no cap", 0, true, false},
		{"half a part", 8, true, false},
		{"a MiB under a part", 15, true, false},
		{"one part", 16, true, true},
		{"many parts", 256, true, true},
		{"no cap, staging off", 0, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultStagingConfig()
			config.EnableStaging, config.MaxStagingMemoryMB = tt.staging, tt.capMiB
			var st *StagingTransporter
			var err error
			require.NotPanics(t, func() {
				st, err = NewStagingTransporter(context.Background(), &s3.Client{}, awsconfig.S3Config{
					Bucket:             "test-bucket",
					MultipartChunkSize: part,
					Concurrency:        2,
				}, config, nil)
			})
			if st != nil {
				t.Cleanup(func() { _ = st.Stop() })
			}
			if tt.ok {
				require.NoError(t, err)
				assert.NotNil(t, st)
				return
			}
			require.Error(t, err)
			assert.Nil(t, st)
			assert.Contains(t, err.Error(), "MaxStagingMemoryMB")
			assert.Contains(t, err.Error(), "16777216-byte part")
		})
	}
}
