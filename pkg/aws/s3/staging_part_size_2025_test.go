package s3

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNewStagingTransporter_RefusesAPartSizeUnderS3sMinimum pins #2025's
// first half. With staging on, the stager's chunk size was the part size in
// whole MiB, and its buffer pool divided by it, so any part size under 1 MiB,
// 0 included, panicked with an integer divide by zero. A part size from 1 MiB
// to under 5 MiB made a transporter whose every part but the last S3 refuses
// (EntityTooSmall). Each is now refused with an error, as S3's 5 MiB minimum
// part size; staging off, the part size isn't the stager's, and isn't
// checked here.
func TestNewStagingTransporter_RefusesAPartSizeUnderS3sMinimum(t *testing.T) {
	for _, tt := range []struct {
		name     string
		partSize int64
		ok       bool
	}{
		{"none", 0, false},
		{"512 KiB", 512 << 10, false},
		{"1 MiB", 1 << 20, false},
		{"a byte under 5 MiB", 5<<20 - 1, false},
		{"negative", -1, false},
		{"5 MiB", 5 << 20, true},
		{"16 MiB", 16 << 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var st *StagingTransporter
			var err error
			require.NotPanics(t, func() {
				st, err = NewStagingTransporter(context.Background(), &s3.Client{}, awsconfig.S3Config{
					Bucket:             "test-bucket",
					MultipartChunkSize: tt.partSize,
					Concurrency:        2,
				}, DefaultStagingConfig(), nil)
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
			assert.Contains(t, err.Error(), "5 MiB")
		})
	}

	st, err := NewStagingTransporter(context.Background(), &s3.Client{}, awsconfig.S3Config{Bucket: "test-bucket"},
		&StagingConfig{EnableStaging: false}, nil)
	require.NoError(t, err, "staging off, the part size isn't the stager's")
	assert.NotNil(t, st)
}

// TestStagedPart_ReleasesOnceBothHaveEnded: a part's staged chunk is
// released once, when the later of its staging, on a staging worker, and its
// upload ends (#2025).
func TestStagedPart_ReleasesOnceBothHaveEnded(t *testing.T) {
	var released atomic.Int32
	p := newStagedPart(func() { released.Add(1) })
	p.done()
	assert.Zero(t, released.Load(), "one of the two hasn't ended")
	p.done()
	assert.Equal(t, int32(1), released.Load())

	for range 200 {
		var released atomic.Int32
		p := newStagedPart(func() { released.Add(1) })
		var wg sync.WaitGroup
		wg.Add(2)
		for range 2 {
			go func() { defer wg.Done(); p.done() }()
		}
		wg.Wait()
		require.Equal(t, int32(1), released.Load(), "ended at once, released once")
	}
}
