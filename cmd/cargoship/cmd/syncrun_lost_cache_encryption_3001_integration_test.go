//go:build integration

package cmd

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// storedSSE is how S3 reports each of keys stored, as head-object shows it:
// "KEY: ALGORITHM KMS-KEY-ID", for a failure message that says what a cycle
// stored.
func storedSSE(t *testing.T, e *uploadEmulator, keys []string) []string {
	t.Helper()
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		out = append(out, k+": "+string(head.ServerSideEncryption)+" "+aws.ToString(head.SSEKMSKeyId))
	}
	return out
}

// newKeys is what after holds that before doesn't.
func newKeys(before, after []string) []string {
	var out []string
	for _, k := range after {
		if !slices.Contains(before, k) {
			out = append(out, k)
		}
	}
	return out
}

// lostCache is p with a manifest cache of its own that holds nothing, as
// after the agent's state volume is replaced.
func lostCache(t *testing.T, p syncRunParams) syncRunParams {
	t.Helper()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p.manifestCache = store
	return p
}

// assertStoredUnder checks that each object of the version a cycle stored,
// among stored, is under KMS key key, as S3 reports it, and that its manifest
// is the encrypted one when sealed is set.
func assertStoredUnder(t *testing.T, e *uploadEmulator, stored []string, key string, sealed bool) {
	t.Helper()
	require.NotEmpty(t, stored, "the cycle stores a version")
	var manifests []string
	for _, k := range stored {
		head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		if strings.Contains(k, "/uploads/") {
			assert.Equal(t, "aws:kms", string(head.ServerSideEncryption), "%s is stored with SSE-KMS", k)
			assert.Equal(t, key, aws.ToString(head.SSEKMSKeyId), "%s is stored under the config's key", k)
		}
		if isFinalManifestName(path.Base(k)) {
			manifests = append(manifests, path.Base(k))
		}
	}
	want := manifest.ManifestFileNameGZ
	if sealed {
		want = manifest.EncryptedManifestFileNameGZ
	}
	assert.Equal(t, []string{want}, manifests, "the version's manifest")
}

// TestRunOneSync_ALostCacheDoesNotWeakenTheEncryption pins #3001. A
// write-only writer can't open its encrypted manifests, so it diffs against
// its manifest cache. With the cache lost, as on a fresh state volume, the
// cycle started a new dataset, and refuseFleetEncryptionDowngrade had no
// version to compare the config with. The state volume held the config
// baseline too, so a pulled config that moved the key to alias/aws/s3, or
// dropped the key or encrypt_manifest (an older signed config replayed), was
// adopted, and the cycle stored the next version of a dataset kept under a
// customer key, with an encrypted manifest, under the weaker encryption, with
// a plaintext manifest. The writer's listing of its own prefix shows its
// encrypted manifests, so the cycle is refused now, as with its cache, and
// writes nothing. drop_encryption is the way past, as there.
func TestRunOneSync_ALostCacheDoesNotWeakenTheEncryption(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 a\n", "b.txt": "cargoship-test 3001 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	before := e.keys(t, p.prefix)
	assertStoredUnder(t, e, before, key, true)
	touchFile(t, src, "a.txt", "cargoship-test 3001 a, v2\n", time.Now().Add(-time.Hour))

	for _, tc := range []struct {
		name string
		enc  syncEncryption
		says string
	}{
		{name: "the key moved to the AWS managed key", enc: syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)},
			says: "alias/aws/s3, the AWS managed key"},
		{name: "the key dropped", enc: syncEncryption{kmsClient: noDirectDecrypt(e.kms)}, says: "the bucket's default encryption"},
		{name: "encrypt_manifest dropped", enc: syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)},
			says: "a plaintext manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := lostCache(t, p)
			run.enc = tc.enc
			_, err := runOneSync(ctx, run)
			stored := newKeys(before, e.keys(t, p.prefix))
			require.Error(t, err, "a lost cache must not weaken the dataset's encryption; the cycle stored:\n%s",
				strings.Join(storedSSE(t, e, stored), "\n"))
			t.Log(err)
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			assert.Contains(t, err.Error(), "its manifest cache has no entry for this watch path", "it says why it can't tell")
			assert.Contains(t, err.Error(), "upload "+first.Result.UploadID, "it names the version it found")
			assert.Contains(t, err.Error(), "encrypted manifest")
			assert.Contains(t, err.Error(), key, "it names the key S3 reports the version under")
			assert.Contains(t, err.Error(), tc.says)
			assert.Contains(t, err.Error(), "drop_encryption: true", "it names the way past")
			assert.Empty(t, stored, "nothing is written")
		})
	}

	// The config's own encryption, or another customer key with
	// encrypt_manifest (a rotation), is no weakening: the cycle starts the
	// new dataset #1939 names, under that key.
	other := e.newKey(t)
	for _, k := range []string{key, other} {
		run := lostCache(t, p)
		run.enc = syncEncryption{kmsKeyID: k, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
		was := e.keys(t, p.prefix)
		res, err := runOneSync(ctx, run)
		require.NoError(t, err)
		assert.Empty(t, res.PrevUploadID, "a new dataset, as #1939 says")
		assert.Contains(t, res.ParentWarning, "so this cycle starts a new dataset")
		assertStoredUnder(t, e, newKeys(was, e.keys(t, p.prefix)), k, true)
	}

	// A writer with its cache builds on its version, under the config's key.
	was := e.keys(t, p.prefix)
	touchFile(t, src, "b.txt", "cargoship-test 3001 b, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceCache, res.DeltaSource)
	assert.Equal(t, first.Result.UploadID, res.PrevUploadID)
	assertStoredUnder(t, e, newKeys(was, e.keys(t, p.prefix)), key, true)

	// drop_encryption says the weaker encryption is meant: a new dataset
	// under the config's, and the heartbeat says so.
	run := lostCache(t, p)
	run.enc, run.dropEncryption = syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}, true
	was = e.keys(t, p.prefix)
	dropped, err := runOneSync(ctx, run)
	require.NoError(t, err)
	assert.Empty(t, dropped.PrevUploadID, "a new dataset")
	assert.Contains(t, dropped.ParentWarning, "drop_encryption is set on this watch path")
	assert.Contains(t, dropped.ParentWarning, "so this cycle starts a new dataset", "#1939's warning stays")
	stored := newKeys(was, e.keys(t, p.prefix))
	require.NotEmpty(t, stored)
	for _, k := range stored {
		assert.NotEqual(t, manifest.EncryptedManifestFileNameGZ, path.Base(k), "the config's encryption: no sealed manifest")
	}
}

// TestRunOneSync_AFreshWriterStoresUnderTheConfigsKey: a writer with nothing
// stored under its prefix has nothing to weaken, so its first cycle stores
// under whatever key the config names, the AWS managed key included (#3001).
func TestRunOneSync_AFreshWriterStoresUnderTheConfigsKey(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sealed, managed bool
	}{
		{name: "a customer key with encrypt_manifest", sealed: true},
		{name: "a customer key"},
		{name: "the AWS managed key", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := "alias/aws/s3"
			if !tc.managed {
				key = e.newKey(t)
			}
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 fresh a\n"})
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
			p.enc = syncEncryption{kmsKeyID: key, encryptManifest: tc.sealed, kmsClient: noDirectDecrypt(e.kms)}
			res, err := runOneSync(context.Background(), p)
			require.NoError(t, err)
			assert.Empty(t, res.ParentWarning, "nothing is stored under the prefix, so there is nothing to fork")
			stored := e.keys(t, p.prefix)
			if tc.managed {
				for _, s := range storedSSE(t, e, stored) {
					assert.Contains(t, s, "aws:kms", "stored under the AWS managed key")
				}
				return
			}
			assertStoredUnder(t, e, stored, key, tc.sealed)
		})
	}
}

// noManifestGet is c with every GetObject refused, as S3 refuses a writer
// the GET of an object under a KMS key its role may not use through S3,
// while the HEAD, which uses no key, goes through.
func noManifestGet(c *s3.Client) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("noManifestGet", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.GetObjectInput); ok {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform kms:Decrypt"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_ALostCacheSeesAPlaintextManifestUnderAKey: a dataset kept
// under a customer key with plaintext manifests that the writer can't read,
// as when its role no longer names that key, is shown by a HEAD of a
// manifest, which uses no key. A lost cache doesn't store the next version
// under the AWS managed key, or with no key (#3001).
func TestRunOneSync_ALostCacheSeesAPlaintextManifestUnderAKey(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 p a\n", "b.txt": "cargoship-test 3001 p b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	before := e.keys(t, p.prefix)
	assertStoredUnder(t, e, before, key, false)
	touchFile(t, src, "a.txt", "cargoship-test 3001 p a, v2\n", time.Now().Add(-time.Hour))

	for _, tc := range []struct {
		name string
		enc  syncEncryption
		says string
	}{
		{name: "the AWS managed key", enc: syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)},
			says: "alias/aws/s3, the AWS managed key"},
		{name: "no key", enc: syncEncryption{kmsClient: noDirectDecrypt(e.kms)}, says: "the bucket's default encryption"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := lostCache(t, p)
			run.s3Client = noManifestGet(p.s3Client)
			run.enc = tc.enc
			_, err := runOneSync(ctx, run)
			stored := newKeys(before, e.keys(t, p.prefix))
			require.Error(t, err, "a lost cache must not weaken the dataset's encryption; the cycle stored:\n%s",
				strings.Join(storedSSE(t, e, stored), "\n"))
			t.Log(err)
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			assert.Contains(t, err.Error(), "upload "+first.Result.UploadID)
			assert.Contains(t, err.Error(), key, "it names the key S3 reports the manifest under")
			assert.Contains(t, err.Error(), tc.says)
			assert.Contains(t, err.Error(), "drop_encryption: true")
			assert.Empty(t, stored, "nothing is written")
		})
	}
}
