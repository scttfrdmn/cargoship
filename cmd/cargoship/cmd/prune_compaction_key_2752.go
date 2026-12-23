package cmd

import (
	"context"
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// baseKeyError is storedSSE's refusal to store the compaction of kept
// version upload under key, the KMS key S3 reports its own data, object,
// stored under, which the base of its chain, the version it is built from,
// doesn't show (#2752). baseKey is the key the base's data shows, at
// baseObject, "" for none; unshown is why the base's key can't be shown,
// when it can't. why is why the operator doesn't vouch for key
// (pruneKeys.vouches).
type baseKeyError struct {
	bucket, upload, key, object string
	base, baseKey, baseObject   string
	unshown                     error
	why                         string
}

// Error returns the refusal, which names the key, the version, its chain's
// base and what it shows, and the two flags that vouch for the key.
func (e *baseKeyError) Error() string {
	shows := "shows none of its data under a KMS key"
	switch {
	case e.unshown != nil:
		shows = "shows no KMS key of its data, as " + removedUnshownWhy(e.unshown)
	case e.baseKey != "":
		shows = fmt.Sprintf("shows its data under KMS key %s (s3://%s/%s)", e.baseKey, e.bucket, e.baseObject)
	}
	return fmt.Sprintf("its compaction would be stored under KMS key %s, the key its own data is stored under "+
		"(s3://%s/%s), and version %s, the base of its chain, %s. A version planted over the dataset by anyone who "+
		"may store an object under the prefix, with its own data under a key of theirs the operator may use, "+
		"chooses that key: the compaction, the one manifest of the versions prune deletes, and its backup, could "+
		"then be read only while that key's owner let you (#2752). The operator doesn't vouch for it: %s. If %s is "+
		"the dataset's key, as after a sync with --kms-key-id naming a new key without --force, pass --kms-key-id %s "+
		"or --trust-manifest-key %s: either is needed once a change of key, as the compaction is then its chain's "+
		"base. If it isn't, find out who stored version %s before you prune", e.key, e.bucket, e.object, e.base, shows,
		e.why, e.key, shellArg(e.key), shellArg(e.key), e.upload)
}

// refuseUnbasedKey refuses to store merged, the compaction of the chain g
// judged, under enc's key, the key S3 reports object, data under the root of
// its newest version, stored under (CompactionKey), unless the chain's base,
// the version it is built from, shows its data under that key too, as g
// found it (DataKeys, which makes no HEAD the judgement didn't), or
// --trust-manifest-key names it, or the operator vouches for it
// (pruneKeys.vouches): --kms-key-id, storage.kms_key_id, the bucket's
// default encryption (#2752). A version planted over the dataset, with its
// own data and its manifest under a key of its planter's that the operator
// may use, had the compaction and its backup stored under that key with the
// operator's credentials. Only the base predates what may be planted over
// it: a key that an earlier version alone shows is a planter's too, who may
// plant two. A genuine change of key without --force is refused so once,
// as its first compaction is then its chain's base.
func (t pruneTrust) refuseUnbasedKey(ctx context.Context, g *manifest.ManifestStorageGuard, merged *manifest.Manifest,
	object string, enc manifest.ObjectEncryption) error {
	keys := g.DataKeys(ctx)
	if len(keys) < 2 {
		return nil
	}
	base := keys[len(keys)-1]
	shown := base.Err == nil && base.Found && base.Enc.KMS()
	if shown && manifest.SameStoredKey(base.Enc.KMSKeyID, enc.KMSKeyID) || t.trusted.namesKey(enc.KMSKeyID) {
		return nil
	}
	ok, why, err := t.keys.vouches(ctx, enc.KMSKeyID, merged.UploadID)
	if err != nil || ok {
		return err
	}
	e := &baseKeyError{bucket: t.judge.bucket, upload: merged.UploadID, key: enc.KMSKeyID, object: object,
		base: base.ID, unshown: base.Err, why: why}
	if shown {
		e.baseKey, e.baseObject = base.Enc.KMSKeyID, base.Object
	}
	return e
}
