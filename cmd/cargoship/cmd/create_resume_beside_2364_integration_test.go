//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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
//
// Round 3: a plaintext partial in its place that records another key was
// believed, since the check ran only for one that records none (nit 2), and
// so was an object outside KMS stored where it sorts first, since only the
// first object listed was read (nit 3). Either resumed the upload under the
// planter's choice of encryption, the chunk stored under the key included.
func TestCreateUpload_ResumeRefusesAKeyOnlyItsObjectsShow(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key, other := e.newKey(t), e.newKey(t)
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
		// plantKey is the key the plant records; "" for none.
		plantKey string
		// extra is an object stored under the upload, outside KMS; "" for none.
		extra string
		// args are the resume's own flags.
		args []string
		// refused is set when the resume must refuse.
		refused bool
	}{
		{name: "its encrypted partial deleted", started: sealed, partial: manifest.PartialEncryptedManifestFileNameGZ, refused: true},
		{name: "its encrypted partial replaced by a plaintext one", started: sealed,
			partial: manifest.PartialEncryptedManifestFileNameGZ, plant: true, refused: true},
		{name: "its encrypted partial replaced by a plaintext one that records another key", started: sealed,
			partial: manifest.PartialEncryptedManifestFileNameGZ, plant: true, plantKey: other, refused: true},
		{name: "its encrypted partial deleted, an object outside KMS listed first", started: sealed,
			partial: manifest.PartialEncryptedManifestFileNameGZ, extra: "shard-0/!", refused: true},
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
				if tc.plantKey != "" {
					plant.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: tc.plantKey}
				}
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
			if tc.extra != "" {
				extra := manifest.UploadKey(prefix, id, tc.extra)
				_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(extra), Body: strings.NewReader("not a chunk")})
				require.NoError(t, err)
				before[extra] = e.chunkEncryption(t, prefix, id)[extra]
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

// TestCreateUpload_ResumeOfAKeylessUploadWhoseBucketDefaultCantBeRead pins
// the #2403 review's round-3 item 1. A keyless upload in a bucket whose
// default encryption is SSE-KMS stored its chunks under the bucket's key,
// and a role that may not read the default (s3:GetEncryptionConfiguration,
// which the documented role lacks) was refused, exit 2, for "another key",
// with no way past: `--kms-key-id ""` took the same path, and a partial
// that records no key takes no other key (#1624). It resumed before round
// 3. The default that can't be read leaves the objects unchecked now: exit
// 1, naming the permission, and `--kms-key-id ""` resumes it with a warning.
func TestCreateUpload_ResumeOfAKeylessUploadWhoseBucketDefaultCantBeRead(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	_, err := e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
				SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(key)}}}}})
	require.NoError(t, err)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("create-resume-default-unread-2364-%d", time.Now().UnixNano())
	id := e.partialOnlyUpload(t, src, prefix, func(*pipeline.PipelineConfig) {})
	useEndpoint(t, denyingBucketEncryption(t))
	before := e.chunkEncryption(t, prefix, id)
	require.NotEmpty(t, before, "the interrupted run stored a chunk")

	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, "the objects can't be checked without the bucket's default: %s", out)
	assert.Equal(t, ExitError, ExitCode(err), "can't be checked, not another key: %v", err)
	assert.ErrorContains(t, err, "s3:GetEncryptionConfiguration", "the refusal names the permission")
	assert.ErrorContains(t, err, `--kms-key-id ""`, "and the way past")
	// #2403 review round 4, item 1: and the key its objects are under.
	assert.ErrorContains(t, err, " is under KMS key "+key, "the refusal names the key the objects show")
	assert.ErrorContains(t, err, `--kms-key-id "" only if `+key, "and when the way past is right")
	assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")

	out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", "")
	require.NoError(t, err, `--kms-key-id "" says the upload has no key: %s`, out)
	assert.Contains(t, out, "the rest is stored as --kms-key-id says")
	for k, enc := range e.chunkEncryption(t, prefix, id) {
		assert.Equal(t, key, enc.KMSKeyID, "%s is stored under the bucket's key", k)
	}
}

// TestCreateUpload_ResumeWithoutTheBucketDefaultNamesTheKeyItsObjectsShow
// pins the #2403 review's round-4 item 1, and round 5's. A role that may not
// read the bucket's default encryption, as the documented one couldn't,
// resuming an upload under a KMS key whose partial manifest was deleted, got
// only the exit-1 refusal. It named the permission and offered --kms-key-id
// "", not the key the upload's objects are under, and with that flag the run
// stored the chunk stored under the key again outside it. The refusal names
// the object and its key now, says "" is right only if that key is the
// bucket's default, and offers the key. Round 5: create upload writes its
// manifest in plaintext, so it offers the key only for an upload started
// without --encrypt-manifest, and says nothing here can tell: with the key,
// an --encrypt-manifest upload resumed here, and its manifest, which names
// every file, was written in plaintext, with no warning. An upload started
// without it resumes with the key under the key, as it was started.
func TestCreateUpload_ResumeWithoutTheBucketDefaultNamesTheKeyItsObjectsShow(t *testing.T) {
	for _, tc := range []struct {
		name            string
		encryptManifest bool
	}{
		{name: "started with --encrypt-manifest", encryptManifest: true},
		{name: "started without --encrypt-manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			key := e.newKey(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("create-resume-default-named-2364-%d", time.Now().UnixNano())
			id := e.partialOnlyUpload(t, src, prefix, func(cfg *pipeline.PipelineConfig) {
				cfg.KMSKeyID, cfg.EncryptManifest, cfg.KMSClient = key, tc.encryptManifest, e.kms
			})
			partial := manifest.PartialManifestFileNameGZ
			if tc.encryptManifest {
				partial = manifest.PartialEncryptedManifestFileNameGZ
			}
			e.deleteKeys(t, manifest.UploadKey(prefix, id, partial))
			useEndpoint(t, denyingBucketEncryption(t))
			before := e.chunkEncryption(t, prefix, id)
			require.NotEmpty(t, before, "the interrupted run stored a chunk")

			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
			require.Error(t, err, "the objects can't be checked without the bucket's default: %s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, " is under KMS key "+key, "the refusal names the key the objects show")
			assert.ErrorContains(t, err, "--kms-key-id "+key+", the key its objects are under, if it was started "+
				"with that key and without --encrypt-manifest", "and offers it, for an upload started without --encrypt-manifest")
			assert.ErrorContains(t, err, `--kms-key-id "" only if `+key, "and says when no key is right")
			assert.ErrorContains(t, err, "create upload writes its manifest, which names every file, in plaintext, "+
				"and nothing here tells whether it was started with --encrypt-manifest", "and why")
			assert.ErrorContains(t, err, "cargoship resume "+id, "and how to resume one that was")
			assert.Equal(t, before, e.chunkEncryption(t, prefix, id), "no chunk is stored again")
			if tc.encryptManifest {
				return
			}

			out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", key)
			require.NoError(t, err, "--kms-key-id names the key its objects show: %s", out)
			for k, enc := range e.chunkEncryption(t, prefix, id) {
				assert.Equal(t, key, enc.KMSKeyID, "%s is stored under the upload's key", k)
			}
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err, "its manifest is stored, in plaintext, as it was started")
			require.NotNil(t, m.Encryption)
			assert.False(t, m.Encryption.ManifestEncrypted)
			assert.Equal(t, key, m.Encryption.DataKMSKeyID)
		})
	}
}

// denyingBucketEncryption is a proxy in front of the emulator that refuses,
// with 403 AccessDenied, every GetBucketEncryption, and forwards everything
// else.
func denyingBucketEncryption(t *testing.T) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.URL.Query()["encryption"]; ok && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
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
	assert.ErrorContains(t, err, "the encryption of the objects it stored, which shows the key, can't be checked")
	assert.ErrorContains(t, err, "s3:ListBucket")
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
	// #2403 review round 3, nit 6: no flag gets past it, so it isn't a usage
	// error, as the pipeline's isn't.
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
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
