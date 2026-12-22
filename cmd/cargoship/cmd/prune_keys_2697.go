package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// pruneKeys are the KMS keys an operator vouches for on a dataset prune run
// (the #2697 review): the one --kms-key-id names, by default the config
// file's storage.kms_key_id, which is the key the writers store a dataset
// under by default; and the key of the bucket's default encryption, which S3
// stores any object under that names no key. A manifest stored under either
// is under the operator's key, whoever stored it. A manifest under any other
// key, over data none of which is under a KMS key, is under a key that only
// whoever stored it vouches for.
type pruneKeys struct {
	s3     *s3.Client
	kms    *kms.Client
	bucket string
	// given is --kms-key-id, or storage.kms_key_id, and from names which.
	given, from string
	// read is set once the bucket's default encryption has been read: def
	// is its KMS key ("" for none), defDesc how it stores objects, and
	// defErr why it couldn't be read.
	read         bool
	def, defDesc string
	defErr       error
	resolved     map[string]resolvedKey
}

// resolvedKey is the key an alias names, or why it couldn't be told.
type resolvedKey struct {
	arn string
	err error
}

// newPruneKeys returns the pruneKeys of a prune of bucket: given is the key
// --kms-key-id names, or "", and from is how the refusal names its source.
func newPruneKeys(s3Client *s3.Client, kmsClient *kms.Client, bucket, given, from string) *pruneKeys {
	return &pruneKeys{s3: s3Client, kms: kmsClient, bucket: bucket, given: given, from: from,
		resolved: map[string]resolvedKey{}}
}

// vouches reports whether key, the KMS key S3 reports an object stored
// under, is one of k's, and when it isn't, why: what k's keys are, or why
// one couldn't be told, as the refusal says it. A key S3 reports no ID of,
// as a store may that reports SSE-KMS with none, shows no one's, and is
// taken as v0.54.0 took it. The bucket's default encryption is read once a
// run, and only when given isn't key (s3:GetEncryptionConfiguration); an
// alias is resolved with kms:DescribeKey, once a run.
func (k *pruneKeys) vouches(ctx context.Context, key string) (bool, string) {
	if key == "" {
		return true, ""
	}
	gave := "no --kms-key-id is given, and the config file sets no storage.kms_key_id"
	if k.given != "" {
		arn, err := k.resolve(ctx, k.given)
		switch {
		case err != nil:
			gave = fmt.Sprintf("the key %s names, %s, can't be resolved (%v)", k.from, k.given, err)
		case encryption.SameKey(arn, key):
			return true, ""
		default:
			gave = fmt.Sprintf("it isn't the key %s names, %s", k.from, k.given)
		}
	}
	if !k.read {
		k.read = true
		k.def, k.defDesc, k.defErr = bucketDefaultKey(ctx, k.s3, k.bucket)
	}
	switch {
	case k.defErr != nil:
		return false, fmt.Sprintf("%s, and whether it is the key of the bucket's default encryption can't be told: %v",
			gave, k.defErr)
	case k.def == "":
		return false, fmt.Sprintf("%s, and the bucket's default encryption is %s", gave, k.defDesc)
	}
	arn, err := k.resolve(ctx, k.def)
	switch {
	case err != nil:
		return false, fmt.Sprintf("%s, and the key of the bucket's default encryption, %s, can't be resolved (%v)", gave,
			k.def, err)
	case encryption.SameKey(arn, key):
		return true, ""
	}
	return false, fmt.Sprintf("%s, and the bucket's default encryption is %s", gave, k.defDesc)
}

// resolve returns the key id names: id itself when it names one key, and
// for an alias the ARN KMS describes it by (kms:DescribeKey), once a run.
func (k *pruneKeys) resolve(ctx context.Context, id string) (string, error) {
	if encryption.NamesOneKey(id) {
		return id, nil
	}
	if r, ok := k.resolved[id]; ok {
		return r.arn, r.err
	}
	var r resolvedKey
	switch out, err := k.describe(ctx, id); {
	case err != nil:
		r.err = fmt.Errorf("describe KMS key %s, which takes kms:DescribeKey: %w", id, err)
	case out.KeyMetadata == nil || !encryption.NamesOneKey(aws.ToString(out.KeyMetadata.Arn)):
		r.err = fmt.Errorf("describe KMS key %s: KMS didn't report its ARN", id)
	default:
		r.arn = aws.ToString(out.KeyMetadata.Arn)
	}
	k.resolved[id] = r
	return r.arn, r.err
}

// describe is kms:DescribeKey of id, or an error with no KMS client.
func (k *pruneKeys) describe(ctx context.Context, id string) (*kms.DescribeKeyOutput, error) {
	if k.kms == nil {
		return nil, errors.New("no KMS client")
	}
	return k.kms.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(id)})
}

// writersKeyError is prune's refusal to store what, the compaction of
// upload upload or its backup, under KMS key key, the key S3 reports the
// manifest at s3://bucket/at stored under, when the data the compaction
// names was found and none of it is under that key, and key isn't one of
// the operator's (pruneKeys.vouches, which says why in why; the #2697
// review). Only whoever stored that manifest vouches for that key. Stored
// under it, the compaction, the one manifest of the versions prune deletes,
// could be read only while that key's owner lets the operator use it, and so
// could the backup an undo stores back.
type writersKeyError struct {
	what, upload, bucket, at, key, why string
}

// Error returns the refusal, which names the key and the flag that takes it.
func (e *writersKeyError) Error() string {
	return fmt.Sprintf("%s would be stored as the manifest s3://%s/%s is, under KMS key %s, and none of the data "+
		"the compaction names is under that key: only whoever stored that manifest vouches for it, as %s. Stored "+
		"under it, the compaction of upload %s, the one manifest of the versions prune deletes, or its backup, could "+
		"be read only while that key's owner let you (#2697). If the key is yours, pass --kms-key-id %s; if it isn't, "+
		"find out where that manifest came from before you prune", e.what, e.bucket, e.at, e.key, e.why, e.upload,
		shellArg(e.key))
}
