//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestCreateUpload_ResumeRefusesAPlaintextPartialBesideAnEncryptedOne pins
// the #2403 review's item 1. `create upload --resume` read only the
// plaintext partial manifest, and asked about an encrypted one only when
// there was none. So a plaintext partial planted beside an --encrypt-manifest
// upload's encrypted one, recording no encryption, resumed the upload
// unencrypted: it wrote a plaintext manifest naming every file and stored
// the chunks again under the bucket's default encryption, over the ones
// stored under the upload's key. An upload with an encrypted partial manifest
// is resumed as one started with --encrypt-manifest, whatever is beside it.
func TestCreateUpload_ResumeRefusesAPlaintextPartialBesideAnEncryptedOne(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		// args are create upload's resume flags for upload id.
		args func(id string) []string
		// source is the source the plant records; "" for none.
		source string
		// refused checks the refusal of upload id under prefix.
		refused func(t *testing.T, err error, prefix, id string)
	}{
		{name: "named by --upload-id", args: func(id string) []string { return []string{"--resume", "--upload-id", id} },
			refused: func(t *testing.T, err error, prefix, id string) {
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, "--encrypt-manifest")
				assert.ErrorContains(t, err, "cargoship resume "+id)
				assert.ErrorContains(t, err, manifest.UploadKey(prefix, id, manifest.PartialEncryptedManifestFileNameGZ))
				assert.ErrorContains(t, err, "plaintext partial manifest beside it ("+manifest.PartialManifestFileNameGZ+
					") is not read", "the refusal names the plaintext partial it doesn't trust")
			}},
		// The plant records the source, but the auto-detection takes an
		// upload with an encrypted partial manifest for an encrypted one,
		// whatever is beside it, and doesn't choose it. It refused before
		// the fix too: this pins it.
		{name: "auto-detected", args: func(string) []string { return []string{"--resume"} }, source: abs,
			refused: func(t *testing.T, err error, _, id string) {
				assert.ErrorContains(t, err, "with an encrypted manifest (--encrypt-manifest), "+id)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("create-resume-beside-2364-%d", time.Now().UnixNano())
			id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) {
				cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = key, true, e.kms
			})
			plant := &manifest.Manifest{UploadID: id, Bucket: e.bucket, Prefix: prefix, SourcePath: tc.source}
			data, err := plant.ToJSONCompressed()
			require.NoError(t, err)
			_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
			require.NoError(t, err)
			before := e.chunkEncryption(t, prefix, id)

			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix}, tc.args(id)...)...)
			require.Error(t, err, "a plaintext partial manifest beside an encrypted one must not resume the upload "+
				"unencrypted: %s", out)
			tc.refused(t, err, prefix, id)
			for _, k := range e.keys(t, prefix) {
				assert.False(t, strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ), "no plaintext manifest is written: %s", k)
			}
			assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")
		})
	}
}

// TestCreateUpload_ResumeRefusesAKeyOnlyItsObjectsShow pins the #2403
// review's round-2 item 1. On a host without the upload's local state, an
// --encrypt-manifest upload whose encrypted partial manifest was deleted,
// with a plaintext one stored in its place or with nothing, resumed
// unencrypted. Nothing left recorded its key, so the run took "no saved
// progress", started afresh under the ID, stored the chunk the interrupted
// run had stored under the key again under the bucket's default encryption,
// and wrote a plaintext manifest naming every file. A run killed after its
// first chunk and before its first partial-manifest save, resumed so, did
// the same with no one deleting anything. Only the objects it stored show
// the key then, so a resume reads one, and refuses to store the rest
// without that key.
func TestCreateUpload_ResumeRefusesAKeyOnlyItsObjectsShow(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	sealed := func(cfg *pipeline.PipelineConfig) {
		cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = key, true, e.kms
	}
	keyed := func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key }

	for _, tc := range []struct {
		name string
		// started sets the interrupted run's encryption.
		started func(*pipeline.PipelineConfig)
		// partial is the partial manifest the run left that is deleted.
		partial string
		// plant stores a plaintext partial manifest in its place.
		plant bool
		// args are the resume's own flags.
		args []string
		// refused is set when the resume must refuse.
		refused bool
	}{
		{name: "its encrypted partial deleted", started: sealed, partial: manifest.PartialEncryptedManifestFileNameGZ, refused: true},
		{name: "its encrypted partial replaced by a plaintext one", started: sealed,
			partial: manifest.PartialEncryptedManifestFileNameGZ, plant: true, refused: true},
		// The run killed before its first partial-manifest save.
		{name: "interrupted before its first save, resumed without its key", started: keyed,
			partial: manifest.PartialManifestFileNameGZ, refused: true},
		{name: "interrupted before its first save, resumed with its key", started: keyed,
			partial: manifest.PartialManifestFileNameGZ, args: []string{"--kms-key-id", key}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("create-resume-objects-2364-%d", time.Now().UnixNano())
			id := e.partialOnlyUpload(t, src, prefix, tc.started)
			e.deleteKeys(t, manifest.UploadKey(prefix, id, tc.partial))
			if tc.plant {
				plant := &manifest.Manifest{UploadID: id, Bucket: e.bucket, Prefix: prefix, SourcePath: abs}
				data, err := plant.ToJSONCompressed()
				require.NoError(t, err)
				_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
				require.NoError(t, err)
			}
			before := e.chunkEncryption(t, prefix, id)
			require.NotEmpty(t, before, "the interrupted run stored a chunk")
			for k, enc := range before {
				require.Equal(t, key, enc.KMSKeyID, "%s is stored under the upload's key", k)
			}

			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, tc.args...)...)
			if !tc.refused {
				require.NoError(t, err, "a resume with the key its objects show resumes: %s", out)
				for k, enc := range e.chunkEncryption(t, prefix, id) {
					assert.Equal(t, key, enc.KMSKeyID, "%s is stored under the upload's key", k)
				}
				return
			}
			require.Error(t, err, "a resume that would store the rest of the upload without the key its objects show "+
				"must refuse: %s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, key, "the refusal names the key")
			assert.ErrorContains(t, err, "cargoship resume "+id, "and the way forward")
			for _, k := range e.keys(t, prefix) {
				assert.False(t, strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ), "no plaintext manifest is written: %s", k)
			}
			assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")
		})
	}
}

// TestCreateUpload_ResumeTakesABucketDefaultUnderTheKeyItsObjectsShow is the
// control for TestCreateUpload_ResumeRefusesAKeyOnlyItsObjectsShow: an upload
// started without a key in a bucket whose default encryption is SSE-KMS
// stored its chunks under the bucket's key, and a resume without a key
// stores the rest there too, so it isn't refused.
func TestCreateUpload_ResumeTakesABucketDefaultUnderTheKeyItsObjectsShow(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	_, err := e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(key)}}}}})
	require.NoError(t, err)
	src := interruptedSource(t)
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprintf("with its partial manifest %t", partial), func(t *testing.T) {
			prefix := fmt.Sprintf("create-resume-default-2364-%d", time.Now().UnixNano())
			id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
			if !partial {
				e.deleteKeys(t, manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ))
			}
			before := e.chunkEncryption(t, prefix, id)
			require.NotEmpty(t, before, "the interrupted run stored a chunk")
			for k, enc := range before {
				require.Equal(t, key, enc.KMSKeyID, "%s is stored under the bucket's key", k)
			}

			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			require.NoError(t, err, "a resume that stores the rest under the bucket's key resumes: %s", out)
		})
	}
}

// TestCreateUpload_ResumeRefusesWhenItsObjectsCantBeRead is
// TestCreateUpload_ResumeRefusesAKeyOnlyItsObjectsShow where the objects
// can't be listed: nothing then shows the key, so the resume is refused
// (exit 1), unless --kms-key-id names the key the rest is stored under. It
// then goes on, and warns that the objects weren't checked.
func TestCreateUpload_ResumeRefusesWhenItsObjectsCantBeRead(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("create-resume-unread-2364-%d", time.Now().UnixNano())
	id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key })
	e.deleteKeys(t, manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ))
	useEndpoint(t, denyingListOf(t, manifest.UploadKey(prefix, id, "")))
	before := e.chunkEncryption(t, prefix, id)

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, "a resume whose objects can't be read to show its key must refuse: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "the encryption of the objects it stored, which shows it, can't be read")
	assert.ErrorContains(t, err, "AccessDenied")
	assert.ErrorContains(t, err, "--kms-key-id naming the key it was started with")
	assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")

	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", key)
	require.NoError(t, err, "--kms-key-id names the key: %s", out)
	assert.Contains(t, out, "the rest is stored as --kms-key-id says")
	for k, enc := range e.chunkEncryption(t, prefix, id) {
		assert.Equal(t, key, enc.KMSKeyID, "%s is stored under the upload's key", k)
	}
}

// TestCreateUpload_ResumeSaysTheStateAndS3Disagree pins the #2403 review's
// round-2 item 2. An encrypted partial manifest stored beside a plaintext
// upload's partial, by anyone who may write to the bucket, refused every
// resume of it for having been started with --encrypt-manifest, though its
// local resume state records that it wasn't, and named `cargoship resume`,
// which refused too. It is still refused: the refusal now says the two
// disagree, and how to get past it.
func TestCreateUpload_ResumeSaysTheStateAndS3Disagree(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("create-resume-stray-sealed-2364-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	stray := manifest.UploadKey(prefix, id, manifest.PartialEncryptedManifestFileNameGZ)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(stray),
		Body: strings.NewReader("not a manifest")})
	require.NoError(t, err)

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, "a resume beside an encrypted partial manifest is refused: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "disagree")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+stray, "the refusal names the stray object")
	assert.NotContains(t, err.Error(), "was started with --encrypt-manifest", "the local state records it wasn't")

	// `cargoship resume`, which the refusal named, refuses through the
	// pipeline's check, and says the same.
	out, err = runResumeCmd(t, id)
	require.Error(t, err, "a resume beside an encrypted partial manifest is refused: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "disagree")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+stray, "the refusal names the stray object")
	assert.NotContains(t, err.Error(), "was started with --encrypt-manifest", "the local state records it wasn't")
}
