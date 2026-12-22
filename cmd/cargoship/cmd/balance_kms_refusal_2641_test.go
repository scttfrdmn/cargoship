package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// chunkS3For2641 is a balanceChunkReader that answers a HEAD of each key in
// heads, NotFound for any other, and the bucket's default encryption with
// def, or defErr, counting the reads of it.
type chunkS3For2641 struct {
	heads    map[string]*s3.HeadObjectOutput
	def      *types.ServerSideEncryptionByDefault
	defErr   error
	defReads int
}

// HeadObject returns the HEAD of in.Key.
func (c *chunkS3For2641) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	if out, ok := c.heads[aws.ToString(in.Key)]; ok {
		return out, nil
	}
	return nil, &types.NotFound{}
}

// GetBucketEncryption returns def as the bucket's one rule, or defErr.
func (c *chunkS3For2641) GetBucketEncryption(context.Context, *s3.GetBucketEncryptionInput,
	...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error) {
	c.defReads++
	if c.defErr != nil {
		return nil, c.defErr
	}
	return &s3.GetBucketEncryptionOutput{ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
		Rules: []types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: c.def}}}}, nil
}

// describer2641 resolves alias/aws/s3 to arn, or fails with err.
type describer2641 struct {
	arn string
	err error
}

// DescribeKey returns the key in.KeyId names, or d.err.
func (d describer2641) DescribeKey(_ context.Context, in *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput,
	error) {
	if d.err != nil {
		return nil, d.err
	}
	if aws.ToString(in.KeyId) != awsManagedS3Key {
		return nil, &kmstypes.NotFoundException{Message: aws.String("no such key")}
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &kmstypes.KeyMetadata{Arn: aws.String(d.arn)}}, nil
}

// TestRefuseMoveOutOfKMS pins the #2641 review, round 4: balance --execute
// HEADs each chunk it moves files out of, and refuses one under a KMS key
// its new chunks, written as the bucket stores objects by default, wouldn't
// be stored under. The guard judged the upload by its first few objects, so
// one whose first chunks were outside KMS and the rest under a key had the
// rest rewritten outside it, and deleted.
func TestRefuseMoveOutOfKMS(t *testing.T) {
	const (
		k1      = "arn:aws:kms:us-west-2:111122223333:key/1111aaaa-0000-0000-0000-000000000001"
		k2      = "arn:aws:kms:us-west-2:111122223333:key/2222bbbb-0000-0000-0000-000000000002"
		k1ID    = "1111aaaa-0000-0000-0000-000000000001"
		outside = "p/uploads/u/shard-0/chunk-0.tar.zst"
		under1  = "p/uploads/u/shard-1/chunk-1.tar.zst"
		under2  = "p/uploads/u/shard-2/chunk-2.tar.zst"
		managed = "p/uploads/u/shard-3/chunk-3.tar.zst"
		dsse    = "p/uploads/u/shard-4/chunk-4.tar.zst"
		// managedARN is a chunk under the AWS managed key aws/s3, which S3
		// reports by that key's ARN (the #2641 review, round 5, B2).
		managedARN = "p/uploads/u/shard-5/chunk-5.tar.zst"
		awsS3ARN   = "arn:aws:kms:us-west-2:111122223333:key/5555eeee-0000-0000-0000-000000000005"
	)
	kms := types.ServerSideEncryptionAwsKms
	heads := map[string]*s3.HeadObjectOutput{
		outside:    {ServerSideEncryption: types.ServerSideEncryptionAes256},
		under1:     {ServerSideEncryption: kms, SSEKMSKeyId: aws.String(k1)},
		under2:     {ServerSideEncryption: kms, SSEKMSKeyId: aws.String(k2)},
		managed:    {ServerSideEncryption: kms},
		dsse:       {ServerSideEncryption: types.ServerSideEncryptionAwsKmsDsse, SSEKMSKeyId: aws.String(k1)},
		managedARN: {ServerSideEncryption: kms, SSEKMSKeyId: aws.String(awsS3ARN)},
	}
	sses3 := &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256}
	underKey := func(k string) *types.ServerSideEncryptionByDefault {
		return &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms, KMSMasterKeyID: aws.String(k)}
	}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	for _, tc := range []struct {
		name     string
		chunks   []string
		def      *types.ServerSideEncryptionByDefault
		defErr   error
		refused  string // what the refusal says; "" for none
		defReads int
		kms      kmsKeyDescriber // resolves an alias; nil for none
	}{
		{name: "chunks outside KMS, the default unread", chunks: []string{outside}, def: underKey(k1)},
		{name: "a chunk under the key the default names", chunks: []string{outside, under1}, def: underKey(k1),
			defReads: 1},
		{name: "the default naming it by its key ID", chunks: []string{under1}, def: underKey(k1ID), defReads: 1},
		{name: "a chunk under a key, the default SSE-S3", chunks: []string{outside, under1}, def: sses3,
			refused: "is stored with SSE-KMS under " + k1, defReads: 1},
		{name: "a chunk under a key, the bucket with no default", chunks: []string{under1},
			defErr:  &smithy.GenericAPIError{Code: "ServerSideEncryptionConfigurationNotFoundError"},
			refused: "with no default encryption", defReads: 1},
		{name: "chunks under two keys, the default one of them", chunks: []string{under1, under2}, def: underKey(k1),
			refused: under2, defReads: 1},
		{name: "a chunk under the AWS managed key, the default it", chunks: []string{managed},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1},
		{name: "a chunk under the AWS managed key by its ARN, the default it, no KMS client to resolve it",
			chunks: []string{managedARN}, def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms},
			refused: "Balance resolves it with kms:DescribeKey, which the role needs on that key", defReads: 1},
		{name: "a chunk under the AWS managed key by its ARN, the default it", chunks: []string{managedARN},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1, kms: describer2641{arn: awsS3ARN}},
		{name: "a chunk under another key by its ARN, the default the AWS managed key", chunks: []string{under1},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1, kms: describer2641{arn: awsS3ARN},
			refused: "so the files would be moved out of that key"},
		{name: "a chunk under the AWS managed key by its ARN, the role may not describe it", chunks: []string{managedARN},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1,
			kms:     describer2641{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}},
			refused: "which takes kms:DescribeKey on it: api error AccessDeniedException"},
		{name: "a chunk under the AWS managed key, the default another", chunks: []string{managed},
			def: underKey(k1), refused: managed, defReads: 1},
		{name: "a dual-layer chunk, the default single-layer under its key", chunks: []string{dsse},
			def: underKey(k1), refused: dsse, defReads: 1},
		{name: "a default that can't be read", chunks: []string{under1}, defErr: denied,
			refused: "s3:GetEncryptionConfiguration", defReads: 1},
		{name: "a chunk whose HEAD fails", chunks: []string{"p/uploads/u/missing"}, def: underKey(k1),
			refused: "the HEAD of s3://b/p/uploads/u/missing failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &chunkS3For2641{heads: heads, def: tc.def, defErr: tc.defErr}
			var sources []pipeline.SourceChunk
			for _, k := range tc.chunks {
				sources = append(sources, pipeline.SourceChunk{Key: k})
			}
			err := refuseMoveOutOfKMS(context.Background(), c, tc.kms, "b", "u", sources)
			assert.Equal(t, tc.defReads, c.defReads, "the default is read only for a chunk under a KMS key, once")
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refusing to balance u, so nothing was changed")
			assert.Contains(t, err.Error(), tc.refused)
		})
	}
}
