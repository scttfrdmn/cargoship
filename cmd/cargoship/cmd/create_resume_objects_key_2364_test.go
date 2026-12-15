package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storedKeyS3 is a storedKeyAPI that lists objects, oldest first, each
// under the encryption heads gives it, in a bucket whose default encryption
// is def (nil for SSE-S3).
type storedKeyS3 struct {
	// objects are listed in key order, and S3 dates each a second after the
	// one before it here.
	objects             []string
	heads               map[string]*s3.HeadObjectOutput
	headErrs            map[string]error
	def                 *types.ServerSideEncryptionByDefault
	listErr, defaultErr error
	headErr             error
	headed              []string
	listed              int
}

func (f *storedKeyS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out := &s3.ListObjectsV2Output{}
	for i, k := range f.objects {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k),
				LastModified: aws.Time(start.Add(time.Duration(i) * time.Second))})
		}
	}
	slices.SortFunc(out.Contents, func(a, b types.Object) int { // as S3 lists them
		return strings.Compare(aws.ToString(a.Key), aws.ToString(b.Key))
	})
	return out, nil
}

func (f *storedKeyS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	f.headed = append(f.headed, k)
	if f.headErr != nil {
		return nil, f.headErr
	}
	if err := f.headErrs[k]; err != nil {
		return nil, err
	}
	if h, ok := f.heads[k]; ok {
		return h, nil
	}
	return &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAes256}, nil
}

func (f *storedKeyS3) GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput, ...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error) {
	if f.defaultErr != nil {
		return nil, f.defaultErr
	}
	def := f.def
	if def == nil {
		def = &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256}
	}
	return &s3.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
		Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: def}}}}, nil
}

// aliasKMS resolves aliases: describe through DescribeKey, and generate
// through GenerateDataKey, to their keys' ARNs.
type aliasKMS struct {
	describe, generate map[string]string
}

func (a aliasKMS) DescribeKey(_ context.Context, in *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput, error) {
	arn, ok := a.describe[aws.ToString(in.KeyId)]
	if !ok {
		return nil, errors.New("AccessDeniedException: not authorized to perform kms:DescribeKey")
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &kmstypes.KeyMetadata{Arn: aws.String(arn)}}, nil
}

func (a aliasKMS) GenerateDataKey(_ context.Context, in *kms.GenerateDataKeyInput, _ ...func(*kms.Options)) (*kms.GenerateDataKeyOutput, error) {
	arn, ok := a.generate[aws.ToString(in.KeyId)]
	if !ok {
		return nil, errors.New("AccessDeniedException: not authorized to perform kms:GenerateDataKey")
	}
	return &kms.GenerateDataKeyOutput{KeyId: aws.String(arn), Plaintext: make([]byte, 32)}, nil
}

func (a aliasKMS) Decrypt(context.Context, *kms.DecryptInput, ...func(*kms.Options)) (*kms.DecryptOutput, error) {
	return nil, errors.New("not used")
}

// TestRefuseKeyOnlyTheObjectsShow pins the #2403 review's round-2 item 1:
// with nothing on this host recording an upload's key, create upload
// --resume reads the objects the upload stored, and refuses to store the
// rest without the KMS key they are under. Round 3: a bucket default or an
// alias that can't be read leaves them unchecked (exit 1, which --kms-key-id
// gets past), not under another key (exit 2, item 1); a partial that records
// a key is judged too (nit 2); up to 8 objects are read, the oldest first,
// and one that can't be read doesn't stop the others being read (nits 3, 4);
// and an alias that can't be resolved is said so (nit 5).
func TestRefuseKeyOnlyTheObjectsShow(t *testing.T) {
	const (
		id    = "20261215-00000000000000aa"
		arn   = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		keyID = "1234abcd-12ab-34cd-56ef-1234567890ab"
		other = "arn:aws:kms:us-west-2:111122223333:key/0000abcd-12ab-34cd-56ef-1234567890ab"
		s3Key = "arn:aws:kms:us-west-2:111122223333:key/5555abcd-12ab-34cd-56ef-1234567890ab"
	)
	base := manifest.UploadKey("p", id, "")
	chunk := base + "shard-0/chunk-0000.tar.zst"
	direct := base + "files/a.txt"
	partial := base + manifest.PartialManifestFileNameGZ
	planted := base + "shard-0/!"
	under := func(alg types.ServerSideEncryption, key string) *s3.HeadObjectOutput {
		return &s3.HeadObjectOutput{ServerSideEncryption: alg, SSEKMSKeyId: aws.String(key)}
	}
	underK := map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}
	kmsDefault := func(key string) *types.ServerSideEncryptionByDefault {
		d := &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms}
		if key != "" {
			d.KMSMasterKeyID = aws.String(key)
		}
		return d
	}
	aliases := aliasKMS{describe: map[string]string{"alias/data": arn, "alias/elsewhere": other, "alias/aws/s3": s3Key}}
	// generating aliases resolves aliases only by GenerateDataKey, as a role
	// that may store under a key but not describe it does; the AWS managed key
	// takes no direct use.
	generating := aliasKMS{generate: map[string]string{"alias/data": arn}}
	notFound := &smithy.GenericAPIError{Code: "ServerSideEncryptionConfigurationNotFoundError",
		Message: "The server side encryption configuration was not found"}
	sseC := &smithy.GenericAPIError{Code: "BadRequest", Message: "Bad Request"}

	for _, tc := range []struct {
		name    string
		s3      *storedKeyS3
		keys    keyResolverAPI
		partial bool
		// partialKey is the key the partial manifest records.
		partialKey string
		runKey     string
		// keySet is set when --kms-key-id was passed.
		keySet bool
		// warned is what the warning says, when there is one.
		warned string
		// refused is what the refusal says, nil when there is none; usage
		// is set when it is a usage error; unsaid is what it doesn't say.
		refused []string
		usage   bool
		unsaid  []string
		headed  []string
	}{
		{name: "nothing stored", s3: &storedKeyS3{objects: []string{partial}}},
		{name: "stored outside KMS", s3: &storedKeyS3{objects: []string{partial, chunk}}, headed: []string{chunk}},
		{name: "stored under the run's key", s3: &storedKeyS3{objects: []string{chunk}, heads: underK}, runKey: arn},
		{name: "the run's key ID names the key ARN", s3: &storedKeyS3{objects: []string{chunk}, heads: underK}, runKey: keyID},
		{name: "the run's alias points at it", s3: &storedKeyS3{objects: []string{chunk}, heads: underK},
			keys: aliases, runKey: "alias/data"},
		{name: "the run's alias points at it, resolved by GenerateDataKey", s3: &storedKeyS3{objects: []string{chunk},
			heads: underK}, keys: generating, runKey: "alias/data"},
		{name: "the run's alias points elsewhere", s3: &storedKeyS3{objects: []string{chunk}, heads: underK},
			keys: aliases, runKey: "alias/elsewhere", usage: true,
			refused: []string{arn, "under KMS key alias/elsewhere", "has no partial manifest", "--kms-key-id " + arn}},
		// Round 3, nit 5: not "would store under alias/gone", which may be
		// the same key.
		{name: "the run's alias can't be resolved", s3: &storedKeyS3{objects: []string{chunk}, heads: underK},
			keys: aliases, runKey: "alias/gone",
			refused: []string{"can't be checked", "resolve KMS key alias/gone, which takes kms:DescribeKey"},
			unsaid:  []string{"would store the rest of it under KMS key alias/gone"}},
		{name: "another key", s3: &storedKeyS3{objects: []string{chunk}, heads: underK},
			runKey: other, usage: true, refused: []string{arn, "under KMS key " + other}},
		{name: "a direct object under DSSE, and no key", s3: &storedKeyS3{objects: []string{direct},
			heads: map[string]*s3.HeadObjectOutput{direct: under(types.ServerSideEncryptionAwsKmsDsse, arn)}},
			usage: true, refused: []string{"s3://b/" + direct, arn, "with no KMS key, under the bucket's default encryption, SSE-S3"},
			headed: []string{direct}},
		{name: "no key, a partial that records none", s3: &storedKeyS3{objects: []string{partial, chunk}, heads: underK},
			partial: true, usage: true, refused: []string{"its partial manifest records no key", "cargoship resume " + id}},
		// Round 3, nit 2: a partial that records a key is judged too.
		{name: "a partial that records another key", s3: &storedKeyS3{objects: []string{partial, chunk}, heads: underK},
			partial: true, partialKey: other, runKey: other, usage: true,
			refused: []string{arn, "its partial manifest", "records KMS key " + other, "under KMS key " + other}},
		{name: "no key, a bucket default of the key", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(keyID),
			heads: underK}},
		{name: "no key, a bucket default of an alias of the key", s3: &storedKeyS3{objects: []string{chunk},
			def: kmsDefault("alias/data"), heads: underK}, keys: aliases},
		{name: "no key, a bucket default of the AWS managed key", s3: &storedKeyS3{objects: []string{chunk},
			def: kmsDefault(""), heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, s3Key)}},
			keys: aliases},
		// Round 3, item 1: the AWS managed key resolves only through
		// DescribeKey, which a minimal role lacks.
		{name: "no key, a bucket default of the AWS managed key, which can't be resolved", s3: &storedKeyS3{
			objects: []string{chunk}, def: kmsDefault(""),
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, s3Key)}},
			keys: generating, refused: []string{"can't be checked", "resolve KMS key alias/aws/s3, which takes kms:DescribeKey",
				`--kms-key-id "" if it was started without one`}},
		{name: `no key, a bucket default of the AWS managed key, which can't be resolved, --kms-key-id ""`,
			s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(""),
				heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, s3Key)}},
			keys: generating, keySet: true, warned: "the rest is stored as --kms-key-id says"},
		{name: "no key, a bucket default of another key", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(other),
			heads: underK}, usage: true, refused: []string{"SSE-KMS under " + other}},
		{name: `no key, a bucket default of another key, --kms-key-id ""`, s3: &storedKeyS3{objects: []string{chunk},
			def: kmsDefault(other), heads: underK}, keySet: true, usage: true, refused: []string{"SSE-KMS under " + other}},
		// Round 3, item 1: was "another key", exit 2, with no way past.
		{name: "no key, a bucket default that can't be read", s3: &storedKeyS3{objects: []string{chunk},
			defaultErr: errors.New("AccessDenied"), heads: underK},
			refused: []string{"can't be checked", "s3:GetEncryptionConfiguration", "AccessDenied"}},
		{name: `no key, a bucket default that can't be read, --kms-key-id ""`, s3: &storedKeyS3{objects: []string{chunk},
			defaultErr: errors.New("AccessDenied"), heads: underK}, keySet: true,
			warned: "s3:GetEncryptionConfiguration"},
		// Round 3, item 1: a store with no default encryption says so.
		{name: "no key, a store with no default encryption", s3: &storedKeyS3{objects: []string{chunk},
			defaultErr: notFound, heads: underK}, usage: true,
			refused: []string{"with no KMS key, under the bucket's default encryption, none"}},
		{name: "S3 reports no key ID", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(""),
			heads: map[string]*s3.HeadObjectOutput{chunk: {ServerSideEncryption: types.ServerSideEncryptionAwsKms}}}},
		{name: "a listing that fails", s3: &storedKeyS3{listErr: errors.New("AccessDenied")},
			refused: []string{"can't be checked", "list s3://b/" + base, "AccessDenied", "cargoship resume " + id,
				`--kms-key-id naming the key it was started with, or --kms-key-id "" if it was started without one`}},
		{name: "a HEAD that fails, with a partial", s3: &storedKeyS3{objects: []string{chunk}, headErr: errors.New("Forbidden")},
			partial: true, refused: []string{"can't be checked", "s3://b/" + chunk, "Forbidden",
				`--kms-key-id "", as its partial manifest records no key`}},
		{name: "a HEAD that fails, with a partial that records a key", s3: &storedKeyS3{objects: []string{chunk},
			headErr: errors.New("Forbidden")}, partial: true, partialKey: arn, runKey: arn,
			refused: []string{"can't be checked", "--kms-key-id " + arn + ", the key its partial manifest records"}},
		// --kms-key-id says how the rest is stored when the objects can't.
		{name: "a listing that fails, --kms-key-id passed", s3: &storedKeyS3{listErr: errors.New("AccessDenied")},
			keySet: true, warned: "couldn't be checked (list s3://b/" + base},
		{name: `a HEAD that fails, --kms-key-id ""`, s3: &storedKeyS3{objects: []string{chunk}, headErr: errors.New("Forbidden")},
			keySet: true, warned: "the rest is stored as --kms-key-id says"},
		// but not when they show a key it doesn't name.
		{name: `--kms-key-id "" over a key the objects show`, s3: &storedKeyS3{objects: []string{chunk}, heads: underK},
			keySet: true, usage: true, refused: []string{arn}},
		// Round 3, nits 3 and 4: an object stored since, outside KMS, where
		// it sorts first, or under SSE-C, whose HEAD S3 refuses, doesn't
		// stand in for the upload's own.
		{name: "a newer object outside KMS that sorts first", s3: &storedKeyS3{objects: []string{chunk, planted},
			heads: underK}, usage: true, refused: []string{arn}, headed: []string{chunk, planted}},
		{name: "a newer object whose HEAD S3 refuses, as one under SSE-C", s3: &storedKeyS3{objects: []string{chunk, planted},
			heads: underK, headErrs: map[string]error{planted: sseC}}, keySet: true, usage: true, refused: []string{arn},
			headed: []string{chunk, planted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &createResumeFound{id: id}
			if tc.partial {
				f.partial = &manifest.Manifest{UploadID: id}
				if tc.partialKey != "" {
					f.partial.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: tc.partialKey}
				}
			}
			var warn strings.Builder
			err := f.refuseKeyOnlyTheObjectsShow(context.Background(), tc.s3, tc.keys, "b", "p", tc.runKey, tc.keySet, &warn)
			if tc.warned != "" {
				assert.Contains(t, warn.String(), tc.warned)
			} else {
				assert.Empty(t, warn.String())
			}
			if tc.refused == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				for _, s := range tc.refused {
					assert.ErrorContains(t, err, s)
				}
				for _, s := range tc.unsaid {
					assert.NotContains(t, err.Error(), s)
				}
				assert.Equal(t, tc.usage, errors.Is(err, ErrUsage), "%v", err)
				if tc.partial {
					assert.NotContains(t, err.Error(), "--kms-key-id naming", "a partial that records the key takes it")
				}
			}
			if tc.headed != nil {
				assert.Equal(t, tc.headed, tc.s3.headed, "the data objects are read, oldest first, not a manifest")
			}
		})
	}
}

// TestRefuseKeyOnlyTheObjectsShow_ReadsTheOldestObjects pins the #2403
// review's round-3 nit 3: up to 8 of the objects an upload stored are read,
// the oldest first, its chunks before its direct objects, and at least 4 of
// each where it stored as many, so objects stored since, as a plant is,
// can't stand in for the upload's own, and the newest of many aren't read.
func TestRefuseKeyOnlyTheObjectsShow_ReadsTheOldestObjects(t *testing.T) {
	const id = "20261215-00000000000000bb"
	base := manifest.UploadKey("p", id, "")
	var chunks, files []string
	for i := range 12 {
		chunks = append(chunks, fmt.Sprintf("%sshard-%d/chunk-%04d.tar.zst", base, i%3, i))
		files = append(files, fmt.Sprintf("%sfiles/f%02d.txt", base, i))
	}

	t.Run("of many chunks, the 8 oldest", func(t *testing.T) {
		s := &storedKeyS3{objects: chunks}
		f := &createResumeFound{id: id}
		require.NoError(t, f.refuseKeyOnlyTheObjectsShow(context.Background(), s, nil, "b", "p", "", false, &strings.Builder{}))
		assert.Equal(t, chunks[:8], s.headed)
	})
	t.Run("the chunks, then the oldest direct objects", func(t *testing.T) {
		objects := append(append([]string{}, files...), chunks[:3]...) // the chunks are the newest
		s := &storedKeyS3{objects: objects}
		f := &createResumeFound{id: id}
		require.NoError(t, f.refuseKeyOnlyTheObjectsShow(context.Background(), s, nil, "b", "p", "", false, &strings.Builder{}))
		assert.Equal(t, append(append([]string{}, chunks[:3]...), files[:5]...), s.headed)
	})
	t.Run("of many of each, half of each", func(t *testing.T) {
		s := &storedKeyS3{objects: append(append([]string{}, chunks...), files...)}
		f := &createResumeFound{id: id}
		require.NoError(t, f.refuseKeyOnlyTheObjectsShow(context.Background(), s, nil, "b", "p", "", false, &strings.Builder{}))
		assert.Equal(t, append(append([]string{}, chunks[:4]...), files[:4]...), s.headed)
	})
	t.Run("a direct upload's files, whatever chunks are stored since", func(t *testing.T) {
		key := "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		heads := map[string]*s3.HeadObjectOutput{}
		for _, k := range files[:3] {
			heads[k] = &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)}
		}
		s := &storedKeyS3{objects: append(append([]string{}, files[:3]...), chunks...), heads: heads}
		f := &createResumeFound{id: id}
		err := f.refuseKeyOnlyTheObjectsShow(context.Background(), s, nil, "b", "p", "", false, &strings.Builder{})
		require.ErrorIs(t, err, ErrUsage)
		assert.ErrorContains(t, err, files[0])
		assert.Equal(t, append(append([]string{}, chunks[:5]...), files[:3]...), s.headed)
	})
	t.Run("the oldest under a key refuses, whatever is newer", func(t *testing.T) {
		key := "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		s := &storedKeyS3{objects: chunks, heads: map[string]*s3.HeadObjectOutput{
			chunks[0]: {ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)}}}
		f := &createResumeFound{id: id}
		err := f.refuseKeyOnlyTheObjectsShow(context.Background(), s, nil, "b", "p", "", false, &strings.Builder{})
		require.ErrorIs(t, err, ErrUsage)
		assert.ErrorContains(t, err, chunks[0])
	})
}

// TestListedOnce pins that create upload --resume lists an upload's objects
// once for its mode, its class and its key (#2403 review round 2), and that
// a listing that failed is sent again.
func TestListedOnce(t *testing.T) {
	const base = "p/uploads/20261215-00000000000000aa/"
	fake := &storedKeyS3{objects: []string{base + "shard-0/c.tar"}}
	l := &listedOnce{storedKeyAPI: fake}
	ctx := context.Background()
	in := &s3.ListObjectsV2Input{Bucket: aws.String("b"), Prefix: aws.String(base)}

	first, err := l.ListObjectsV2(ctx, in)
	require.NoError(t, err)
	again, err := l.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("b"), Prefix: aws.String(base)})
	require.NoError(t, err)
	assert.Same(t, first, again, "the same request is answered with the first answer")
	assert.Equal(t, 1, fake.listed)

	_, err = l.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("b"), Prefix: aws.String(base),
		MaxKeys: aws.Int32(1)})
	require.NoError(t, err)
	assert.Equal(t, 2, fake.listed, "another request is sent")

	fake.listErr = errors.New("SlowDown")
	failing := &s3.ListObjectsV2Input{Bucket: aws.String("b"), Prefix: aws.String("q/")}
	_, err = l.ListObjectsV2(ctx, failing)
	require.Error(t, err)
	fake.listErr = nil
	_, err = l.ListObjectsV2(ctx, failing)
	require.NoError(t, err, "a failed request isn't kept")
	assert.Equal(t, 4, fake.listed)
}
