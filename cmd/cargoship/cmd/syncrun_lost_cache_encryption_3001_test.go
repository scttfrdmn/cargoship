package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prefix3001 is a writer's prefix as its role sees it: the keys it lists,
// newest last, unless sameTime stores them all in the same second, what a
// HEAD of each answers, and the bucket's default encryption.
type prefix3001 struct {
	keys        []string
	sameTime    bool
	sse         map[string]string // key -> KMS key it is under; "" for SSE-S3
	headErr     map[string]error
	listErr     error
	headed      []string
	defaultKey  string // the bucket default's KMS key; "" for SSE-S3
	defaultKMS  bool   // the bucket default is SSE-KMS, under defaultKey or, when that is "", the AWS managed key
	defaultErr  error
	defaultRead int
}

func (f *prefix3001) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := &s3.ListObjectsV2Output{}
	base := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	for i, k := range f.keys {
		if f.sameTime {
			i = 0
		}
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k),
				LastModified: aws.Time(base.Add(time.Duration(i) * time.Minute))})
		}
	}
	return out, nil
}

func (f *prefix3001) HeadObject(_ context.Context, in *s3.HeadObjectInput,
	_ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	f.headed = append(f.headed, k)
	if err := f.headErr[k]; err != nil {
		return nil, err
	}
	if key := f.sse[k]; key != "" {
		return &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)}, nil
	}
	return &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAes256}, nil
}

func (f *prefix3001) GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput,
	...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error) {
	f.defaultRead++
	if f.defaultErr != nil {
		return nil, f.defaultErr
	}
	d := &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256}
	if f.defaultKMS {
		d = &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms}
		if f.defaultKey != "" {
			d.KMSMasterKeyID = aws.String(f.defaultKey)
		}
	}
	return &s3.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
		Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: d}}}}, nil
}

func upload3001(id, name string) string {
	return manifest.UploadsPrefix("writers/w1") + id + "/" + name
}

var denied3001 = &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}

// TestStrongerStored pins what a writer's prefix shows of a version stored
// with stronger encryption than a cycle's (#3001): the newest version listed
// decides, past a manifest whose HEAD S3 refuses, and a config that names no
// key is judged by the bucket's default encryption.
func TestStrongerStored(t *testing.T) {
	const (
		customer = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		another  = "arn:aws:kms:us-east-1:111122223333:key/another"
		managed  = "alias/aws/s3"
	)
	sealed, plain := upload3001("u2", manifest.EncryptedManifestFileNameGZ), upload3001("u3", manifest.ManifestFileNameGZ)
	older, olderPlain := upload3001("u1", manifest.EncryptedManifestFileNameGZ), upload3001("u1", manifest.ManifestFileNameGZ)
	chunk := upload3001("u2", "shard-0/chunk-0.tar.zst")
	for _, tc := range []struct {
		name       string
		f          *prefix3001
		refused    []string
		key        string
		want       *strongerVersion
		unheaded   int
		wantErr    string
		defaultErr string // what the version records of the bucket's default it couldn't read
	}{
		{name: "nothing stored", f: &prefix3001{}},
		{name: "the newest an encrypted manifest, with its key", key: customer,
			f:    &prefix3001{keys: []string{older, chunk, sealed}, sse: map[string]string{sealed: customer}},
			want: &strongerVersion{uploadID: "u2", location: "s3://b/" + sealed, sealed: true, kmsKey: customer}},
		{name: "an encrypted manifest whose HEAD is refused", key: managed,
			f:    &prefix3001{keys: []string{sealed}, headErr: map[string]error{sealed: denied3001}},
			want: &strongerVersion{uploadID: "u2", location: "s3://b/" + sealed, sealed: true}},
		{name: "an encrypted manifest, then a plaintext one, with a customer key", key: another,
			f: &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: customer}}},
		{name: "an encrypted manifest, then a plaintext one under the AWS managed key", key: managed,
			f: &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: managed}}},
		{name: "an encrypted manifest, then a plaintext one under SSE-S3", f: &prefix3001{keys: []string{sealed, plain}}},
		{name: "an encrypted manifest, then a plaintext one under a key", key: managed,
			f:    &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: customer}},
			want: &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer}},
		{name: "an encrypted and a plaintext manifest stored in the same second", key: managed,
			f:    &prefix3001{keys: []string{plain, sealed}, sameTime: true, sse: map[string]string{plain: managed}},
			want: &strongerVersion{uploadID: "u2", location: "s3://b/" + sealed, sealed: true}},
		{name: "the listing refused", f: &prefix3001{listErr: denied3001}},
		{name: "the listing failed", f: &prefix3001{listErr: errors.New("throttled")},
			wantErr: "list s3://b/writers/w1/uploads/: throttled"},
		{name: "a refused plaintext manifest under a key", refused: []string{"u3"}, key: managed,
			f:    &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}},
			want: &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer, refused: true}},
		{name: "a plaintext manifest read, under a key", key: managed,
			f:    &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}},
			want: &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer}},
		{name: "a plaintext manifest, with a customer key", refused: []string{"u3"}, key: customer,
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: another}}},
		{name: "a plaintext manifest under the AWS managed key", refused: []string{"u3"}, key: managed,
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: managed}}},
		{name: "a plaintext manifest under SSE-S3", refused: []string{"u3"}, f: &prefix3001{keys: []string{plain}}},
		{name: "past a HEAD refused, to an older manifest under a key", refused: []string{"u1", "u3"}, key: managed,
			f: &prefix3001{keys: []string{olderPlain, plain}, sse: map[string]string{olderPlain: customer},
				headErr: map[string]error{plain: denied3001}},
			want:     &strongerVersion{uploadID: "u1", location: "s3://b/" + olderPlain, kmsKey: customer, refused: true, unheaded: 1},
			unheaded: 1},
		{name: "past a HEAD refused, to an older encrypted manifest", key: managed,
			f:        &prefix3001{keys: []string{older, plain}, headErr: map[string]error{plain: denied3001}},
			want:     &strongerVersion{uploadID: "u1", location: "s3://b/" + older, sealed: true, unheaded: 1},
			unheaded: 1},
		{name: "past a HEAD refused, to an older manifest under SSE-S3", key: managed,
			f: &prefix3001{keys: []string{olderPlain, plain}, headErr: map[string]error{plain: denied3001}}, unheaded: 1},
		{name: "every HEAD refused", key: managed,
			f: &prefix3001{keys: []string{olderPlain, plain}, headErr: map[string]error{olderPlain: denied3001,
				plain: &smithy.GenericAPIError{Code: "Forbidden"}}}, unheaded: 2},
		{name: "a plaintext manifest deleted since", refused: []string{"u3"}, key: managed,
			f: &prefix3001{keys: []string{plain}, headErr: map[string]error{plain: &types.NotFound{}}}},
		{name: "a plaintext manifest whose HEAD failed", refused: []string{"u3"}, key: managed,
			f:       &prefix3001{keys: []string{plain}, headErr: map[string]error{plain: errors.New("timeout")}},
			wantErr: "HEAD s3://b/" + plain + ": timeout"},
		{name: "no key, and a bucket default under the key", refused: []string{"u3"},
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}, defaultKMS: true, defaultKey: customer}},
		{name: "no key, and a bucket default under another customer key", refused: []string{"u3"},
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}, defaultKMS: true,
				defaultKey: "alias/backups"}},
		{name: "no key, and a bucket default under SSE-S3", refused: []string{"u3"},
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}},
			want: &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer, refused: true,
				bucketDefault: "SSE-S3"}},
		{name: "no key, and a bucket default under the AWS managed key", refused: []string{"u3"},
			f: &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}, defaultKMS: true},
			want: &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer, refused: true,
				bucketDefault: "SSE-KMS under the AWS managed key alias/aws/s3"}},
		{name: "no key, and a bucket default the writer may not read", refused: []string{"u3"},
			f:          &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}, defaultErr: denied3001},
			want:       &strongerVersion{uploadID: "u3", location: "s3://b/" + plain, kmsKey: customer, refused: true},
			defaultErr: "read the default encryption of bucket b, which takes s3:GetEncryptionConfiguration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, unheaded, err := strongerStored(context.Background(), tc.f, "b", "writers/w1", tc.refused, tc.key)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.unheaded, unheaded)
			if tc.defaultErr != "" {
				require.NotNil(t, got)
				require.Error(t, got.defaultErr)
				assert.Contains(t, got.defaultErr.Error(), tc.defaultErr)
				got.defaultErr = nil
			}
			assert.Equal(t, tc.want, got)
			if tc.key != "" {
				assert.Zero(t, tc.f.defaultRead, "a config with a key doesn't read the bucket's default")
			}
		})
	}
}

// TestRefuseNewDatasetDowngrade pins when a cycle that starts a new dataset
// is refused, and what it says (#3001).
func TestRefuseNewDatasetDowngrade(t *testing.T) {
	const customer = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	sealed := upload3001("u2", manifest.EncryptedManifestFileNameGZ)
	newDataset := previousManifestResolution{newDataset: "its manifest cache has no entry for this watch path"}
	params := func(key string, seals bool) syncRunParams {
		return syncRunParams{bucket: "b", prefix: "writers/w1", enc: syncEncryption{kmsKeyID: key, encryptManifest: seals}}
	}
	ctx := context.Background()

	t.Run("not a new dataset, or the config's encryption is no weaker", func(t *testing.T) {
		for _, tc := range []struct {
			p    syncRunParams
			prev previousManifestResolution
		}{
			{params("", false), previousManifestResolution{}},
			{params("", false), previousManifestResolution{newDataset: "x", manifest: &manifest.Manifest{}}},
			{params("", false), previousManifestResolution{newDataset: "x", identity: &manifest.Manifest{}}},
			{params(customer, true), newDataset},
			{params("arn:aws:kms:us-east-1:111122223333:key/another", true), newDataset},
		} {
			f := &prefix3001{keys: []string{sealed}}
			w, err := refuseNewDatasetDowngradeOn(ctx, f, tc.p, tc.prev)
			require.NoError(t, err)
			assert.Empty(t, w)
			assert.Empty(t, f.headed, "nothing is looked at")
		}
		w, err := refuseNewDatasetDowngrade(ctx, params("", false), newDataset)
		require.NoError(t, err, "no S3 client, nothing to look at")
		assert.Empty(t, w)
	})

	for _, tc := range []struct {
		name, key string
		seals     bool
		says      []string
		notSays   []string
	}{
		{name: "encrypt_manifest dropped", key: customer,
			says:    []string{"write a plaintext manifest", "Set encrypt_manifest: true in the signed config again (--encrypt-manifest in flag mode), to keep"},
			notSays: []string{"s3_config.kms_key_id", "default encryption", "AWS managed key"}},
		{name: "the key dropped", says: []string{"write a plaintext manifest", "the bucket's default encryption",
			"Set encrypt_manifest: true and s3_config.kms_key_id in the signed config again (--encrypt-manifest and " +
				"--kms-key-id in flag mode), with the customer managed key the versions stored before are under (S3 reports " +
				customer + ")"}},
		{name: "the AWS managed key", key: "alias/aws/s3", says: []string{"alias/aws/s3, the AWS managed key"}},
		{name: "the AWS managed key with encrypt_manifest", key: "alias/aws/s3", seals: true,
			says:    []string{"alias/aws/s3, the AWS managed key", "Set s3_config.kms_key_id in the signed config again"},
			notSays: []string{"plaintext manifest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &prefix3001{keys: []string{sealed}, sse: map[string]string{sealed: customer}}
			_, err := refuseNewDatasetDowngradeOn(ctx, f, params(tc.key, tc.seals), newDataset)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
			for _, s := range append(tc.says, "its manifest cache has no entry for this watch path",
				"Its listing shows that upload u2 stored an encrypted manifest, s3://b/"+sealed,
				"which S3 reports stored under KMS key "+customer+". That is the newest version its listing shows.",
				"publish the current one", "drop_encryption: true") {
				assert.Contains(t, err.Error(), s)
			}
			for _, s := range tc.notSays {
				assert.NotContains(t, err.Error(), s)
			}

			p := params(tc.key, tc.seals)
			p.dropEncryption = true
			w, err := refuseNewDatasetDowngradeOn(ctx, f, p, newDataset)
			require.NoError(t, err, "drop_encryption says it is meant")
			assert.Equal(t, "drop_encryption is set on this watch path, so this cycle started a new dataset with a full "+
				"version, with weaker encryption than upload u2, stored under the prefix with an encrypted manifest. The "+
				"versions stored there stay as they are, and the new dataset doesn't build on them (#3001)", w)
		})
	}

	t.Run("a plaintext manifest under a key", func(t *testing.T) {
		plain := upload3001("u3", manifest.ManifestFileNameGZ)
		f := &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}}
		prev := newDataset
		prev.refused = []string{"u3"}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, params("", false), prev)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "S3 refused this writer the manifest of upload u3, s3://b/"+plain+
			", and reports it stored under KMS key "+customer+", which is no AWS managed key")
		assert.Contains(t, err.Error(), "That is the newest version its listing shows. This cycle would store its "+
			"data under the bucket's default encryption, which S3 reports as SSE-S3. Set s3_config.kms_key_id")
		assert.NotContains(t, err.Error(), "plaintext manifest", "the versions' manifests were plaintext")
		assert.NotContains(t, err.Error(), "s3:GetEncryptionConfiguration", "the bucket's default was read")
		p := params("", false)
		p.dropEncryption = true
		w, err := refuseNewDatasetDowngradeOn(ctx, f, p, prev)
		require.NoError(t, err)
		assert.Contains(t, w, "stored under the prefix with its manifest under KMS key "+customer)

		f.defaultKMS, f.defaultKey = true, customer
		w, err = refuseNewDatasetDowngradeOn(ctx, f, params("", false), prev)
		require.NoError(t, err, "the cycle's data goes under the bucket's default, the same key")
		assert.Empty(t, w)

		f.defaultErr = denied3001
		_, err = refuseNewDatasetDowngradeOn(ctx, f, params("", false), prev)
		require.Error(t, err, "a writer that can't tell which key its data goes under doesn't guess")
		assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
		for _, s := range []string{"This cycle would store its data under the bucket's default encryption, " +
			"and this writer couldn't tell which key that is: it couldn't read the default encryption of bucket b, " +
			"which takes s3:GetEncryptionConfiguration", "Set s3_config.kms_key_id in the signed config again " +
			"(--kms-key-id in flag mode), with the customer managed key the versions stored before are under (S3 " +
			"reports " + customer + "), to keep the encryption. When the bucket's default encryption is under a " +
			"customer managed key, a writer whose role may read it (s3:GetEncryptionConfiguration on the bucket) " +
			"isn't refused for this.", "drop_encryption: true"} {
			assert.Contains(t, err.Error(), s)
		}
	})

	t.Run("a plaintext manifest read, under a key", func(t *testing.T) {
		plain := upload3001("u3", manifest.ManifestFileNameGZ)
		f := &prefix3001{keys: []string{plain}, sse: map[string]string{plain: customer}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, params("alias/aws/s3", false), newDataset)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "S3 reports the plaintext manifest of upload u3, s3://b/"+plain+
			", stored under KMS key "+customer+", which is no AWS managed key. That is the newest version its listing shows.")
		assert.NotContains(t, err.Error(), "bucket's default", "a config with a key")
	})

	t.Run("past manifests it may not HEAD", func(t *testing.T) {
		older, plain := upload3001("u1", manifest.ManifestFileNameGZ), upload3001("u3", manifest.ManifestFileNameGZ)
		f := &prefix3001{keys: []string{older, plain}, sse: map[string]string{older: customer},
			headErr: map[string]error{plain: denied3001}}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, params("alias/aws/s3", false), newDataset)
		require.Error(t, err, "the one it may HEAD shows the customer key")
		assert.Contains(t, err.Error(), "upload u1, s3://b/"+older)
		assert.Contains(t, err.Error(), "That is the newest version its listing shows but 1 newer manifest whose HEAD S3 "+
			"refused this writer, so it can't tell how that one is stored. This cycle would")

		// An encrypted manifest needs no HEAD to be judged, and the refusal
		// doesn't say the writer may HEAD it.
		sealedOlder := upload3001("u1", manifest.EncryptedManifestFileNameGZ)
		g := &prefix3001{keys: []string{sealedOlder, plain}, headErr: map[string]error{sealedOlder: denied3001,
			plain: denied3001}}
		_, err = refuseNewDatasetDowngradeOn(ctx, g, params("alias/aws/s3", false), newDataset)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Its listing shows that upload u1 stored an encrypted manifest, s3://b/"+
			sealedOlder+". That is the newest version its listing shows but 1 newer manifest whose HEAD S3 refused "+
			"this writer, so it can't tell how that one is stored. This cycle would")
		assert.NotContains(t, err.Error(), "may HEAD")

		f.headErr[older] = denied3001
		for _, drop := range []bool{false, true} {
			p := params("alias/aws/s3", false)
			p.dropEncryption = drop
			w, err := refuseNewDatasetDowngradeOn(ctx, f, p, newDataset)
			require.NoError(t, err, "it can't tell, and says so")
			assert.Equal(t, "S3 refused this writer the HEAD of 2 of the manifests stored under its prefix, "+
				"s3://b/writers/w1, the newest it looked at, so this cycle, which starts a new dataset, couldn't tell "+
				"whether they are stored with stronger encryption than its config names, and went ahead (#3001, #3062). "+
				"A role minted since v0.51.0 may HEAD them, and one minted before may not. One that a HEAD as a "+
				"principal that may shows under a customer managed key, when this cycle's version isn't under one, is a "+
				"version this cycle stored weaker encryption beside", w)
			assert.NotContains(t, w, "iam-policy", "#1939's warning names no command")
		}
	})

	t.Run("a newer version under the config's encryption", func(t *testing.T) {
		plain := upload3001("u3", manifest.ManifestFileNameGZ)
		for _, tc := range []struct {
			key, under string
		}{{"alias/aws/s3", "alias/aws/s3"}, {"", ""}, {customer, customer}} {
			f := &prefix3001{keys: []string{sealed, plain}, sse: map[string]string{plain: tc.under}}
			w, err := refuseNewDatasetDowngradeOn(ctx, f, params(tc.key, false), newDataset)
			require.NoError(t, err, "a deliberate move, stored before, is what is stored now: %q", tc.key)
			assert.Empty(t, w)
		}
	})

	t.Run("a check that fails refuses the cycle, but for drop_encryption", func(t *testing.T) {
		f := &prefix3001{listErr: errors.New("throttled")}
		_, err := refuseNewDatasetDowngradeOn(ctx, f, params("", false), newDataset)
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrUsage), "not a config problem: %v", err)
		assert.Contains(t, err.Error(), "refusing to start a new dataset of the watch path under s3://b/writers/w1")
		assert.Contains(t, err.Error(), "throttled")
		assert.Contains(t, err.Error(), "The next cycle checks again")
		p := params("", false)
		p.dropEncryption = true
		w, err := refuseNewDatasetDowngradeOn(ctx, f, p, newDataset)
		require.NoError(t, err)
		assert.Empty(t, w)
	})

	t.Run("nothing stronger is stored", func(t *testing.T) {
		w, err := refuseNewDatasetDowngradeOn(ctx, &prefix3001{}, params("alias/aws/s3", false), newDataset)
		require.NoError(t, err)
		assert.Empty(t, w)
	})
}

// TestRefusedUploads: the uploads a read of the manifests says it couldn't
// read, through any wrapping.
func TestRefusedUploads(t *testing.T) {
	err := fmt.Errorf("failed to list manifests: %w", &manifest.UnreadableManifestsError{Bucket: "b",
		Manifests: []manifest.UnreadableManifest{{UploadID: "u1", Err: denied3001}, {UploadID: "u2", Err: denied3001}}})
	assert.Equal(t, []string{"u1", "u2"}, refusedUploads(err))
	assert.Nil(t, refusedUploads(denied3001))
	assert.Nil(t, refusedUploads(nil))
	assert.Equal(t, "", capitalize(""))
}
