package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
	s3     storedKeyAPI
	kms    *kms.Client
	bucket string
	// given are the keys the operator names (operatorKeys).
	given []givenKey
	// read is set once the bucket's default encryption has been read and
	// the answer stands (the #2697 review, round 5, 4): def is its KMS key
	// ("" for none), defDesc how it stores objects, and defErr, S3's
	// refusal of the read, why it can't be read.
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
func newPruneKeys(s3Client storedKeyAPI, kmsClient *kms.Client, bucket string, given ...givenKey) *pruneKeys {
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
//
// The #2697 review, round 5, 4: a read of the default that fails other than
// by S3's refusal (throttled, a 5xx, no answer, the run cancelled), once the
// SDK has retried it, is err, the run's: it says nothing of key, and kept,
// it refused the compaction, and every later one, with advice to pass
// --kms-key-id. It isn't kept, so a later call reads the default again.
func (k *pruneKeys) vouches(ctx context.Context, key, id string) (bool, string, error) {
	if key == "" {
		return true, "", nil
	}
	gave := "no --kms-key-id is given, and the config file sets no storage.kms_key_id"
	var not []string
	// Round 6: a resolve that failed other than by KMS's answer is the
	// run's error, unless another key vouches for key.
	var pending error
	refuse := func(why string) (bool, string, error) {
		if pending != nil {
			return false, "", fmt.Errorf("whether KMS key %s is one the operator vouches for can't be told, and prune "+
				"stores nothing under a key it can't tell is the operator's: %w. Run prune again once KMS answers",
				key, pending)
		}
		return false, why, nil
	}
	for _, g := range k.given {
		arn, why, err := k.resolve(ctx, g.name, id)
		switch {
		case err != nil:
			if pending == nil {
				pending = fmt.Errorf("the key %s names, %s, can't be resolved: %w", g.from, g.name, err)
			}
		case why != nil:
			not = append(not, fmt.Sprintf("the key %s names, %s, can't be resolved (%v)", g.from, g.name, why))
		case encryption.SameKey(arn, key):
			return true, "", nil
		default:
			not = append(not, fmt.Sprintf("it isn't the key %s names, %s", g.from, g.name))
		}
	}
	if len(not) > 0 {
		gave = strings.Join(not, "; ")
	}
	if !k.read {
		def, desc, err := bucketDefaultKey(ctx, k.s3, k.bucket)
		if err != nil && !manifest.IsAccessDenied(err) {
			return false, "", fmt.Errorf("whether KMS key %s is the key of the bucket's default encryption can't be "+
				"told, and prune stores nothing under a key it can't tell is the operator's: %w. Run prune again "+
				"once S3 answers", key, err)
		}
		k.read, k.def, k.defDesc, k.defErr = true, def, desc, err
	}
	switch {
	case k.defErr != nil:
		return refuse(fmt.Sprintf("%s, and whether it is the key of the bucket's default encryption can't be told: %v",
			gave, k.defErr))
	case k.def == "":
		return refuse(fmt.Sprintf("%s, and the bucket's default encryption is %s", gave, k.defDesc))
	}
	arn, why, err := k.resolve(ctx, k.def, id)
	switch {
	case err != nil:
		if pending == nil {
			pending = fmt.Errorf("the key of the bucket's default encryption, %s, can't be resolved: %w", k.def, err)
		}
		return refuse("")
	case why != nil:
		return refuse(fmt.Sprintf("%s, and the key of the bucket's default encryption, %s, can't be resolved (%v)", gave,
			k.def, why))
	case encryption.SameKey(arn, key):
		return true, "", nil
	}
	return refuse(fmt.Sprintf("%s, and the bucket's default encryption is %s", gave, k.defDesc))
}

// resolve returns the key name names: name itself when it names one key,
// with no request, and for an alias the ARN of the key it points at now,
// once a run (resolvePruneKey): as kms:DescribeKey reports it, or, for a
// role that may not describe the key, as KMS reports it for a data key
// generated under the alias for upload id, as sync resolves its key
// (encryption.ResolveKey). That takes kms:GenerateDataKey, which a store
// under the key takes anyway (the #2697 review, round 2, 3): a role allowed
// that and no kms:DescribeKey was refused for its own key, named by an
// alias, which v0.54.0 stored under. The AWS managed key (alias/aws/s3)
// takes no data key but S3's, so it resolves by kms:DescribeKey alone.
//
// why is KMS's answer that the alias can't be resolved, which stands, and
// is kept for the run. err is a failure that may pass (the #2697 review,
// round 6): throttled, a 5xx, no answer, the run cancelled, once the SDK has
// retried it. It isn't kept, so a later call asks again. Kept, it refused
// every compaction under the key, with advice to pass the --kms-key-id the
// operator had passed.
func (k *pruneKeys) resolve(ctx context.Context, name, id string) (arn string, why, err error) {
	if encryption.NamesOneKey(name) {
		return name, nil, nil
	}
	if r, ok := k.resolved[name]; ok {
		return r.arn, r.err, nil
	}
	var r resolvedKey
	if k.kms == nil {
		r.err = fmt.Errorf("resolve KMS key %s: no KMS client", name)
	} else if r.arn, r.err, err = resolvePruneKey(ctx, k.kms, name, id); err != nil {
		return "", nil, err
	}
	k.resolved[name] = r
	return r.arn, r.err, nil
}

// resolvePruneKey is resolveKeyName, which resolves alias name for upload id
// by kms:DescribeKey, then by a data key generated under it, telling apart
// why, KMS's answer that it can't (kmsAnswered) to both, and err, a failure
// of either that may pass, as a later run's may not (the #2697 review, round
// 6). why is worded as resolveKeyName words it.
func resolvePruneKey(ctx context.Context, keys keyResolverAPI, name, id string) (arn string, why, err error) {
	out, derr := keys.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(name)})
	if derr == nil {
		if out.KeyMetadata != nil && encryption.NamesOneKey(aws.ToString(out.KeyMetadata.Arn)) {
			return aws.ToString(out.KeyMetadata.Arn), nil, nil
		}
		derr = errors.New("KMS reported no key ARN")
	}
	arn, gerr := encryption.ResolveKey(ctx, keys, name, encryption.ManifestIdentity{UploadID: id})
	switch {
	case gerr == nil:
		return arn, nil, nil
	case !kmsAnswered(derr):
		return "", nil, fmt.Errorf("resolve KMS key %s, which takes kms:DescribeKey on it: %w", name, derr)
	case !kmsAnswered(gerr):
		return "", nil, fmt.Errorf("resolve KMS key %s by a data key generated under it, which takes "+
			"kms:GenerateDataKey: %w", name, gerr)
	}
	return "", fmt.Errorf("resolve KMS key %s, which takes kms:DescribeKey on it: %w", name, derr), nil
}

// kmsAnswered reports whether err, a KMS request's, is KMS's answer about
// the key, which another request gets too: the key or alias isn't found,
// the role may not use it, or the key's state or kind refuses the request.
// An error of ours from what KMS answered ("KMS reported no key ARN") is
// one, as is a request KMS answered with no error code but 403. Any other,
// as a throttle, a 5xx, no answer or a cancelled run, may pass (the #2697
// review, round 6).
func kmsAnswered(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NotFoundException", "AccessDeniedException", "AccessDenied", "DisabledException",
			"KMSInvalidStateException", "InvalidKeyUsageException", "InvalidArnException":
			return true
		}
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		return re.HTTPStatusCode() == http.StatusForbidden
	}
	// Neither an API error nor a response: ours, from what KMS answered, or
	// no answer at all (a network error).
	var ne net.Error
	return !errors.As(err, &ne)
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
