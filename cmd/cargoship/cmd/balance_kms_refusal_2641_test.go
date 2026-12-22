package cmd

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	headed   atomic.Int32 // HEADs made, which refuseMoveOutOfKMS makes at once
}

// HeadObject returns the HEAD of in.Key.
func (c *chunkS3For2641) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	c.headed.Add(1)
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
		failure  bool   // the refusal is a failure to tell, not a keyRefusal (round 7, 2)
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
			refused: "Balance resolves it with kms:DescribeKey, which the role needs on that key", defReads: 1, failure: true},
		{name: "a chunk under the AWS managed key by its ARN, the default it", chunks: []string{managedARN},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1, kms: describer2641{arn: awsS3ARN}},
		{name: "a chunk under another key by its ARN, the default the AWS managed key", chunks: []string{under1},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1, kms: describer2641{arn: awsS3ARN},
			refused: "so the files would be moved out of that key"},
		{name: "a chunk under the AWS managed key by its ARN, the role may not describe it", chunks: []string{managedARN},
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kms}, defReads: 1,
			kms:     describer2641{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}},
			refused: "which takes kms:DescribeKey on it: api error AccessDeniedException", failure: true},
		{name: "a chunk under the AWS managed key, the default another", chunks: []string{managed},
			def: underKey(k1), refused: managed, defReads: 1},
		{name: "a dual-layer chunk, the default single-layer under its key", chunks: []string{dsse},
			def: underKey(k1), refused: dsse, defReads: 1},
		{name: "a default that can't be read", chunks: []string{under1}, defErr: denied,
			refused: "s3:GetEncryptionConfiguration", defReads: 1, failure: true},
		{name: "a chunk whose HEAD fails", chunks: []string{"p/uploads/u/missing"}, def: underKey(k1),
			refused: "the HEAD of s3://b/p/uploads/u/missing failed", failure: true},
	} {
		// Round 7, 3: a chunk InspectSourceChunks HEADed is judged by that
		// HEAD, with none of its own; one it didn't is HEADed.
		for _, headed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, headed %v", tc.name, headed), func(t *testing.T) {
				c := &chunkS3For2641{heads: heads, def: tc.def, defErr: tc.defErr}
				var sources []pipeline.SourceChunk
				for _, k := range tc.chunks {
					sc := pipeline.SourceChunk{Key: k}
					if h, ok := heads[k]; ok && headed {
						sc.Headed, sc.SSE, sc.SSEKMSKeyID = true, h.ServerSideEncryption, aws.ToString(h.SSEKMSKeyId)
					}
					sources = append(sources, sc)
				}
				err := refuseMoveOutOfKMS(context.Background(), c, newKeyResolver(tc.kms), "b", "u", sources)
				assert.Equal(t, tc.defReads, c.defReads, "the default is read only for a chunk under a KMS key, once")
				want := len(tc.chunks)
				if headed {
					want = 0
					for _, k := range tc.chunks {
						if _, ok := heads[k]; !ok {
							want++ // InspectSourceChunks found none there
						}
					}
				}
				assert.Equal(t, int32(want), c.headed.Load(), "a HEAD of each chunk not HEADed before")
				if tc.refused == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), "refusing to balance u, so nothing was changed")
				assert.Contains(t, err.Error(), tc.refused)
				assert.Equal(t, !tc.failure, errors.As(err, new(keyRefusal)), "a refusal, not a failure to tell: %v", err)
			})
		}
	}
}

// counting2641 resolves each alias of arns to its ARN, and counts the
// kms:DescribeKey calls it answers.
type counting2641 struct {
	arns  map[string]string
	calls map[string]int
}

// DescribeKey returns the ARN of the alias in.KeyId names.
func (d *counting2641) DescribeKey(_ context.Context, in *kms.DescribeKeyInput, _ ...func(*kms.Options)) (
	*kms.DescribeKeyOutput, error) {
	id := aws.ToString(in.KeyId)
	d.calls[id]++
	arn, ok := d.arns[id]
	if !ok {
		return nil, &kmstypes.NotFoundException{Message: aws.String("no such key")}
	}
	return &kms.DescribeKeyOutput{KeyMetadata: &kmstypes.KeyMetadata{Arn: aws.String(arn)}}, nil
}

// TestRefuseMoveOutOfKMS_ResolvesEachKeyOnce pins the #2641 review, round 6,
// 2: refuseMoveOutOfKMS resolved the bucket default's key, an alias or the
// AWS managed aws/s3, with kms:DescribeKey for each chunk under a KMS key it
// moves files out of, so 5000 chunks made 5000 calls, and KMS throttling
// them refused the balance. Each key is resolved once a run.
func TestRefuseMoveOutOfKMS_ResolvesEachKeyOnce(t *testing.T) {
	const (
		awsS3ARN = "arn:aws:kms:us-west-2:111122223333:key/5555eeee-0000-0000-0000-000000000005"
		dataARN  = "arn:aws:kms:us-west-2:111122223333:key/6666ffff-0000-0000-0000-000000000006"
		alias    = "alias/cargoship-test-2641"
	)
	kmsAlg := types.ServerSideEncryptionAwsKms
	for _, tc := range []struct {
		name  string
		def   *types.ServerSideEncryptionByDefault
		under string
		asked string
	}{
		{name: "the AWS managed key, which the default names by none", under: awsS3ARN, asked: awsManagedS3Key,
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kmsAlg}},
		{name: "a key the default names by an alias", under: dataARN, asked: alias,
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kmsAlg, KMSMasterKeyID: aws.String(alias)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heads := map[string]*s3.HeadObjectOutput{}
			var sources []pipeline.SourceChunk
			for i := range 50 {
				k := fmt.Sprintf("p/uploads/u/shard-%d/chunk-%d.tar.zst", i%4, i)
				heads[k] = &s3.HeadObjectOutput{ServerSideEncryption: kmsAlg, SSEKMSKeyId: aws.String(tc.under)}
				sources = append(sources, pipeline.SourceChunk{Key: k})
			}
			d := &counting2641{arns: map[string]string{awsManagedS3Key: awsS3ARN, alias: dataARN},
				calls: map[string]int{}}
			c := &chunkS3For2641{heads: heads, def: tc.def}
			require.NoError(t, refuseMoveOutOfKMS(context.Background(), c, newKeyResolver(d), "b", "u", sources))
			assert.Equal(t, map[string]int{tc.asked: 1}, d.calls, "one kms:DescribeKey for the one key, of 50 chunks")
		})
	}
}

// canceled2641 is a balanceChunkReader whose every request fails as a
// cancelled run's does.
type canceled2641 struct{ *chunkS3For2641 }

// HeadObject fails as a cancelled request does.
func (canceled2641) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput,
	error) {
	return nil, &smithy.CanceledError{Err: context.Canceled}
}

// TestRefuseMoveOutOfKMS_ACancelIsTheRuns pins the #2641 review, round 6, 1:
// refuseMoveOutOfKMS formatted the failure of a HEAD with %v, which dropped
// context.Canceled, so a signal during its HEADs was reported as a refusal,
// exit 1, not as the run's interruption.
func TestRefuseMoveOutOfKMS_ACancelIsTheRuns(t *testing.T) {
	err := refuseMoveOutOfKMS(context.Background(), canceled2641{&chunkS3For2641{}}, newKeyResolver(nil), "b", "u",
		[]pipeline.SourceChunk{{Key: "p/uploads/u/shard-0/chunk-0.tar.zst"}})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestRefuseSplitStorage pins the #2641 review, round 6, 3: a run a trust
// flag let the manifest through stores it again as it is stored, and writes
// its new chunks as the bucket stores objects by default. Under a KMS key
// the manifest isn't stored under, every read after refused the upload, and
// so did balance without the flag. --execute refuses, before it writes.
func TestRefuseSplitStorage(t *testing.T) {
	const (
		k1       = "arn:aws:kms:us-west-2:111122223333:key/1111aaaa-0000-0000-0000-000000000001"
		k2       = "arn:aws:kms:us-west-2:111122223333:key/2222bbbb-0000-0000-0000-000000000002"
		awsS3ARN = "arn:aws:kms:us-west-2:111122223333:key/5555eeee-0000-0000-0000-000000000005"
		alias    = "alias/cargoship-test-2641"
	)
	kmsAlg := types.ServerSideEncryptionAwsKms
	sses3 := &manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}
	under := func(k string) *manifest.StoredSSE { return &manifest.StoredSSE{Algorithm: kmsAlg, KMSKeyID: k} }
	defKey := func(k string) *types.ServerSideEncryptionByDefault {
		return &types.ServerSideEncryptionByDefault{SSEAlgorithm: kmsAlg, KMSMasterKeyID: aws.String(k)}
	}
	for _, tc := range []struct {
		name     string
		as       *manifest.StoredSSE
		def      *types.ServerSideEncryptionByDefault
		defErr   error
		refused  string // what the refusal says; "" for none
		failure  bool   // the refusal is a failure to tell, not a keyRefusal (round 7, 2)
		defReads int
	}{
		{name: "a run no flag let the manifest through", as: nil, def: defKey(k1)},
		{name: "SSE-S3, the default SSE-S3", as: sses3, defReads: 1,
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256}},
		{name: "SSE-S3, the default under a key", as: sses3, def: defKey(k1), defReads: 1,
			refused: "stores again as it is stored, SSE-S3, and it writes its new chunks as the bucket stores objects " +
				"by default, SSE-KMS under " + k1},
		{name: "under one key, the default under another", as: under(k2), def: defKey(k1), defReads: 1,
			refused: "SSE-KMS under " + k2},
		{name: "under the key the default names", as: under(k1), def: defKey(k1), defReads: 1},
		{name: "under the key the default names by an alias", as: under(k1), def: defKey(alias), defReads: 1},
		{name: "under the AWS managed key, the default it", as: under(awsS3ARN), defReads: 1,
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kmsAlg}},
		// The #2641 review, round 10, 3: a store that reports SSE-KMS with no
		// key ID reports the AWS managed key so (refuseMoveOutOfKMS).
		{name: "under a key S3 reports no ID of, the default the AWS managed key", as: under(""), defReads: 1,
			def: &types.ServerSideEncryptionByDefault{SSEAlgorithm: kmsAlg}},
		{name: "under a key S3 reports no ID of, the default under a key", as: under(""), def: defKey(k1),
			defReads: 1, refused: "by default, SSE-KMS under " + k1},
		{name: "a default that can't be read", as: sses3, defReads: 1,
			defErr:  &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"},
			refused: "s3:GetEncryptionConfiguration", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &chunkS3For2641{def: tc.def, defErr: tc.defErr}
			d := &counting2641{arns: map[string]string{awsManagedS3Key: awsS3ARN, alias: k1}, calls: map[string]int{}}
			err := refuseSplitStorage(context.Background(), c, newKeyResolver(d), "b", "u", tc.as)
			assert.Equal(t, tc.defReads, c.defReads)
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorContains(t, err, "refusing to balance u, so nothing was changed")
			assert.ErrorContains(t, err, tc.refused)
			assert.Equal(t, !tc.failure, errors.As(err, new(keyRefusal)), "a refusal, not a failure to tell: %v", err)
		})
	}
}
