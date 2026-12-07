//go:build integration

package pipeline

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestAnalyzeFinalBalance_FailureDeletesTheNewChunks pins the #1791 review's
// p4: when the analysis of the rebalanced manifest fails, RebalanceShards
// fails, so no manifest naming the new chunks is stored, and they are
// deleted. A manifest with no shards is the analysis's only failure, which a
// rebalance can't make, so the step is called on one.
func TestAnalyzeFinalBalance_FailureDeletesTheNewChunks(t *testing.T) {
	f := newModeFixture(t)
	key := fmt.Sprintf("final-analysis-%d/uploads/u/shard-0/chunk-rebalance-7.tar.zst", time.Now().UnixNano())
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key),
		Body: strings.NewReader("cargoship-test #1791 final analysis")})
	require.NoError(t, err)

	result := &RebalanceResult{NewChunkKeys: []string{key}}
	_, err = analyzeFinalBalance(f.ctx, &manifest.Manifest{}, result, &RebalanceConfig{S3Client: f.plain, Bucket: f.bucket})
	require.ErrorContains(t, err, "failed to analyze final balance")
	assert.ErrorContains(t, err, "the new chunks it wrote are deleted")

	_, err = f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
	var notFound *types.NotFound
	assert.True(t, errors.As(err, &notFound), "the new chunk must be deleted, got %v", err)
}
