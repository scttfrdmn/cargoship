//go:build integration

package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResume_RefusesAPartialManifestNotSealedUnderItsKey pins #2364. A resume
// read an --encrypt-manifest upload's partial manifest, which says what the
// interrupted run stored, with any KMS key it could decrypt with. Someone who
// may write to the bucket and use a second key the writer may decrypt with
// could store a partial in its place sealed under that key, or a plaintext one,
// steering what the resume treats as stored and skips. A resume now refuses a
// partial sealed under another key than the upload's own, an alias resolved
// to the key it points at now, and a plaintext one stored since v0.43.0, when
// every --encrypt-manifest upload's partial was encrypted (#913).
func TestResume_RefusesAPartialManifestNotSealedUnderItsKey(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the emulator: it creates KMS keys")
	}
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
	kmsClient := kms.NewFromConfig(cfg)
	newKey := func() string {
		k, err := kmsClient.CreateKey(ctx, &kms.CreateKeyInput{})
		require.NoError(t, err)
		return aws.ToString(k.KeyMetadata.Arn)
	}
	key, other := newKey(), newKey()

	// interrupted starts an --encrypt-manifest upload under kmsKey whose run
	// fails, and returns its upload ID, prefix and partial manifest.
	interrupted := func(t *testing.T, src, kmsKey string) (string, string, *manifest.Manifest) {
		t.Helper()
		prefix := fmt.Sprintf("resume-partial-2364-%d", time.Now().UnixNano())
		uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
		// A transport of its own: failOneChunk fails the first chunk it sees.
		flaky := s3.NewFromConfig(cfg, pathStyle, func(o *s3.Options) {
			o.HTTPClient = &http.Client{Transport: &failOneChunk{next: http.DefaultTransport}}
		})
		p, err := NewPipeline(resumeConfig2364(bucket, prefix, region, uploadID, src, flaky, kmsClient, kmsKey, false))
		require.NoError(t, err)
		r, err := runClosed(ctx, p, src)
		require.NoError(t, err)
		require.False(t, r.Success)
		obj, err := plain.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialEncryptedManifestFileNameGZ))})
		require.NoError(t, err)
		raw, err := readAll(obj.Body)
		require.NoError(t, err)
		_ = obj.Body.Close()
		partial, err := manifest.DecryptPartialManifest(ctx, kmsClient, raw, uploadID)
		require.NoError(t, err)
		require.NotEmpty(t, partial.Chunks)
		return uploadID, prefix, partial
	}
	put := func(t *testing.T, key string, body []byte) {
		t.Helper()
		_, err := plain.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	resume := func(prefix, uploadID, src, kmsKey string) error {
		p, err := NewPipeline(resumeConfig2364(bucket, prefix, region, uploadID, src, plain, kmsClient, kmsKey, true))
		if err != nil {
			return err
		}
		r, err := runClosed(ctx, p, src)
		if err == nil && !r.Success {
			err = fmt.Errorf("resume failed: %v", r.Errors)
		}
		return err
	}

	t.Run("sealed under another key", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, partial := interrupted(t, src, key)
		sealed, err := partial.EncryptedPartialBytes(ctx, kmsClient, other)
		require.NoError(t, err)
		put(t, manifest.UploadKey(prefix, uploadID, manifest.PartialEncryptedManifestFileNameGZ), sealed)

		err = resume(prefix, uploadID, src, key)
		require.Error(t, err, "a resume must not trust a partial manifest sealed under another key")
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), other)
		assert.Contains(t, err.Error(), key)
	})
	t.Run("a plaintext one in place of the encrypted one", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, partial := interrupted(t, src, key)
		data, err := partial.ToJSON()
		require.NoError(t, err)
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, err = zw.Write(data)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		_, err = plain.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialEncryptedManifestFileNameGZ))})
		require.NoError(t, err)
		put(t, manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ), buf.Bytes())

		err = resume(prefix, uploadID, src, key)
		require.Error(t, err, "a resume must not trust a plaintext partial manifest of an encrypted upload")
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	})
	// #2403 review item 1: a resume without the KMS settings read the
	// plaintext partial, and looked for an encrypted one only when there was
	// none. One planted beside the encrypted one, recording no encryption,
	// resumed the upload unencrypted.
	t.Run("a plaintext one beside the encrypted one, resumed without the KMS settings", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, partial := interrupted(t, src, key)
		partial.Encryption = nil
		data, err := partial.ToJSONCompressed()
		require.NoError(t, err)
		put(t, manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ), data)

		pc := resumeConfig2364(bucket, prefix, region, uploadID, src, plain, kmsClient, key, true)
		pc.KMSKeyID, pc.EncryptManifest, pc.KMSClient = "", false, nil
		p, err := NewPipeline(pc)
		if err == nil {
			var r *Result
			r, err = runClosed(ctx, p, src)
			if err == nil && !r.Success {
				err = fmt.Errorf("resume failed: %v", r.Errors)
			}
		}
		require.Error(t, err, "a plaintext partial beside an encrypted one must not resume the upload unencrypted")
		assert.ErrorContains(t, err, "was started with --encrypt-manifest")
		assert.ErrorContains(t, err, manifest.UploadKey(prefix, uploadID, manifest.PartialEncryptedManifestFileNameGZ))
		assert.ErrorContains(t, err, "the plaintext one beside it ("+manifest.PartialManifestFileNameGZ+") is not read")
		_, err = plain.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket),
			Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ))})
		assert.True(t, manifest.IsNotFound(err), "no plaintext manifest is written: %v", err)
	})
	t.Run("its own, sealed under its key, resumes", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, _ := interrupted(t, src, key)
		require.NoError(t, resume(prefix, uploadID, src, key))
	})
	// An upload under an alias: the partial is sealed under the key the alias
	// points at, which the resume resolves the alias to.
	alias := fmt.Sprintf("alias/cargoship-test-2364-%d", time.Now().UnixNano())
	_, err = kmsClient.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: aws.String(key)})
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = kmsClient.DeleteAlias(ctx, &kms.DeleteAliasInput{AliasName: aws.String(alias)}) })
	t.Run("under an alias, resumes", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, _ := interrupted(t, src, alias)
		require.NoError(t, resume(prefix, uploadID, src, alias))
	})
	t.Run("under an alias re-pointed since", func(t *testing.T) {
		src := t.TempDir()
		writeRandomFiles(t, src, "f-", 200, 30*1024)
		uploadID, prefix, _ := interrupted(t, src, alias)
		_, err := kmsClient.UpdateAlias(ctx, &kms.UpdateAliasInput{AliasName: aws.String(alias), TargetKeyId: aws.String(other)})
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = kmsClient.UpdateAlias(ctx, &kms.UpdateAliasInput{AliasName: aws.String(alias), TargetKeyId: aws.String(key)})
		})
		err = resume(prefix, uploadID, src, alias)
		require.Error(t, err, "the alias names another key now")
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), alias+" (now key "+other+")")
	})
}

// resumeConfig2364 is the pipeline config of an --encrypt-manifest upload of
// src under key, as TestResume_EncryptedUploadStaysEncrypted builds it, or of
// its resume.
func resumeConfig2364(bucket, prefix, region, uploadID, src string, client *s3.Client, kmsClient *kms.Client, key string,
	resume bool) *PipelineConfig {
	pc := &PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: bucket, S3Prefix: prefix, S3Region: region,
		UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
		UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
		PartialManifestSaveInterval: time.Hour, SourcePath: src, DirectUploadMaxFiles: 1,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		KMSKeyID: key, EncryptManifest: true, KMSClient: kmsClient,
	}
	if resume {
		pc.ResumeMode, pc.ResumeUploadID = true, uploadID
	}
	return pc
}
