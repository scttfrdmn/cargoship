package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storedKeyS3 is a storedKeyAPI that lists objects, each under the
// encryption heads gives it, in a bucket whose default encryption is def
// (nil for SSE-S3).
type storedKeyS3 struct {
	objects             []string
	heads               map[string]*s3.HeadObjectOutput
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
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.objects {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

func (f *storedKeyS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.headed = append(f.headed, aws.ToString(in.Key))
	if f.headErr != nil {
		return nil, f.headErr
	}
	if h, ok := f.heads[aws.ToString(in.Key)]; ok {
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

// aliasKMS resolves the aliases in arns to their keys' ARNs.
type aliasKMS map[string]string

func (a aliasKMS) DescribeKey(_ context.Context, in *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput, error) {
	arn, ok := a[aws.ToString(in.KeyId)]
	if !ok {
		return nil, errors.New("NotFoundException: no such alias")
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &kmstypes.KeyMetadata{Arn: aws.String(arn)}}, nil
}

// TestRefuseKeyOnlyTheObjectsShow pins the #2403 review's round-2 item 1:
// with nothing else recording an upload's key, create upload --resume reads
// the first object the upload stored, and refuses to store the rest without
// the KMS key it is under.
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
	under := func(alg types.ServerSideEncryption, key string) *s3.HeadObjectOutput {
		return &s3.HeadObjectOutput{ServerSideEncryption: alg, SSEKMSKeyId: aws.String(key)}
	}
	kmsDefault := func(key string) *types.ServerSideEncryptionByDefault {
		d := &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAwsKms}
		if key != "" {
			d.KMSMasterKeyID = aws.String(key)
		}
		return d
	}
	aliases := aliasKMS{"alias/data": arn, "alias/elsewhere": other, "alias/aws/s3": s3Key}

	for _, tc := range []struct {
		name    string
		s3      *storedKeyS3
		keys    describeKeyAPI
		partial bool
		runKey  string
		// keySet is set when --kms-key-id was passed.
		keySet bool
		// warned is what the warning says, when there is one.
		warned string
		// refused is what the refusal says, nil when there is none; usage
		// is set when it is a usage error.
		refused []string
		usage   bool
		headed  []string
	}{
		{name: "nothing stored", s3: &storedKeyS3{objects: []string{partial}}},
		{name: "stored outside KMS", s3: &storedKeyS3{objects: []string{partial, chunk}}, headed: []string{chunk}},
		{name: "stored under the run's key", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}}, runKey: arn},
		{name: "the run's key ID names the key ARN", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}}, runKey: keyID},
		{name: "the run's alias points at it", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			keys: aliases, runKey: "alias/data"},
		{name: "the run's alias points elsewhere", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			keys: aliases, runKey: "alias/elsewhere", usage: true,
			refused: []string{arn, "under KMS key alias/elsewhere", "has no partial manifest", "--kms-key-id " + arn}},
		{name: "the run's alias can't be resolved", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			keys: aliases, runKey: "alias/gone", usage: true, refused: []string{arn}},
		{name: "another key", s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			runKey: other, usage: true, refused: []string{arn, "under KMS key " + other}},
		{name: "a direct object under DSSE, and no key", s3: &storedKeyS3{objects: []string{direct},
			heads: map[string]*s3.HeadObjectOutput{direct: under(types.ServerSideEncryptionAwsKmsDsse, arn)}},
			usage: true, refused: []string{"s3://b/" + direct, arn, "with no KMS key, under the bucket's default encryption, SSE-S3"},
			headed: []string{direct}},
		{name: "no key, a partial that records none", s3: &storedKeyS3{objects: []string{partial, chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}}, partial: true,
			usage: true, refused: []string{"its partial manifest records no key", "cargoship resume " + id}},
		{name: "no key, a bucket default of the key", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(keyID),
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}}},
		{name: "no key, a bucket default of an alias of the key", s3: &storedKeyS3{objects: []string{chunk},
			def: kmsDefault("alias/data"), heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			keys: aliases},
		{name: "no key, a bucket default of the AWS managed key", s3: &storedKeyS3{objects: []string{chunk},
			def: kmsDefault(""), heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, s3Key)}},
			keys: aliases},
		{name: "no key, a bucket default of another key", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(other),
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			usage: true, refused: []string{"SSE-KMS under " + other}},
		{name: "no key, a bucket default that can't be read", s3: &storedKeyS3{objects: []string{chunk},
			defaultErr: errors.New("AccessDenied"), heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			usage: true, refused: []string{"which can't be read (AccessDenied)"}},
		{name: "S3 reports no key ID", s3: &storedKeyS3{objects: []string{chunk}, def: kmsDefault(""),
			heads: map[string]*s3.HeadObjectOutput{chunk: {ServerSideEncryption: types.ServerSideEncryptionAwsKms}}}},
		{name: "a listing that fails", s3: &storedKeyS3{listErr: errors.New("AccessDenied")},
			refused: []string{"can't be read", "list s3://b/" + base, "AccessDenied", "cargoship resume " + id,
				`--kms-key-id naming the key it was started with, or --kms-key-id "" if it was started without one`}},
		{name: "a HEAD that fails, with a partial", s3: &storedKeyS3{objects: []string{chunk}, headErr: errors.New("Forbidden")},
			partial: true, refused: []string{"can't be read", "s3://b/" + chunk, "Forbidden",
				`--kms-key-id "" if it was started without a key`}},
		// --kms-key-id says how the rest is stored when the objects can't.
		{name: "a listing that fails, --kms-key-id passed", s3: &storedKeyS3{listErr: errors.New("AccessDenied")},
			keySet: true, warned: "couldn't be checked (list s3://b/" + base},
		{name: `a HEAD that fails, --kms-key-id ""`, s3: &storedKeyS3{objects: []string{chunk}, headErr: errors.New("Forbidden")},
			keySet: true, warned: "the rest is stored as --kms-key-id says"},
		// but not when they show a key it doesn't name.
		{name: `--kms-key-id "" over a key the objects show`, s3: &storedKeyS3{objects: []string{chunk},
			heads: map[string]*s3.HeadObjectOutput{chunk: under(types.ServerSideEncryptionAwsKms, arn)}},
			keySet: true, usage: true, refused: []string{arn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &createResumeFound{id: id}
			if tc.partial {
				f.partial = &manifest.Manifest{UploadID: id}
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
				assert.Equal(t, tc.usage, errors.Is(err, ErrUsage), "%v", err)
				if tc.partial {
					assert.NotContains(t, err.Error(), "--kms-key-id "+arn, "a partial that records no key takes none")
					assert.NotContains(t, err.Error(), "--kms-key-id naming", "a partial that records no key takes none")
				}
			}
			if tc.headed != nil {
				assert.Equal(t, tc.headed, tc.s3.headed, "one data object is read, not a manifest")
			}
		})
	}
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
