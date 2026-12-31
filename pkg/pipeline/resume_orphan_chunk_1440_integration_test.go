//go:build integration

package pipeline

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResume_DropsTheStoredChunkItReplaced pins #1440's orphan chunk: a
// resume can't skip a stored chunk when one of its files changed, so it
// uploads all of that chunk's files again and binds them to the new chunks.
// The stored chunk stayed listed in the final manifest, with no file bound to
// it, and its object stayed in S3, billed: the data was stored twice. The
// final manifest now lists only chunks a file is bound to, and the replaced
// chunk's object is deleted.
func TestResume_DropsTheStoredChunkItReplaced(t *testing.T) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	require.NoError(t, err)
	pathStyle := func(o *s3.Options) { o.UsePathStyle = substrateURL != "" }
	plain := s3.NewFromConfig(cfg, pathStyle)
	flaky := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) {
		o.HTTPClient = &http.Client{Transport: &failOneChunk{next: http.DefaultTransport}}
	})

	src := t.TempDir()
	writeRandomFiles(t, src, "a", 300, 40*1024)
	prefix := fmt.Sprintf("resume-orphan-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	newPipe := func(client *s3.Client, resume bool) *Pipeline {
		t.Helper()
		resumeID := ""
		if resume {
			resumeID = uploadID
		}
		p, err := NewPipeline(&PipelineConfig{
			ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
			S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
			UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
			UploadID: uploadID, ResumeMode: resume, ResumeUploadID: resumeID,
			EnableManifest: true, EnablePartialManifest: true, PartialManifestSaveInterval: time.Hour,
			SourcePath: src, DirectUploadMaxFiles: 1,
			ChunkingConfig: &chunking.ChunkingConfig{
				Workers: 2, AvailableMemory: 1 << 30,
				TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
			},
			EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		})
		require.NoError(t, err)
		return p
	}

	r1, err := runClosed(ctx, newPipe(flaky, false), src)
	require.NoError(t, err)
	require.False(t, r1.Success)
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	require.NotEmpty(t, partial.Chunks, "run 1 must have stored some chunks")

	// Change one file of a stored chunk, so the resume can't skip that chunk.
	replaced := partial.Chunks[0]
	var victim string
	for _, f := range partial.Files {
		if f.S3Key == replaced.S3Key {
			victim = f.Path
			break
		}
	}
	require.NotEmpty(t, victim, "the stored chunk must hold a file")
	buf := make([]byte, 40*1024)
	_, err = rand.Read(buf)
	require.NoError(t, err)
	p := filepath.FromSlash(victim)
	if !filepath.IsAbs(p) {
		p = filepath.Join(src, p)
	}
	require.NoError(t, os.WriteFile(p, buf, 0o600))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(p, later, later))

	r2, err := runClosed(ctx, newPipe(plain, true), src)
	require.NoError(t, err)
	require.True(t, r2.Success, "resume errors: %v", r2.Errors)

	m, err := manifest.DownloadFromS3(ctx, plain, bucket, prefix, uploadID)
	require.NoError(t, err)
	assert.Len(t, m.Files, 300)
	bound := map[string]bool{}
	for _, f := range m.Files {
		bound[f.S3Key] = true
	}
	listed := map[string]bool{}
	for _, c := range m.Chunks {
		listed[c.S3Key] = true
		assert.True(t, bound[c.S3Key], "chunk %s is listed, but no file is bound to it", c.S3Key)
	}
	assert.False(t, listed[replaced.S3Key], "the replaced chunk %s must not be listed", replaced.S3Key)
	assert.Equal(t, len(m.Chunks), m.TotalChunks)
	var shardChunks int
	for _, s := range m.Shards {
		shardChunks += s.ChunkCount
		for _, k := range s.ChunkKeys {
			assert.True(t, listed[k], "shard %d lists chunk %s, which the manifest doesn't", s.ID, k)
		}
	}
	assert.Equal(t, len(m.Chunks), shardChunks, "the shards' chunk counts")
	// #1447: compression_ratio is over the chunks the manifest lists, not the
	// replaced one too.
	var stored, original int64
	for _, c := range m.Chunks {
		stored += c.CompressedSize
		original += c.UncompressedSize
	}
	require.Positive(t, original)
	assert.InDelta(t, float64(stored)/float64(original), m.CompressionRatio, 1e-12,
		"compression_ratio must be the listed chunks' stored over original bytes")
	v := manifest.NewValidator(m).Validate()
	assert.True(t, v.Valid, "validation errors: %v", v.Errors)

	// Every chunk object in S3 is one the manifest lists.
	pager := s3.NewListObjectsV2Paginator(plain, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			key := strings.TrimPrefix(aws.ToString(o.Key), prefix+"/")
			if strings.Contains(key, "/chunk-") {
				assert.True(t, listed[key], "chunk object %s is stored, billed, and in no manifest", key)
			}
		}
	}
}
