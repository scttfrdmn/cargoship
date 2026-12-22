package manifest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// ErrCompactionKeys is wrapped by CompactionKey's error when the data of the
// chain is under more than one KMS key, and its compaction would vouch for
// none of it (#2638 review).
var ErrCompactionKeys = errors.New("its compaction would vouch for none of the data it names, which is under more than one KMS key")

// CompactionKeysError is CompactionKey's error when the data of the chain is
// under more than one KMS key (ErrCompactionKeys, which it wraps). Keys are
// those keys, as S3 reported the first object found under each: a caller
// that stores the compaction under another object's key compares that key
// with each (the #2638 review, round 8, 1).
type CompactionKeysError struct {
	Keys []string
	msg  string
}

// Error returns the error's message, which names an object under each key.
func (e *CompactionKeysError) Error() string { return e.msg }

// Unwrap returns ErrCompactionKeys.
func (e *CompactionKeysError) Unwrap() error { return ErrCompactionKeys }

// SameStoredKey reports whether a and b, the KMS key IDs S3 reported two
// objects stored under, name one key: as encryption.SameKey compares them,
// or both empty (the #2638 review, round 8, 2). encryption.SameKey takes an
// empty ID for no key, so on a store that reports SSE-KMS with no key ID,
// two objects under it were under two keys, and a check of a key against
// another always failed.
func SameStoredKey(a, b string) bool {
	return a == "" && b == "" || encryption.SameKey(a, b)
}

// CompactionKey returns how merged, the compaction of the chain the guard
// judged, is to be stored for a read of it to judge it as the chain was
// judged (#2638 review): object, a data object under a KMS key, and enc, how
// S3 reported it stored, whose key the compaction is stored under. merged is
// the chain merged into one self-contained version (MergeChain), stored at
// its newest version's key, as dataset prune stores one, and records the
// bucket, prefix and upload ID of that version.
//
// A read judges the compaction as one version, by the data it names under
// its own upload's root (judgeVersion): stored under the key of the first of
// that data found under a KMS key, it vouches for the rest it names
// (vouches), the older versions' data under another key too. So object is
// that one when there is one. A compaction that names none there under a KMS
// key, as one of a version that stored no data (a deletion-only sync)
// names none, vouches for nothing, and a read judges each object it reads
// under a KMS key by the key the compaction is stored under. So the data it
// names must then be under one key, and object is the first found; under
// more than one, err is a CompactionKeysError, which names them. DataKey alone,
// the newest version's key, stored the compaction of a deletion-only version
// over data under K1 and K2 under K2, and a read of it refused the data under
// K1. That data is what the compaction names, as many objects of each upload
// root as a read samples of a version, and of those at the prefix root as
// many of each version that names them (ownerOf; the #2638 review, round 7,
// 2), not each version's own (the #2638 review, round 4): a later version
// may have superseded those, which the compaction doesn't name and prune
// deletes.
//
// object is "" when none of the data found is under a KMS key, and for a
// chain whose newest version is sealed, as DataKey's. unkeyed says which
// (#2697 review): it is set when object is "" because none of the data the
// compaction names that was found is under a KMS key, none of it found
// included, as for a compaction that tombstones every file (round 2, 1);
// not for a sealed chain, nor for no chain. err is, as DataKey's,
// a HEAD that failed, S3's refusal included, or data found stored over:
// nothing shows a key then. It HEADs the compaction's own data, up to as
// many objects as a read samples, and the rest it names as above, each that
// a check of the chain didn't. Each of the rest found under a KMS key is
// judged by S3's date of it, as ownOf judges a version's own (storedOver;
// the #2638 review, round 6, 1): one stored over since the manifest of the
// version it is judged by (judgedBy) shows no key, and err wraps
// ErrDataStoredOver.
func (g *ManifestStorageGuard) CompactionKey(ctx context.Context, merged *Manifest) (object string, enc ObjectEncryption,
	unkeyed bool, err error) {
	return g.compactionKey(ctx, merged, g.headData)
}

// CompactionKeyAgain is CompactionKey with each HEAD made again, none
// answered from what the guard found before (the #2638 review, round 7, 1):
// what a writer asks just before it stores the compaction, when data may have
// been stored over since it asked CompactionKey, or since the guard judged
// the chain. dataset prune asked once before it planned and stored the
// compaction by that answer, so data stored over meanwhile under the key the
// compaction was to be stored under was judged by the key it had been under.
func (g *ManifestStorageGuard) CompactionKeyAgain(ctx context.Context, merged *Manifest) (object string,
	enc ObjectEncryption, unkeyed bool, err error) {
	return g.compactionKey(ctx, merged, g.headDataOnce)
}

// compactionKey is CompactionKey, HEADing each object the compaction names
// past its own with head.
func (g *ManifestStorageGuard) compactionKey(ctx context.Context, merged *Manifest,
	head func(context.Context, string) (string, *s3.HeadObjectOutput, error)) (object string, enc ObjectEncryption,
	unkeyed bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil || len(g.chain.versions) == 0 || g.manifestOf(ctx, g.chain.versions[0].id).encrypted {
		return "", ObjectEncryption{}, false, nil
	}
	newest := g.chain.versions[0]
	if merged == nil || merged.UploadID != newest.id {
		return "", ObjectEncryption{}, false, fmt.Errorf("the compaction given isn't one of upload %s", newest.id)
	}
	// As a read of the compaction samples its data, stored where the
	// newest version's manifest is.
	h := NewManifestStorageGuard(g.c, g.bucket, g.prefix, merged.UploadID).Trust(g.trust).TrustKeys(g.trustKeys).
		AliasResolver(g.keys).Chain(NewReadChain(g.prefix, []*Manifest{merged}, map[string]ManifestSource{
		merged.UploadID: newest.src}))
	h.since = g.since
	if h.chain == nil {
		return "", ObjectEncryption{}, false, fmt.Errorf("the compaction of upload %s isn't under prefix %q", newest.id,
			g.prefix)
	}
	h.mu.Lock()
	own, pruned := *h.ownOf(ctx, 0), h.chain.versions[0].pruned
	h.mu.Unlock()
	switch {
	case own.err != nil:
		return "", ObjectEncryption{}, false, own.err
	case own.denied != nil && !own.found:
		return "", ObjectEncryption{}, false, own.denied
	case own.found && own.enc.KMS() && !pruned:
		return own.key, own.enc, false, nil
	}
	// It vouches for nothing: each object read under a KMS key is judged by
	// the key it is stored under.
	type keyed struct {
		id, key string
		enc     ObjectEncryption
	}
	var found []keyed
	add := func(id, key string, e ObjectEncryption) {
		if !slices.ContainsFunc(found, func(k keyed) bool { return SameStoredKey(k.enc.KMSKeyID, e.KMSKeyID) }) {
			found = append(found, keyed{id: id, key: key, enc: e})
		}
	}
	if own.found && own.enc.KMS() {
		id, _ := uploadOf(g.prefix, own.key)
		add(id, own.key, own.enc) // what a read of it judges first
	}
	// The #2638 review, round 4, 1: of what the compaction names, as many
	// of each upload root's as a read samples of a version's. Each chain
	// version's own samples (ownOf) can be data a later version superseded,
	// which the compaction doesn't name and prune deletes: a dataset whose
	// later version stored every file again under another key was refused,
	// or its compaction stored under the key of the data it no longer named.
	//
	// The #2638 review, round 7, 2: an object at the prefix root (#591) is
	// of the version that names it (ownerOf), as the date of it is asked of
	// that version (judgedBy). Counted by the upload root it is under, every
	// such object of the chain shared one count, none, so a legacy chain's
	// fourth was never HEADed, under another key or not, and the error named
	// it "of upload ,".
	at := NewObjectKeys(merged, g.prefix)
	seen, per := map[string]bool{}, map[string]int{}
	for _, k := range namedObjectKeys(merged) {
		key := at.Key(k)
		id := g.ownerOf(key)
		if seen[key] || per[id] == ownSamples {
			continue
		}
		seen[key] = true
		per[id]++
		where, out, err := head(ctx, key)
		switch {
		case err == nil:
		case isNotFound(err):
			continue
		default:
			return "", ObjectEncryption{}, false, err
		}
		e := ObjectEncryption{Algorithm: string(out.ServerSideEncryption), KMSKeyID: aws.ToString(out.SSEKMSKeyId)}
		if !e.KMS() {
			continue
		}
		// The #2638 review, round 6, 1: judged as ownOf judges a version's
		// own, by S3's date of it. Junk stored under the planter's key over
		// an object CheckChain's samples never touched passed, and the
		// compaction was stored under that key, which a read of it then
		// judged the junk by.
		i := g.judgedBy(where)
		switch over, serr := g.storedOver(ctx, i, where, aws.ToTime(out.LastModified), e); {
		case serr != nil:
			return "", ObjectEncryption{}, false, serr
		case over:
			return "", ObjectEncryption{}, false, g.storedOverError(ctx, i, []string{where}, e)
		}
		add(id, where, e)
	}
	switch len(found) {
	case 0:
		// The #2697 review, round 2, 1: none found under a KMS key, none
		// found at all too.
		return "", ObjectEncryption{}, true, nil
	case 1:
		return found[0].key, found[0].enc, false, nil
	}
	names, keys := make([]string, 0, len(found)), make([]string, 0, len(found))
	for _, k := range found {
		names = append(names, fmt.Sprintf("s3://%s/%s, of upload %s, under %s", g.bucket, k.key, k.id, k.enc.KMSKeyID))
		keys = append(keys, k.enc.KMSKeyID)
	}
	return "", ObjectEncryption{}, false, &CompactionKeysError{Keys: keys, msg: fmt.Sprintf("%v: none of what it names under "+
		"upload %s's own root is under a KMS key, so a read of it judges each object under one by the key it is "+
		"stored under, and the version chain's data is under %d: %s", ErrCompactionKeys, newest.id, len(found),
		strings.Join(names, "; "))}
}

// judgedBy returns the place in the chain of the version data object key, one
// a compaction of the chain names, is judged by when its date is asked
// (storedOver): the version whose root holds it, or that names it at the
// prefix root (ownerOf). One in the root of an upload the chain has no
// version of is a pruned ancestor's, which only a compaction names (#2495):
// the chain's oldest version, as a compaction of earlier versions has no
// parent.
func (g *ManifestStorageGuard) judgedBy(key string) int {
	if i, ok := g.chain.index[g.ownerOf(key)]; ok {
		return i
	}
	return len(g.chain.versions) - 1
}
