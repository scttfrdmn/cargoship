//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// objectTags returns an object's tag set as a map.
func objectTags(t *testing.T, client *s3.Client, bucket, key string) map[string]string {
	t.Helper()
	out, err := client.GetObjectTagging(context.Background(), &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err, "GetObjectTagging %s", key)
	tags := make(map[string]string, len(out.TagSet))
	for _, tag := range out.TagSet {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	return tags
}

// isManifestObject reports whether key is one of an upload's manifest objects
// (final, partial or encrypted): a "manifest.*" name directly under uploads/<id>/.
func isManifestObject(key string) bool {
	parts := strings.Split(key, "/")
	n := len(parts)
	return n >= 3 && parts[n-3] == "uploads" && strings.HasPrefix(parts[n-1], "manifest.")
}

// assertChunkTags checks every object under prefix: data objects (chunks and
// direct objects) carry the chunk tag and manifests carry none, and returns how
// many of each it saw.
func assertChunkTags(t *testing.T, client *s3.Client, bucket, prefix string) (data, manifests int) {
	t.Helper()
	p := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, obj := range page.Contents {
			k := aws.ToString(obj.Key)
			t.Cleanup(func() {
				_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
			})
			tags := objectTags(t, client, bucket, k)
			if isManifestObject(k) {
				manifests++
				assert.NotContains(t, tags, lifecycle.ChunkTagKey, "manifest %s must never carry the chunk tag", k)
				continue
			}
			data++
			assert.Equal(t, lifecycle.ChunkTagValue, tags[lifecycle.ChunkTagKey],
				"data object %s must carry %s=%s, or lifecycle templates never transition it", k, lifecycle.ChunkTagKey, lifecycle.ChunkTagValue)
		}
	}
	return data, manifests
}

func tagTestEnv(t *testing.T) (bucket, region string, cfg aws.Config) {
	t.Helper()
	// These tests read and write object tags (GetObjectTagging/PutObjectTagging),
	// which the real-AWS CI role is not granted: on the v0.44.0 tag run every one
	// failed with 403 AccessDenied. Tagging is opt-in (--tag-chunks) and needs no
	// permission by default, so the emulator lane is where this is verified.
	if substrateURL == "" {
		t.Skip("needs the emulator: reads object tags, which the real-AWS CI role is not granted (s3:GetObjectTagging)")
	}
	bucket = os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region = os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)
	return bucket, region, cfg
}

// tagPathCase is one upload path: a transporter (or the SDK transfer manager),
// multi-prefix or single-prefix sharding, direct mode, an encrypted manifest.
type tagPathCase struct {
	name        string
	transporter string // "" = the SDK transfer manager
	multiPrefix bool
	direct      bool
	encrypt     bool
}

// tagPathCases covers every path that writes a data object.
var tagPathCases = []tagPathCase{
	{name: "sdk multi-prefix", multiPrefix: true},
	{name: "sdk single prefix"},
	{name: "basic transporter", transporter: "basic", multiPrefix: true},
	{name: "staging transporter", transporter: "staging", multiPrefix: true},
	{name: "adaptive transporter", transporter: "adaptive", multiPrefix: true},
	{name: "optimized transporter", transporter: "optimized", multiPrefix: true},
	{name: "single-prefix transporter", transporter: "basic"},
	{name: "direct upload", direct: true, multiPrefix: true},
	{name: "encrypted manifest", multiPrefix: true, encrypt: true},
}

// runTagPathUpload uploads a small tree on tc's path, with mutate applied to the
// config, and returns the prefix it wrote under.
func runTagPathUpload(t *testing.T, client *s3.Client, cfg aws.Config, bucket, region string, tc tagPathCase, mutate func(*PipelineConfig)) string {
	t.Helper()
	src := t.TempDir()
	writeRandomFiles(t, src, "f", 4, 8*1024)
	prefix := fmt.Sprintf("chunk-tag-%d", time.Now().UnixNano())
	pc := &PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID:       fmt.Sprintf("u-%d", time.Now().UnixNano()),
		EnableManifest: true, SourcePath: src,
		EnableMultiPrefix: tc.multiPrefix, ShardCount: 4, WorkersPerPrefix: 1,
	}
	if tc.direct {
		pc.ForceDirectUpload = true
	} else {
		pc.DirectUploadMaxFiles = 1 // force the chunked path
	}
	if tc.encrypt {
		if substrateURL == "" {
			t.Skip("needs the emulator: it creates a KMS key")
		}
		kc := kms.NewFromConfig(cfg)
		key, err := kc.CreateKey(context.Background(), &kms.CreateKeyInput{})
		require.NoError(t, err)
		pc.KMSClient, pc.KMSKeyID, pc.EncryptManifest = kc, aws.ToString(key.KeyMetadata.Arn), true
	}
	if tc.transporter != "" {
		tr, err := NewPipelineTransporter(TransporterConfig{
			Type:     TransporterType(tc.transporter),
			S3Client: client,
			S3Config: awsconfig.S3Config{Bucket: bucket, MultipartChunkSize: 64 * 1024 * 1024, Concurrency: 4},
		})
		require.NoError(t, err)
		pc.Transporter = tr
	}
	if mutate != nil {
		mutate(pc)
	}

	p, err := NewPipeline(pc)
	require.NoError(t, err)
	r, err := runClosed(context.Background(), p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	return prefix
}

// TestUpload_DefaultUploadIsUntagged pins the opt-in half of #1077. A tagged
// PUT needs s3:PutObjectTagging, so tagging by default would break every backup
// that runs under a policy granting only s3:PutObject. Without TagChunks, no
// object on any path carries a tag.
func TestUpload_DefaultUploadIsUntagged(t *testing.T) {
	bucket, region, cfg := tagTestEnv(t)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })
	for _, tc := range tagPathCases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := runTagPathUpload(t, client, cfg, bucket, region, tc, nil)
			n := 0
			p := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/")})
			for p.HasMorePages() {
				page, err := p.NextPage(context.Background())
				require.NoError(t, err)
				for _, obj := range page.Contents {
					k := aws.ToString(obj.Key)
					n++
					assert.Empty(t, objectTags(t, client, bucket, k), "a default upload must not tag %s", k)
				}
			}
			require.Positive(t, n)
		})
	}
}

// TestUpload_EveryDataObjectCarriesTheChunkTag pins #1077. The lifecycle
// templates transition only objects tagged cargoship-object=chunk (#993). With
// the opt-in, every data object (packed chunks on every transporter, the SDK
// path with and without multi-prefix sharding, and direct-mode objects) must
// carry it, and no manifest may.
func TestUpload_EveryDataObjectCarriesTheChunkTag(t *testing.T) {
	bucket, region, cfg := tagTestEnv(t)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })
	for _, tc := range tagPathCases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := runTagPathUpload(t, client, cfg, bucket, region, tc, func(pc *PipelineConfig) { pc.TagChunks = true })
			data, manifests := assertChunkTags(t, client, bucket, prefix)
			require.Positive(t, data, "the upload must have written data objects")
			require.Positive(t, manifests, "the upload must have written a manifest")
		})
	}
}

// TestUpload_PartialManifestCarriesNoChunkTag: a failed --tag-chunks run keeps
// a partial manifest for resume. Its chunks carry the tag; the partial manifest
// doesn't (#1077).
func TestUpload_PartialManifestCarriesNoChunkTag(t *testing.T) {
	bucket, region, cfg := tagTestEnv(t)
	transport := &failOneChunk{next: http.DefaultTransport}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = substrateURL != ""
		o.HTTPClient = &http.Client{Transport: transport}
	})
	plain := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })

	src := t.TempDir()
	writeRandomFiles(t, src, "f", 20, 300*1024)
	prefix := fmt.Sprintf("chunk-tag-partial-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, TagChunks: true,
		EnablePartialManifest: true, PartialManifestSaveInterval: time.Hour,
		SourcePath: src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
	})
	require.NoError(t, err)
	r, err := runClosed(context.Background(), p, src)
	require.NoError(t, err)
	require.Positive(t, transport.failed.Load(), "the injected failure must have fired")
	require.False(t, r.Success)

	partial := fmt.Sprintf("%s/uploads/%s/manifest.partial.json.gz", prefix, uploadID)
	_, err = plain.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(partial)})
	require.NoError(t, err, "the failed run must keep its partial manifest")
	data, manifests := assertChunkTags(t, plain, bucket, prefix)
	require.Positive(t, data, "some chunks must have been uploaded")
	require.Equal(t, 1, manifests, "only the partial manifest")
}

// TestRebalance_NewChunkCarriesTheChunkTag: rebalance writes new chunk objects,
// tagged like the uploader's when it opts in and untagged otherwise (#1077).
func TestRebalance_NewChunkCarriesTheChunkTag(t *testing.T) {
	bucket, _, cfg := tagTestEnv(t)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })
	for _, tagChunks := range []bool{false, true} {
		key := fmt.Sprintf("chunk-tag-rebalance-%d/uploads/u-1/shard-0/chunk-rebalanced.tar.zst", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		})
		_, err := createAndUploadChunk(context.Background(), client, bucket, key, []extractedFile{
			{Entry: manifest.FileEntry{Path: "a.txt", ModTime: time.Now()}, Data: []byte("cargoship-test rebalance a\n")},
		}, "zstd", types.StorageClassStandard, tagChunks, true)
		require.NoError(t, err)
		if tagChunks {
			assert.Equal(t, lifecycle.ChunkTagValue, objectTags(t, client, bucket, key)[lifecycle.ChunkTagKey])
		} else {
			assert.Empty(t, objectTags(t, client, bucket, key), "rebalance must not tag without the opt-in")
		}
	}
}
