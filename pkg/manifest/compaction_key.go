package manifest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// ErrCompactionKeys is wrapped by CompactionKey's error when the data of the
// chain is under more than one KMS key, and its compaction would vouch for
// none of it (#2638 review).
var ErrCompactionKeys = errors.New("its compaction would vouch for none of the data it names, which is under more than one KMS key")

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
// more than one, err wraps ErrCompactionKeys and names them. DataKey alone,
// the newest version's key, stored the compaction of a deletion-only version
// over data under K1 and K2 under K2, and a read of it refused the data under
// K1. That data is what the compaction names, as many objects of each upload
// root as a read samples of a version, not each version's own (the #2638
// review, round 4): a later version may have superseded those, which the
// compaction doesn't name and prune deletes.
//
// object is "" when none of the data found is under a KMS key, and for a
// chain whose newest version is sealed, as DataKey's. err is, as DataKey's,
// a HEAD that failed, S3's refusal included, or data found stored over:
// nothing shows a key then. It HEADs the compaction's own data, up to as
// many objects as a read samples, and the rest it names as above, each that
// a check of the chain didn't.
func (g *ManifestStorageGuard) CompactionKey(ctx context.Context, merged *Manifest) (object string, enc ObjectEncryption,
	err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.chain == nil || len(g.chain.versions) == 0 || g.manifestOf(ctx, g.chain.versions[0].id).encrypted {
		return "", ObjectEncryption{}, nil
	}
	newest := g.chain.versions[0]
	if merged == nil || merged.UploadID != newest.id {
		return "", ObjectEncryption{}, fmt.Errorf("the compaction given isn't one of upload %s", newest.id)
	}
	// As a read of the compaction samples its data, stored where the
	// newest version's manifest is.
	h := NewManifestStorageGuard(g.c, g.bucket, g.prefix, merged.UploadID).Trust(g.trust).TrustKeys(g.trustKeys).
		AliasResolver(g.keys).Chain(NewReadChain(g.prefix, []*Manifest{merged}, map[string]ManifestSource{
		merged.UploadID: newest.src}))
	h.since = g.since
	if h.chain == nil {
		return "", ObjectEncryption{}, fmt.Errorf("the compaction of upload %s isn't under prefix %q", newest.id, g.prefix)
	}
	h.mu.Lock()
	own, pruned := *h.ownOf(ctx, 0), h.chain.versions[0].pruned
	h.mu.Unlock()
	switch {
	case own.err != nil:
		return "", ObjectEncryption{}, own.err
	case own.denied != nil && !own.found:
		return "", ObjectEncryption{}, own.denied
	case own.found && own.enc.KMS() && !pruned:
		return own.key, own.enc, nil
	}
	// It vouches for nothing: each object read under a KMS key is judged by
	// the key it is stored under.
	type keyed struct {
		id, key string
		enc     ObjectEncryption
	}
	var found []keyed
	add := func(id, key string, e ObjectEncryption) {
		if !slices.ContainsFunc(found, func(k keyed) bool {
			return encryption.SameKey(k.enc.KMSKeyID, e.KMSKeyID) || k.enc.KMSKeyID == "" && e.KMSKeyID == ""
		}) {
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
	at := NewObjectKeys(merged, g.prefix)
	seen, per := map[string]bool{}, map[string]int{}
	for _, k := range namedObjectKeys(merged) {
		key := at.Key(k)
		id, _ := uploadOf(g.prefix, key)
		if seen[key] || per[id] == ownSamples {
			continue
		}
		seen[key] = true
		per[id]++
		found, out, err := g.headData(ctx, key)
		switch {
		case err == nil:
			if e := (ObjectEncryption{Algorithm: string(out.ServerSideEncryption),
				KMSKeyID: aws.ToString(out.SSEKMSKeyId)}); e.KMS() {
				add(id, found, e)
			}
		case isNotFound(err):
		default:
			return "", ObjectEncryption{}, err
		}
	}
	switch len(found) {
	case 0:
		return "", ObjectEncryption{}, nil
	case 1:
		return found[0].key, found[0].enc, nil
	}
	names := make([]string, 0, len(found))
	for _, k := range found {
		names = append(names, fmt.Sprintf("s3://%s/%s, of upload %s, under %s", g.bucket, k.key, k.id, k.enc.KMSKeyID))
	}
	return "", ObjectEncryption{}, fmt.Errorf("%w: none of what it names under upload %s's own root is under a KMS key, "+
		"so a read of it judges each object under one by the key it is stored under, and the version chain's data is "+
		"under %d: %s", ErrCompactionKeys, newest.id, len(found), strings.Join(names, "; "))
}
