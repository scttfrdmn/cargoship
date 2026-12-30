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
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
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

// awsS3KeyARN3001 stands in for the key ARN of an account's AWS managed key
// aws/s3, as S3 reports it. The emulator reports the alias an object was
// stored under as it was given; S3 reports the key's ARN, which only KMS
// tells from a customer managed key's.
const awsS3KeyARN3001 = "arn:aws:kms:us-east-1:123456789012:key/0a5b3c1d-0000-4000-8000-00000000a053"

// realS3KeyIDs is c with a HEAD reporting the key ARN of aws/s3, as S3
// reports it, where the emulator reports the alias.
func realS3KeyIDs(c *s3.Client) *s3.Client {
	arn := middleware.InitializeMiddlewareFunc("realS3KeyIDs", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if h, ok := out.Result.(*s3.HeadObjectOutput); ok && err == nil && aws.ToString(h.SSEKMSKeyId) == "alias/aws/s3" {
			h.SSEKMSKeyId = aws.String(awsS3KeyARN3001)
		}
		return out, md, err
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(arn, middleware.After)
		})
	})
}

// listDenied is c with S3 refusing the listing of exactly prefix.
func listDenied(c *s3.Client, prefix string) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("listDenied", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Prefix) == prefix {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// noBucketEncryptionRead is c with S3 refusing GetBucketEncryption, as it
// refuses a role without s3:GetEncryptionConfiguration, as one minted before
// v0.57.0 is (#3064).
func noBucketEncryptionRead(c *s3.Client) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("noBucketEncryptionRead", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.GetBucketEncryptionInput); ok {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// sealedThenDropped stores a sealed version of src under key, then, a second
// later, a full version with drop_encryption under weaker, with its cache, as
// a deliberate move stores it (#1641). It returns the two uploads.
func sealedThenDropped(t *testing.T, e *uploadEmulator, p syncRunParams, key string, weaker syncEncryption) (sealed,
	dropped string) {
	t.Helper()
	ctx := context.Background()
	p.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond) // S3 times its objects to the second
	touchFile(t, p.sourcePath, "a.txt", "cargoship-test 3001 dropped "+t.Name()+"\n", time.Now().Add(-time.Hour))
	p.enc, p.dropEncryption = weaker, true
	second, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Contains(t, second.ParentWarning, "drop_encryption is set on this watch path")
	return first.Result.UploadID, second.Result.UploadID
}

// TestRunOneSync_ALostCacheCountsTheManifestsItCantRead: a dataset kept
// under a customer key with plaintext manifests that the writer can't read,
// as when its role no longer names that key. A HEAD of such a manifest
// shows a key ARN, which S3 reports for the AWS managed key too, so it is no
// evidence of a customer managed key, and the manifest names no watch path
// the writer can read. The cycle goes ahead, and says in its heartbeat how
// many it couldn't read (#3001 review, round 3). #3062: with no manifest it
// can read, the writer can see nothing of how its versions are stored, so a
// config that names the AWS managed key is refused, but for drop_encryption.
// With no key it goes ahead, and says that it couldn't check any version.
func TestRunOneSync_ALostCacheCountsTheManifestsItCantRead(t *testing.T) {
	for _, tc := range []struct {
		name, key string
	}{{name: "the AWS managed key", key: "alias/aws/s3"}, {name: "no key"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 p a\n", "b.txt": "cargoship-test 3001 p b\n"})
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
			p.enc = syncEncryption{kmsKeyID: e.newKey(t), kmsClient: noDirectDecrypt(e.kms)}
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)
			touchFile(t, src, "a.txt", "cargoship-test 3001 p a, v2\n", time.Now().Add(-time.Hour))

			run := lostCache(t, p)
			run.s3Client = realS3KeyIDs(noManifestGet(p.s3Client))
			run.enc = syncEncryption{kmsKeyID: tc.key, kmsClient: noDirectDecrypt(e.kms)}
			if tc.key != "" {
				_, err := runOneSync(ctx, run)
				require.Error(t, err, "#3062: it can see none of the versions stored there")
				assert.Contains(t, err.Error(), "it can see no version of the watch path there: S3 refused it the "+
					"plaintext manifest of 1 upload stored there (#3062)")
				run.dropEncryption = true
			}
			res, err := runOneSync(ctx, run)
			require.NoError(t, err, "a HEAD's key ARN shows no customer managed key")
			if tc.key != "" {
				assert.Contains(t, res.ParentWarning, "drop_encryption is set on this watch path, so this cycle started "+
					"a new dataset under alias/aws/s3, the AWS managed key, though it couldn't check the encryption of any "+
					"version of the watch path")
				assert.Contains(t, res.ParentWarning, "so this cycle starts a new dataset", "#1939's warning stays")
				return
			}
			assert.Contains(t, res.ParentWarning, "it couldn't check any version of the watch path stored under its prefix")
			assert.Contains(t, res.ParentWarning, "S3 refused this writer the plaintext manifest of 1 upload stored there")
			assert.Contains(t, res.ParentWarning, "It refuses only for what it can show, so it went ahead (#3001, #3062)")
			assert.Contains(t, res.ParentWarning, "so this cycle starts a new dataset", "#1939's warning stays")
		})
	}
}

// TestRunOneSync_ALostCacheAfterADeliberateDropIsNotRefused pins the #3001
// review, item 1, as S3 reports keys (round 3). The check took the newest
// encrypted manifest anywhere under the prefix, past newer versions already
// stored with the config's weaker setting, as a drop_encryption cycle stores
// them, and then the newest manifest by the key a HEAD showed, which S3
// reports as an ARN for aws/s3 too. So after a deliberate move, each later
// cycle with a lost cache was refused, until drop_encryption was put back
// for good. The watch path's newest version is read, and judged by the
// encryption it records.
func TestRunOneSync_ALostCacheAfterADeliberateDropIsNotRefused(t *testing.T) {
	for _, weaker := range []string{"alias/aws/s3", ""} {
		t.Run("to "+weaker, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r1 a\n", "b.txt": "cargoship-test 3001 r1 b\n"})
			p := fleetCycleParams(t, e, src, realS3KeyIDs(fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1"))))
			weak := syncEncryption{kmsKeyID: weaker, kmsClient: noDirectDecrypt(e.kms)}
			_, dropped := sealedThenDropped(t, e, lostCache(t, p), e.newKey(t), weak)

			// drop_encryption taken out again: a later lost cache builds on
			// nothing weaker than the watch path's newest version.
			touchFile(t, src, "b.txt", "cargoship-test 3001 r1 b, v2\n", time.Now().Add(-time.Hour))
			again := lostCache(t, p)
			again.enc = weak
			res, err := runOneSync(ctx, again)
			require.NoError(t, err, "upload %s, the watch path's newest version, is under the config's encryption", dropped)
			assert.Contains(t, res.ParentWarning, "so this cycle starts a new dataset", "#1939's warning stays")
			assert.NotContains(t, res.ParentWarning, "couldn't check", "it could read everything it needed")
		})
	}
}

// TestRunOneSync_ALostCacheOfAnotherWatchPathIsRefused pins the #3001
// review, round 3, item 3. Watch paths share their writer's prefix, so a
// version that one of them stored weaker on purpose, the newest there,
// cleared a cycle of another with a lost cache, whose encrypted dataset it
// then weakened. The writer can't tell which watch path's an encrypted
// manifest is, so one stored after every version of the watch path it can
// read refuses the cycle, as it does a new watch path's first one.
func TestRunOneSync_ALostCacheOfAnotherWatchPathIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(*s3.Client) *s3.Client
	}{
		{name: "S3 reports the alias", wrap: func(c *s3.Client) *s3.Client { return c }},
		{name: "S3 reports a key ARN", wrap: realS3KeyIDs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			key := e.newKey(t)
			role := tc.wrap(fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
			b := fleetCycleParams(t, e, writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 3001 r3 b\n"}), role)
			b.enc = syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
			bFirst, err := runOneSync(ctx, b)
			require.NoError(t, err)
			time.Sleep(1100 * time.Millisecond)
			a := fleetCycleParams(t, e, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r3 a\n"}), role)
			weak := syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
			aSealed, _ := sealedThenDropped(t, e, a, key, weak)
			touchFile(t, b.sourcePath, "b.txt", "cargoship-test 3001 r3 b, v2\n", time.Now().Add(-time.Hour))
			before := e.keys(t, b.prefix)

			for _, run := range []syncRunParams{lostCache(t, b),
				fleetCycleParams(t, e, writeSourceTree(t, map[string]string{"c.txt": "cargoship-test 3001 r3 c\n"}), role)} {
				run.enc = weak
				_, err := runOneSync(ctx, run)
				stored := newKeys(before, e.keys(t, b.prefix))
				require.Error(t, err, "%s: another watch path's version is no version of this one; the cycle stored:\n%s",
					run.sourcePath, strings.Join(storedSSE(t, e, stored), "\n"))
				assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
				assert.Contains(t, err.Error(), "encrypted manifest")
				assert.True(t, strings.Contains(err.Error(), "upload "+aSealed) ||
					strings.Contains(err.Error(), "upload "+bFirst.Result.UploadID), "it names an encrypted version: %v", err)
				assert.Contains(t, err.Error(), "drop_encryption: true", "it names the way past")
				assert.Empty(t, stored, "nothing is written")
			}
		})
	}
}

// TestRunOneSync_ALostCacheUnderTheBucketsDefaultKey pins the #3001 review,
// items 2 (round 2) and 2 (round 3). A config with no key stores its data
// under the bucket's default encryption. That clears a version of the watch
// path under a key only when the writer can show the default is a customer
// managed key, as an alias outside alias/aws/ is, or the key the version is
// under. A default set to a key ARN that isn't, as the key ARN of aws/s3 is,
// was taken as a customer managed key, and the cycle weakened the dataset.
func TestRunOneSync_ALostCacheUnderTheBucketsDefaultKey(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r2 a\n", "b.txt": "cargoship-test 3001 r2 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	// The watch path's newest version records the key, with a plaintext
	// manifest, stored after its sealed one, which the writer can't read.
	_, dropped := sealedThenDropped(t, e, lostCache(t, p), key, syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)})
	touchFile(t, src, "b.txt", "cargoship-test 3001 r2 b, v2\n", time.Now().Add(-time.Hour))
	bucketDefault := func(k string) {
		t.Helper()
		_, err := e.s3.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
			ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{Rules: []s3types.ServerSideEncryptionRule{{
				ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
					SSEAlgorithm: s3types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(k)}}}}})
		require.NoError(t, err)
	}
	noKey := func(c *s3.Client) syncRunParams { // a lost cache, each time
		run := lostCache(t, p)
		run.s3Client, run.enc = c, syncEncryption{kmsClient: noDirectDecrypt(e.kms)}
		return run
	}

	for _, tc := range []struct {
		name, bucketKey string
		client          *s3.Client
		says            string
	}{
		{name: "a default under the key ARN of aws/s3", bucketKey: awsS3KeyARN3001, client: p.s3Client,
			says: "which S3 reports as SSE-KMS under " + awsS3KeyARN3001 + ", and this writer can't show that that is a " +
				"customer managed key"},
		{name: "a default the writer may not read", bucketKey: key, client: noBucketEncryptionRead(p.s3Client),
			says: "doesn't grant s3:GetEncryptionConfiguration: give this writer the one 'cargoship ghostship " +
				"iam-policy' emits now"}, // #3064
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucketDefault(tc.bucketKey)
			before := e.keys(t, p.prefix)
			_, err := runOneSync(ctx, noKey(tc.client))
			stored := newKeys(before, e.keys(t, p.prefix))
			require.Error(t, err, "the cycle stored:\n%s", strings.Join(storedSSE(t, e, stored), "\n"))
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			assert.Contains(t, err.Error(), "upload "+dropped)
			assert.Contains(t, err.Error(), tc.says)
			assert.Empty(t, stored, "nothing is written")
		})
	}

	// A default under the key itself: the cycle's data lands under it.
	bucketDefault(key)
	before := e.keys(t, p.prefix)
	res, err := runOneSync(ctx, noKey(p.s3Client))
	require.NoError(t, err, "the bucket's default is the key the watch path's version is under")
	assert.Empty(t, res.PrevUploadID, "a new dataset, as #1939 says")
	for _, s := range storedSSE(t, e, newKeys(before, e.keys(t, p.prefix))) {
		assert.Contains(t, s, key, "stored under the bucket's default key")
	}
}

// TestRunOneSync_ALostCacheJudgesTheLayoutItMayList pins the #3001 review,
// round 3, item 4. A writer lists the uploads of its prefix in two layouts,
// and S3 refusing it the listing of one ended the check with nothing found,
// though the other showed an encrypted manifest. The layout it may list is
// judged, and the heartbeat names the one it may not.
func TestRunOneSync_ALostCacheJudgesTheLayoutItMayList(t *testing.T) {
	ctx := context.Background()
	legacy := manifest.UploadsPrefixes("writers/w1")[1]
	weak := func(e *uploadEmulator) syncEncryption {
		return syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
	}

	t.Run("an encrypted manifest in the other", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r4 a\n"})
		p := fleetCycleParams(t, e, src, listDenied(fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")), legacy))
		p.enc = syncEncryption{kmsKeyID: e.newKey(t), encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
		first, err := runOneSync(ctx, p)
		require.NoError(t, err)
		touchFile(t, src, "a.txt", "cargoship-test 3001 r4 a, v2\n", time.Now().Add(-time.Hour))
		before := e.keys(t, p.prefix)
		run := lostCache(t, p)
		run.enc = weak(e)
		_, err = runOneSync(ctx, run)
		stored := newKeys(before, e.keys(t, p.prefix))
		require.Error(t, err, "the cycle stored:\n%s", strings.Join(storedSSE(t, e, stored), "\n"))
		assert.Contains(t, err.Error(), "upload "+first.Result.UploadID+" stored an encrypted manifest")
		assert.Empty(t, stored, "nothing is written")
	})

	t.Run("nothing stronger in the other", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r4 b\n"})
		role := fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1"))
		p := fleetCycleParams(t, e, src, role)
		p.enc = weak(e)
		_, err := runOneSync(ctx, p)
		require.NoError(t, err)
		touchFile(t, src, "a.txt", "cargoship-test 3001 r4 b, v2\n", time.Now().Add(-time.Hour))
		run := lostCache(t, p)
		run.s3Client = listDenied(role, legacy)
		res, err := runOneSync(ctx, run)
		require.NoError(t, err, "the layout it may list shows the watch path's newest version")
		assert.Contains(t, res.ParentWarning, "S3 refused it the listing of s3://"+e.bucket+"/"+legacy)
	})

	// #3081 review, item 2: with nothing of the watch path in the layout it
	// may list, the one it may not may hold its versions, as the legacy
	// layout holds an upload made before v0.44.0. It went ahead.
	t.Run("a stronger version in the one it may not list", func(t *testing.T) {
		e := newUploadEmulator(t)
		key := e.newKey(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3081 r1 a\n"})
		role := fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1"))
		p := fleetCycleParams(t, e, src, role)
		p.enc = syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)}
		_, err := runOneSync(ctx, p)
		require.NoError(t, err)
		// The version moves to the legacy layout, as one made then is stored.
		current := manifest.UploadsPrefix("writers/w1")
		for _, k := range e.keys(t, p.prefix) {
			rest, ok := strings.CutPrefix(k, current)
			if !ok {
				continue
			}
			_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy + rest),
				CopySource: aws.String(e.bucket + "/" + k), ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
				SSEKMSKeyId: aws.String(key)})
			require.NoError(t, err)
			_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
			require.NoError(t, err)
		}
		touchFile(t, src, "a.txt", "cargoship-test 3081 r1 a, v2\n", time.Now().Add(-time.Hour))
		run := lostCache(t, p)
		run.s3Client = listDenied(role, legacy)
		run.enc = weak(e)
		before := e.keys(t, p.prefix)
		_, err = runOneSync(ctx, run)
		stored := newKeys(before, e.keys(t, p.prefix))
		require.Error(t, err, "the cycle stored:\n%s", strings.Join(storedSSE(t, e, stored), "\n"))
		assert.Contains(t, err.Error(), "S3 refused it the listing of s3://"+e.bucket+"/"+legacy+" (#3062)")
		assert.Contains(t, err.Error(), "Its role needs s3:ListBucket on its own prefix, which covers s3://"+e.bucket+"/"+legacy)
		assert.Empty(t, stored, "nothing is written")
	})
}

// TestRunOneSync_ALostCacheDoesNotJudgeByAManifestItDoesntTrust pins the
// #3001 review, round 4, item 3. The watch path's newest version is judged
// by the encryption its manifest records, and nothing authenticates a
// plaintext manifest: one stored after the watch path's encrypted one,
// recording the AWS managed key, cleared a cycle of a config with that key,
// which then weakened the dataset. A manifest stored outside KMS while it
// records a KMS key isn't one CargoShip stored (manifest.CheckWrittenManifest),
// so the cycle is refused, with drop_encryption the way past, as there. A
// manifest stored as CargoShip stores one can't be told from one it stored,
// which ghost-ship.md says.
func TestRunOneSync_ALostCacheDoesNotJudgeByAManifestItDoesntTrust(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r5 a\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: e.newKey(t), encryptManifest: true, kmsClient: noDirectDecrypt(e.kms)}
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond) // S3 times its objects to the second
	id, at := plantOutsideKMS(t, e, p.prefix, src, "alias/aws/s3")
	touchFile(t, src, "a.txt", "cargoship-test 3001 r5 a, v2\n", time.Now().Add(-time.Hour))
	before := e.keys(t, p.prefix)

	run := lostCache(t, p)
	run.enc = syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
	_, err = runOneSync(ctx, run)
	stored := newKeys(before, e.keys(t, p.prefix))
	require.Error(t, err, "a manifest stored outside KMS that records a KMS key clears nothing; the cycle stored:\n%s",
		strings.Join(storedSSE(t, e, stored), "\n"))
	t.Log(err)
	assert.True(t, errors.Is(err, manifest.ErrManifestDowngrade), "not trusted: %v", err)
	assert.Contains(t, err.Error(), "upload "+id+"'s plaintext manifest s3://"+e.bucket+"/"+at)
	assert.Contains(t, err.Error(), "drop_encryption: true", "it names the way past")
	sealedAt := path.Dir(at) + "/" + manifest.EncryptedManifestFileNameGZ
	restore := "`aws s3api delete-object --bucket " + e.bucket + " --key " + sealedAt +
		" --version-id DELETE_MARKER_VERSION_ID`"
	remove := "`aws s3api delete-object --bucket " + e.bucket + " --key " + at + " --version-id MANIFEST_VERSION_ID`"
	i, j := strings.Index(err.Error(), restore), strings.Index(err.Error(), remove)
	assert.True(t, i >= 0 && j > i, "round 6: what it replaced is put back before it is removed: %v", err)
	assert.NotContains(t, err.Error(), "aws s3 rm", "round 6: no removal without putting back")
	assert.NotContains(t, err.Error(), "store its objects again", "round 5, item 1: that makes the plant pass")
	assert.Empty(t, stored, "nothing is written")

	run.dropEncryption = true
	res, err := runOneSync(ctx, run)
	require.NoError(t, err, "drop_encryption says it is meant")
	assert.Contains(t, res.ParentWarning, "it doesn't trust the watch path's newest version there")
}

// plantOutsideKMS stores, as someone who may write to the bucket can, a
// plaintext manifest of a new upload under prefix, of watch path src,
// recording its data under KMS key key, with its encryption left out. It
// returns the upload and the manifest's key.
func plantOutsideKMS(t *testing.T, e *uploadEmulator, prefix, src, key string) (id, at string) {
	t.Helper()
	root, err := manifest.DirectoryRoot(src)
	require.NoError(t, err)
	id, err = manifest.NewUploadID(time.Now())
	require.NoError(t, err)
	planted := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, SourcePath: root.Resolved,
		Bucket: e.bucket, Prefix: prefix, CreatedAt: time.Now().UTC(),
		Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}}
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	at = manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(at),
		Body: strings.NewReader(string(body))})
	require.NoError(t, err)
	return id, at
}

// TestRunOneSync_ALostCacheIsNotRefusedForAnotherWatchPathsManifest pins the
// #3001 review, round 5, item 2. Every manifest read was checked before its
// watch path was, so one of watch path B stored outside KMS while it records
// a KMS key, as a copy, an old binary or a plant stores one, refused A's
// lost-cache cycles too, though A's config matches what A stores. Only the
// watch path's own is judged; B's is passed over, and named in the heartbeat.
func TestRunOneSync_ALostCacheIsNotRefusedForAnotherWatchPathsManifest(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	role := fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1"))
	a := fleetCycleParams(t, e, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3001 r6 a\n"}), role)
	weak := syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
	_, dropped := sealedThenDropped(t, e, lostCache(t, a), e.newKey(t), weak)
	time.Sleep(1100 * time.Millisecond)
	id, at := plantOutsideKMS(t, e, a.prefix, t.TempDir(), e.newKey(t))
	touchFile(t, a.sourcePath, "a.txt", "cargoship-test 3001 r6 a, v2\n", time.Now().Add(-time.Hour))

	run := lostCache(t, a)
	run.enc = weak
	res, err := runOneSync(ctx, run)
	require.NoError(t, err, "upload %s, the watch path's newest version, is under the config's key; upload %s is "+
		"another watch path's", dropped, id)
	t.Log(res.ParentWarning)
	assert.Contains(t, res.ParentWarning, "the plaintext manifest of 1 upload stored there, which names another watch "+
		"path, isn't stored the way CargoShip stores one, so this writer doesn't trust what it records: upload "+id+
		", s3://"+e.bucket+"/"+at)
	assert.Contains(t, res.ParentWarning, "so this cycle starts a new dataset", "#1939's warning stays")
}

// TestRunOneSync_AWriterThatSeesNothingIsRefusedTheAWSManagedKey pins
// #3062. A write-only writer that has lost its manifest cache checks how
// the versions under its prefix are encrypted before it starts a new
// dataset (#3001). One that can see none of them, as a role may that lists
// none of its prefix, or one made before v0.51.0 that lists it but reads none
// of its manifests, went ahead with a config that names the AWS managed key,
// and stored the new dataset under it, beside a dataset under a customer
// managed key. It is refused, but for drop_encryption.
func TestRunOneSync_AWriterThatSeesNothingIsRefusedTheAWSManagedKey(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, says string
		role       func(e *uploadEmulator) *s3.Client
	}{
		{name: "a role that may list none of its prefix", says: "Its role needs s3:ListBucket on its own prefix",
			role: writeOnlyS3},
		{name: "a role that may read none of its manifests", says: "a writer policy made before v0.51.0",
			role: func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3062 a\n", "b.txt": "cargoship-test 3062 b\n"})
			p := fleetCycleParams(t, e, src, tc.role(e))
			p.enc = syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)}
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)

			touchFile(t, src, "a.txt", "cargoship-test 3062 a, v2\n", time.Now().Add(-time.Hour))
			run := lostCache(t, p)
			run.enc = syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
			before := e.keys(t, p.prefix)
			_, err = runOneSync(ctx, run)
			stored := newKeys(before, e.keys(t, p.prefix))
			require.Error(t, err, "the cycle stored:\n%s", strings.Join(storedSSE(t, e, stored), "\n"))
			assert.Contains(t, err.Error(), "with alias/aws/s3, the AWS managed key")
			assert.Contains(t, err.Error(), "(#3062)")
			assert.Contains(t, err.Error(), tc.says)
			assert.Contains(t, err.Error(), "set drop_encryption: true on this watch path")
			assert.Empty(t, stored, "nothing is written")

			// drop_encryption is the way past it.
			run.dropEncryption = true
			res, err := runOneSync(ctx, run)
			require.NoError(t, err)
			assert.Empty(t, res.PrevUploadID, "a new dataset")
			assert.Contains(t, res.ParentWarning, "drop_encryption is set on this watch path, so this cycle started a "+
				"new dataset under alias/aws/s3")

			// With no key it goes ahead, and says why it couldn't check.
			touchFile(t, src, "a.txt", "cargoship-test 3062 a, v3\n", time.Now().Add(-time.Hour))
			run = lostCache(t, p)
			run.enc = syncEncryption{kmsClient: noDirectDecrypt(e.kms)}
			res, err = runOneSync(ctx, run)
			require.NoError(t, err)
			assert.Contains(t, res.ParentWarning, "it couldn't check any version of the watch path stored under its prefix")
			assert.Contains(t, res.ParentWarning, tc.says)
		})
	}
}

// TestRunOneSync_AnotherWatchPathsManifestDoesntClearABlindWriter pins the
// #3081 review, item 1. A writer that read no manifest of its prefix was
// taken as blind only when it read none at all, so a manifest of another
// watch path under the same prefix, genuine or planted, cleared a writer
// that could read none of the watch path's own, as when they are under a
// key its role doesn't name. A config that names the AWS managed key stored
// the new dataset beside them.
func TestRunOneSync_AnotherWatchPathsManifestDoesntClearABlindWriter(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	full := fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1"))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3081 r1 a\n"})
	p := fleetCycleParams(t, e, src, full)
	p.enc = syncEncryption{kmsKeyID: key, kmsClient: noDirectDecrypt(e.kms)}
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	other := fleetCycleParams(t, e, writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 3081 r1 b\n"}), full)
	b, err := runOneSync(ctx, other)
	require.NoError(t, err)

	// The writer may read the other watch path's manifests, and none of
	// this one's.
	readable := manifestObjectsOnly("writers/w1")
	touchFile(t, src, "a.txt", "cargoship-test 3081 r1 a, v2\n", time.Now().Add(-time.Hour))
	run := lostCache(t, p)
	run.s3Client = fleetRoleS3(e.s3, "writers/w1", func(k string) bool {
		return readable(k) && strings.Contains(k, "/"+b.Result.UploadID+"/")
	})
	run.enc = syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: noDirectDecrypt(e.kms)}
	before := e.keys(t, p.prefix)
	_, err = runOneSync(ctx, run)
	stored := newKeys(before, e.keys(t, p.prefix))
	require.Error(t, err, "the cycle stored:\n%s", strings.Join(storedSSE(t, e, stored), "\n"))
	assert.Contains(t, err.Error(), "S3 refused it the plaintext manifest of 1 upload stored there, and no manifest it "+
		"read is the watch path's (#3062)")
	assert.Empty(t, stored, "nothing is written")
}
