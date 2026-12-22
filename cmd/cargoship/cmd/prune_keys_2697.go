package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// pruneKeys are the KMS keys an operator vouches for on a dataset prune run
// (the #2697 review): each one --kms-key-id names, and the config file's
// storage.kms_key_id, which is the key the writers store a dataset under by
// default; and the key of the bucket's default encryption, which S3 stores
// any object under that names no key. A manifest stored under either
// is under the operator's key, whoever stored it. A manifest under any other
// key, over data none of which is under a KMS key, is under a key that only
// whoever stored it vouches for.
type pruneKeys struct {
	s3     *s3.Client
	kms    *kms.Client
	bucket string
	// given are the keys the operator names (operatorKeys).
	given []givenKey
	// read is set once the bucket's default encryption has been read: def
	// is its KMS key ("" for none), defDesc how it stores objects, and
	// defErr why it couldn't be read.
	read         bool
	def, defDesc string
	defErr       error
	resolved     map[string]resolvedKey
}

// givenKey is a KMS key the operator names, by name, and from, how the
// refusal names where: "--kms-key-id", or the config file's
// storage.kms_key_id.
type givenKey struct {
	name, from string
}

// operatorKeys returns the keys the operator names on a prune run: each
// --kms-key-id names (flag), then the config file's storage.kms_key_id
// (config), each once, "" none. The flag adds to the config file's key, as
// a run may compact versions stored under more than one key of the
// operator's (the #2697 review, round 3, 3): it replaced it, so a run that
// followed the refusal's advice for one key was refused for the other.
func operatorKeys(flag []string, config string) []givenKey {
	var keys []givenKey
	add := func(name, from string) {
		name = strings.TrimSpace(name)
		if name != "" && !slices.ContainsFunc(keys, func(k givenKey) bool { return k.name == name }) {
			keys = append(keys, givenKey{name: name, from: from})
		}
	}
	for _, name := range flag {
		add(name, "--kms-key-id")
	}
	add(config, "storage.kms_key_id in the config file")
	return keys
}

// newPruneKeys returns the pruneKeys of a prune of bucket: given are the
// keys the operator names (operatorKeys), none for none.
func newPruneKeys(s3Client *s3.Client, kmsClient *kms.Client, bucket string, given ...givenKey) *pruneKeys {
	return &pruneKeys{s3: s3Client, kms: kmsClient, bucket: bucket, given: given, resolved: map[string]resolvedKey{}}
}

// vouches reports whether key, the KMS key S3 reports an object stored
// under, is one of k's, and when it isn't, why: what k's keys are, or why
// one couldn't be told, as the refusal says it. A key S3 reports no ID of,
// as a store may that reports SSE-KMS with none, shows no one's, and is
// taken as v0.54.0 took it. The bucket's default encryption is read once a
// run, and only when none of the keys given is key
// (s3:GetEncryptionConfiguration); an alias is resolved once a run
// (resolve), for upload id, the version whose compaction is judged.
func (k *pruneKeys) vouches(ctx context.Context, key, id string) (bool, string) {
	if key == "" {
		return true, ""
	}
	gave := "no --kms-key-id is given, and the config file sets no storage.kms_key_id"
	var not []string
	for _, g := range k.given {
		arn, err := k.resolve(ctx, g.name, id)
		switch {
		case err != nil:
			not = append(not, fmt.Sprintf("the key %s names, %s, can't be resolved (%v)", g.from, g.name, err))
		case encryption.SameKey(arn, key):
			return true, ""
		default:
			not = append(not, fmt.Sprintf("it isn't the key %s names, %s", g.from, g.name))
		}
	}
	if len(not) > 0 {
		gave = strings.Join(not, "; ")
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
	arn, err := k.resolve(ctx, k.def, id)
	switch {
	case err != nil:
		return false, fmt.Sprintf("%s, and the key of the bucket's default encryption, %s, can't be resolved (%v)", gave,
			k.def, err)
	case encryption.SameKey(arn, key):
		return true, ""
	}
	return false, fmt.Sprintf("%s, and the bucket's default encryption is %s", gave, k.defDesc)
}

// resolve returns the key name names: name itself when it names one key,
// with no request, and for an alias the ARN of the key it points at now,
// once a run (resolveKeyName): as kms:DescribeKey reports it, or, for a
// role that may not describe the key, as KMS reports it for a data key
// generated under the alias for upload id, as sync resolves its key
// (encryption.ResolveKey). That takes kms:GenerateDataKey, which a store
// under the key takes anyway (the #2697 review, round 2, 3): a role allowed
// that and no kms:DescribeKey was refused for its own key, named by an
// alias, which v0.54.0 stored under. The AWS managed key (alias/aws/s3)
// takes no data key but S3's, so it resolves by kms:DescribeKey alone.
func (k *pruneKeys) resolve(ctx context.Context, name, id string) (string, error) {
	if encryption.NamesOneKey(name) {
		return name, nil
	}
	if r, ok := k.resolved[name]; ok {
		return r.arn, r.err
	}
	var r resolvedKey
	if k.kms == nil {
		r.err = fmt.Errorf("resolve KMS key %s: no KMS client", name)
	} else {
		r.arn, r.err = resolveKeyName(ctx, k.kms, name, id)
	}
	k.resolved[name] = r
	return r.arn, r.err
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
	// unshown is, when the key of the data the compaction names can't be
	// shown (keyUnshown), why: data stored over, or a HEAD S3 refused (the
	// #2697 review, round 3, 1). Nothing then shows that key to be the data's.
	unshown error
}

// Error returns the refusal, which names the key and the flag that takes it.
func (e *writersKeyError) Error() string {
	data := "none of the data the compaction names is under that key"
	if e.unshown != nil {
		data = fmt.Sprintf("nothing shows the data the compaction names to be under that key, as which key it is "+
			"under can't be shown (%v)", e.unshown)
	}
	return fmt.Sprintf("%s would be stored as the manifest s3://%s/%s is, under KMS key %s, and %s: only whoever "+
		"stored that manifest vouches for it, as %s. Stored "+
		"under it, the compaction of upload %s, the one manifest of the versions prune deletes, or its backup, could "+
		"be read only while that key's owner let you (#2697). If the key is yours, as it likely is after a change of "+
		"key (a sync with --kms-key-id naming the new key while storage.kms_key_id still names the old), pass "+
		"--kms-key-id %s, which adds to the keys this run vouches for, or set storage.kms_key_id to it; if it isn't, "+
		"find out where that manifest came from before you prune", e.what, e.bucket, e.at, e.key, data, e.why,
		e.upload, shellArg(e.key))
}
