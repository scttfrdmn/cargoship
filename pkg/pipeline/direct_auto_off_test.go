package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDisableAutoDirectUpload pins the pipeline half of #1243: with automatic
// direct mode off, a tiny workload is packed, and an explicit --direct-upload
// or --force-direct-upload still goes direct. NewPipeline turns
// EnableAutoDirectUpload back on, so setting it false alone did nothing.
func TestDisableAutoDirectUpload(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  PipelineConfig
		want bool
	}{
		{"automatic", PipelineConfig{}, false},
		{"automatic, EnableAutoDirectUpload explicitly true", PipelineConfig{EnableAutoDirectUpload: true}, false},
		{"--direct-upload", PipelineConfig{EnableDirectUpload: true}, true},
		{"--force-direct-upload", PipelineConfig{ForceDirectUpload: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.S3Client, cfg.S3Bucket = &s3.Client{}, "b"
			DisableAutoDirectUpload(&cfg)
			p, err := NewPipeline(&cfg)
			require.NoError(t, err)
			defer p.cancel()
			assert.Equal(t, tc.want, p.shouldUseDirectUpload(3, 3*1024))
		})
	}
}
