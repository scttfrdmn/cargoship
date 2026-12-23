package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keyContinuity refuses the prune of dataset datasetID, before anything is
// stored or deleted, in a dry run too, when a version it removes that no
// chain it keeps builds on has data stored under a KMS key that it deletes,
// and a chain it keeps doesn't show that key: none of the data of any of its
// versions is found under it (#2657), each key its versions' data is under
// compared, not the newest's alone (the #2657 review, round 1, finding 1).
// deleting is what the prune deletes as planned, which only shrinks after:
// data a version it keeps names, as one an earlier prune compacted names its
// pruned ancestors', is kept, and refuses nothing (finding 3). Data only
// another dataset's manifest names is judged: the prune asks that manifest
// again only after its compactions (keysNotNamedBy), so a manifest planted
// to name the data, and stored over meanwhile to name nothing, would have
// taken the check's place, and a dataset that shares data with another, as
// one an earlier prune split (#1022), needs the flag. Every chain it
// keeps must show it, not one of them: a version planted at the head takes
// a --keep-last slot too. A version a kept chain builds on is judged in that
// chain (judgeKept), as after a change of key by sync --kms-key-id, whose
// compaction names its data under the old key (#1618), and isn't asked.
// trusted is --trust-manifest-key: a kept chain under a key it names is
// taken as the dataset's, as after a key rotation, and with none, one under
// no KMS key, as after a move of the dataset's data out of KMS. Its word is
// for this run alone, and never launders: it decides only whether the run
// goes on, so a compaction the run writes is stored as it is without the
// flag, as the kept chain was, and a later run judges the versions it keeps
// again.
//
// The #1505 variant of #2614: a full version planted at the head with
// s3:PutObject alone, naming no files, or one stored outside KMS, is a
// plaintext manifest that claims no key, which a read can't tell from a
// genuine one, so the guard passes it. Prune kept it, and deleted the data
// of every version below it. Data under the dataset's key shows whose the
// dataset is: a version that shows no key, or another, takes its place only
// on the operator's word.
//
// Each key is the one the data is found under (ManifestStorageGuard.DataKey),
// never the one a manifest's content records, which whoever wrote it chose:
// of a kept chain, by the guard that judged it (judgeKept), and of a removed
// version, by the data of it the prune deletes alone, a HEAD or two, made
// whatever its manifest records (the #2657 review, round 3, finding 1),
// removedHeads at once. Where that can't be seen, as S3 refuses a HEAD to a
// role without s3:GetObject on the data, or the data was stored over since
// its manifest (keyUnshown), the key its manifest records is taken
// (recordedKey): of a removed version, as what the kept chains must show,
// which only adds refusals, and so for a HEAD of its data that failed for
// any reason, which never fails the run on its own; of a kept chain, as the
// key the flag must name for the prune to go on, which it does on the
// operator's word alone, since the record is the writer's, and another
// failed HEAD of its data is the run's error. A key S3 reports no ID of, as
// a store may that reports SSE-KMS with none, can't be compared: it is left
// out of the comparison, and a kept chain that shows nothing else is taken
// as v0.54.0 took it (unkeyedOnly). A dataset whose data isn't under a KMS
// key is pruned as before: only Object Lock or bucket versioning tells a
// planted version there from a genuine one.
//
// The check assumes the data objects it HEADs aren't stored over: someone
// who may store over a version's data destroys that data without prune, as
// #1505 says. So storing over a removed version's data, outside KMS, or so
// that a HEAD reads it stored over and the key a manifest stored again
// records is taken, is outside what it guards (the #2657 review, round 4):
// prune deleting genuine data on a planted head's behalf.
//
// Without s3:GetObject on the data, S3 refuses every HEAD, and the check
// reads only the manifests' records, which anyone who may store an object
// under the prefix can rewrite: a removed version's rewritten to name no key
// gives it nothing to refuse over (the #2657 review, round 5). Refusing
// every prune that reads records alone would refuse the prunes such a role
// makes of a dataset outside KMS, which v0.54.0 made, so the run warns on w
// instead, with how many removed versions it took at their record and the
// grant that lets it see their data's keys.
func (t pruneTrust) keyContinuity(ctx context.Context, w io.Writer, datasetID string, plan *manifest.PrunePlan,
	sources map[string]manifest.ManifestSource, trusted pruneDataKeys, deleting []string) error {
	type keyed struct {
		id, object string
		enc        manifest.ObjectEncryption
		// unshown says why the data's key can't be seen, which is then
		// the one its manifest records (recordedKey); "" when it is seen.
		unshown string
		// alias is the alias the manifest records, when it records one
		// (the #2657 review, round 2): enc is under the key it names
		// now, or under the alias, as recorded, when unresolved says why
		// that can't be told (pruneKeys.recordedKeyOf).
		alias      string
		unresolved error
	}
	// The chains the prune keeps, by the newest version of each, and every
	// version in one: a version another kept version builds on is in that
	// one's chain.
	builtOn := map[string]bool{}
	for _, m := range plan.Keep {
		builtOn[m.PreviousManifestID] = true
	}
	var heads []*manifest.Manifest
	inKept := map[string]bool{}
	for _, m := range plan.Keep {
		if builtOn[m.UploadID] {
			continue
		}
		j, ok := t.judged[m.UploadID]
		if !ok {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: the version chain of kept version "+
				"%s wasn't judged", datasetID, m.UploadID)
		}
		heads = append(heads, m)
		for _, id := range j.ids {
			inKept[id] = true
		}
	}
	// The #2657 review, round 1, finding 2: the kept chains are looked at
	// first, from what judgeKept's guards found, and a removed version's
	// data is HEADed only when a kept chain is open, neither vouched for nor
	// taken as v0.54.0 took it. Round 3, finding 1: whatever the manifests
	// record, which a planter can write. A planted head naming no files, over
	// v1's and v2's manifests stored again recording no key, had prune make
	// no HEAD and delete all of their data under the dataset's key.
	var asked []*manifest.Manifest
	for _, m := range plan.Prune {
		// A version a kept chain builds on is judged in that chain, as the
		// version it builds on (judgeKept), and the compaction names what
		// of its data the chain still holds: so it is after a key change,
		// sync --kms-key-id naming a new key over a dataset under the old
		// one (#1618). Only a version no kept chain builds on has all of
		// its data deleted on the word of a chain that shows nothing of it.
		if !inKept[m.UploadID] {
			asked = append(asked, m)
		}
	}
	if len(asked) == 0 {
		return nil
	}
	byID := map[string]*manifest.Manifest{}
	for _, m := range slices.Concat(plan.Keep, plan.Prune) {
		byID[m.UploadID] = m
	}
	type keptHead struct {
		m *manifest.Manifest
		c keptChain
	}
	var open []keptHead
	for _, m := range heads {
		c := keptChainOf(t.judged[m.UploadID].g.DataKeys(ctx), byID)
		if u := c.unshown; u != nil && u.key != "" {
			// Round 2, finding 1: a recorded alias, compared and named
			// by the key it points at now.
			u.arn, u.unresolved = t.keys.recordedKeyOf(ctx, u.key)
		}
		if c.unkeyedOnly() || c.vouched(trusted) {
			continue
		}
		open = append(open, keptHead{m: m, c: c})
	}
	if len(open) == 0 {
		return nil
	}
	var removed []keyed
	// The #2657 review, round 5, 1: how many removed versions were taken
	// at their record, and why the first was.
	recorded, why := 0, ""
	for i, ds := range t.removedDataKeys(ctx, asked, sources, deleting) {
		m := asked[i]
		took := false // its record, taken once
		for _, d := range ds {
			if d == nil {
				continue // sealed: its key is its envelope's
			}
			unshown := ""
			object, enc := d.Object, d.Enc
			switch {
			case d.Err != nil && took:
				continue
			case d.Err != nil:
				// S3 refused a HEAD of its data, as it refuses one to a
				// role without s3:GetObject there, which a prune of
				// v0.54.0 didn't ask, or the data was stored over since,
				// or the HEAD failed otherwise (round 3, finding 1): the
				// version is taken at the key its manifest records, as
				// CheckChain takes it. A removed version's word decides
				// only what this check asks of the versions kept, and a
				// planter can't make S3 fail a HEAD.
				object, enc, unshown, took = "", recordedKey(m), removedUnshownWhy(d.Err), true
				if recorded++; recorded == 1 {
					why = unshown
				}
			case !d.Found:
				continue
			}
			if !enc.KMS() || enc.KMSKeyID == "" {
				continue
			}
			r := keyed{id: m.UploadID, object: object, enc: enc, unshown: unshown}
			if unshown != "" && !encryption.NamesOneKey(enc.KMSKeyID) {
				// Round 2, finding 2: an alias, as sync --kms-key-id
				// records one as typed, compared by the key it points at
				// now. SameKey never matches an alias with the key ARN S3
				// reports.
				var arn string
				r.alias = enc.KMSKeyID
				if arn, r.unresolved = t.keys.recordedKeyOf(ctx, r.alias); arn != "" {
					r.enc.KMSKeyID = arn
				}
			}
			// Round 6: a version whose data in two roots is under one key
			// is counted once under it.
			if slices.ContainsFunc(removed, func(o keyed) bool {
				return o.id == r.id && encryption.SameKey(o.enc.KMSKeyID, r.enc.KMSKeyID)
			}) {
				continue
			}
			removed = append(removed, r)
		}
	}
	if recorded > 0 {
		_, _ = fmt.Fprintf(w, "Warning: prune couldn't see the KMS key the data of %d version(s) it removes is stored "+
			"under (the first: %s), so it took the key each one's manifest records, which anyone who may store an "+
			"object under the prefix can rewrite (#2657). Grant s3:GetObject on the dataset's data for prune to see "+
			"the keys its data is stored under.\n", recorded, why)
	}
	if len(removed) == 0 {
		return nil
	}
	var refusals []string
	for _, h := range open {
		m, c := h.m, h.c
		// Each key the removed versions' data is under that the chain
		// doesn't show, by the first of them under it, and how many are.
		var others []keyed
		count := map[int]int{}
		for _, r := range removed {
			// A key only recorded shows nothing, the same as the removed
			// data's included. An alias that can't be resolved can't be
			// compared with the keys the chain shows: --trust-manifest-key
			// naming it as recorded takes it as one of them (round 2).
			if c.shows(r.enc.KMSKeyID) || r.unresolved != nil && len(c.shown) > 0 && trusted.namesAlias(r.alias) {
				continue
			}
			i := slices.IndexFunc(others, func(o keyed) bool { return encryption.SameKey(o.enc.KMSKeyID, r.enc.KMSKeyID) })
			if i < 0 {
				i = len(others)
				others = append(others, r)
			}
			count[i]++
		}
		if len(others) == 0 {
			continue
		}
		if c.failed != nil {
			return fmt.Errorf("unable to prune dataset %s, so nothing was changed: a HEAD of s3://%s/%s, data of "+
				"version %s, which kept version %s's chain holds, failed: %w", datasetID, t.judge.bucket,
				c.failed.Object, c.failed.ID, m.UploadID, c.failed.Err)
		}
		kept := keptDataOf(m.UploadID, c)
		for i, r := range others {
			refusals = append(refusals, keyContinuityRefusal(t.judge.bucket, kept, keptData{id: r.id, object: r.object,
				key: r.enc.KMSKeyID, unshown: r.unshown, alias: r.alias, unresolved: r.unresolved}, count[i]-1))
		}
	}
	if len(refusals) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: it would delete data under a KMS key "+
		"that the versions it keeps don't show (#2657). Someone who may store an object under the prefix, but not "+
		"use the key, can plant a version, naming no files, or files outside KMS, that prune keeps and whose word "+
		"deletes the data of every version below it. %s", datasetID, strings.Join(refusals, " "))
}

// removedHeads is how many removed versions' data keyContinuity HEADs at
// once (the #2657 review, round 3, finding 1).
const removedHeads = 16

// removedDataKeys returns, for each of asked, the versions a prune removes
// that no chain it keeps builds on, read with sources, the key S3 reports
// the first of the data of it the prune deletes (deleting) in each upload
// root is stored under (deletedParts; manifest.ManifestStorageGuard.DataKeys),
// nil for a sealed version, whose key is its envelope's. removedHeads parts
// are asked at once, each by its own guard.
func (t pruneTrust) removedDataKeys(ctx context.Context, asked []*manifest.Manifest,
	sources map[string]manifest.ManifestSource, deleting []string) [][]*manifest.VersionDataKey {
	gone := make(map[string]bool, len(deleting))
	for _, k := range deleting {
		gone[k] = true
	}
	out := make([][]*manifest.VersionDataKey, len(asked))
	sem := make(chan struct{}, removedHeads)
	var wg sync.WaitGroup
	for i, m := range asked {
		parts := deletedParts(m, t.judge.prefix, gone)
		out[i] = make([]*manifest.VersionDataKey, len(parts))
		for j, part := range parts {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() {
					<-sem
					wg.Done()
				}()
				g := manifest.NewManifestStorageGuard(t.judge.s3, t.judge.bucket, t.judge.prefix, m.UploadID).
					Chain(manifest.NewReadChain(t.judge.prefix, []*manifest.Manifest{part}, sources))
				if keys := g.DataKeys(ctx); len(keys) > 0 {
					out[i][j] = &keys[0]
				}
			}()
		}
	}
	wg.Wait()
	return out
}

// removedUnshownWhy says why err, a failed HEAD of a removed version's data,
// leaves the key of that data unseen.
func removedUnshownWhy(err error) string {
	if keyUnshown(err) {
		return unshownWhy(err)
	}
	return fmt.Sprintf("a HEAD of its data failed: %v", err)
}

// deletedPart returns m as naming only the data objects of it that prune
// deletes, those at a key in gone at their key or one a read finds them at
// (the #2657 review, round 1, finding 3): data a version prune keeps names,
// as one an earlier prune compacted and stopped before its deletes names
// its pruned ancestors', is kept, and refuses nothing. m is unchanged. Its
// chunks' and files' keys are all the guard samples of a version's data
// (namedObjectKeys, pinned by TestNewReadChain_SamplesOnlyChunkAndFileKeys):
// what its Shards[].ChunkKeys, or a file's OriginalS3Key or RebalancedFrom,
// records is HEADed by none, so the copy keeps them as they are (round 4,
// finding 3).
func deletedPart(m *manifest.Manifest, prefix string, gone map[string]bool) *manifest.Manifest {
	at := manifest.NewObjectKeys(m, prefix)
	deleted := func(k string) bool {
		key := at.Key(k)
		return gone[key] || slices.ContainsFunc(at.Alternates(key), func(a string) bool { return gone[a] })
	}
	c := *m
	c.Chunks = slices.DeleteFunc(slices.Clone(m.Chunks), func(e manifest.ChunkEntry) bool {
		return e.S3Key != "" && !deleted(e.S3Key)
	})
	c.Files = slices.DeleteFunc(slices.Clone(m.Files), func(e manifest.FileEntry) bool {
		return e.S3Key != "" && !deleted(e.S3Key)
	})
	return &c
}

// deletedParts returns deletedPart(m, prefix, gone) split by the upload root
// each data object of it is in (uploadRootIn; "" for none), in the order
// the roots first come, each a copy of m naming its objects in one root
// and the entries that name none: a one-version chain's guard HEADs a
// version's own data alone, where it names any, so the data it names in
// another version's root, as one prune compacted names its pruned
// ancestors', which the prune deletes with it, was HEADed by none (the
// #2657 review, round 6). A version under one key with v2 over it under
// another, compacted, named v1's data under K1 and its own under K2, and a
// prune keeping a full version under K2 deleted the data under K1 on its
// word. The data of one root is one upload's, stored under one key.
func deletedParts(m *manifest.Manifest, prefix string, gone map[string]bool) []*manifest.Manifest {
	part := deletedPart(m, prefix, gone)
	at := manifest.NewObjectKeys(m, prefix)
	var roots []string
	chunks, files := map[string][]manifest.ChunkEntry{}, map[string][]manifest.FileEntry{}
	var unnamedChunks []manifest.ChunkEntry
	var unnamedFiles []manifest.FileEntry
	rootOf := func(k string) string {
		r := uploadRootIn(at.Key(k))
		if _, ok := chunks[r]; !ok {
			if _, ok := files[r]; !ok {
				roots = append(roots, r)
			}
		}
		return r
	}
	for _, e := range part.Chunks {
		if e.S3Key == "" {
			unnamedChunks = append(unnamedChunks, e)
			continue
		}
		r := rootOf(e.S3Key)
		chunks[r] = append(chunks[r], e)
	}
	for _, e := range part.Files {
		if e.S3Key == "" {
			unnamedFiles = append(unnamedFiles, e)
			continue
		}
		r := rootOf(e.S3Key)
		files[r] = append(files[r], e)
	}
	if len(roots) < 2 {
		return []*manifest.Manifest{part}
	}
	parts := make([]*manifest.Manifest, len(roots))
	for i, r := range roots {
		c := *part
		c.Chunks = slices.Concat(unnamedChunks, chunks[r])
		c.Files = slices.Concat(unnamedFiles, files[r])
		parts[i] = &c
	}
	return parts
}

// keptDataOf returns the keptData that keyContinuity's refusal of c, the
// chain of kept version id, names: the newest version of it whose data's
// key can't be seen, with the key its manifest records, or the first key c
// shows. Round 4, finding 1: a version that records none, in a chain that
// shows a key, is refused by that key, as none doesn't vouch for that chain.
// Its vouch vouches for c (round 5, 2).
func keptDataOf(id string, c keptChain) keptData {
	kept := keptData{id: id}
	switch {
	case c.unshown != nil && (c.unshown.key != "" || len(c.shown) == 0):
		u := c.unshown
		kept.id, kept.key, kept.unshown, kept.unresolved = u.id, u.key, u.why, u.unresolved
		if u.key != "" && !encryption.NamesOneKey(u.key) {
			kept.alias = u.key
			if u.arn != "" {
				kept.key = u.arn
			}
		}
	case len(c.shown) > 0:
		kept.key, kept.object, kept.also = c.shown[0].key, c.shown[0].object, c.shown[1:]
	}
	return kept
}

// vouch is the value of --trust-manifest-key that keyContinuityRefusal
// names for k, a kept version's data, unquoted: its key, the alias as
// recorded where that can't be resolved, or none for no key.
func (k keptData) vouch() string {
	if k.key == "" {
		return "none"
	}
	return k.key
}

// keptData is the data of a version keyContinuity judges, as found: id,
// the version; object, the first data object of it found under a KMS key,
// in the bucket, "" for none; key, that KMS key, "" for none; and unshown,
// why which key it is under can't be seen, when key is the one its manifest
// records (recordedKey), "" when it is seen.
type keptData struct {
	id, object, key, unshown string
	// also are the other keys a kept chain's data is found under, older
	// versions' (the #2657 review, round 1, finding 1).
	also []keyedObject
	// alias is the alias the manifest records, when key is the one it
	// records and it records one (the #2657 review, round 2): key is then
	// the key it points at now, or the alias itself when unresolved says
	// why that can't be told (pruneKeys.recordedKeyOf).
	alias      string
	unresolved error
}

// keyedObject is a KMS key and the first data object found under it.
type keyedObject struct {
	key, object string
}

// keptChain is what keyContinuity finds of a chain it keeps, from the
// guard's DataKeys of it (the #2657 review, round 1, finding 1): shown, each
// KMS key its versions' data is found under, by the first object under it,
// newest first; unkeyed, set when data was found under SSE-KMS with no key
// ID, which can't be compared and is left out (unkeyedOnly); unshown, the
// newest version whose data's key can't be seen (keyUnshown), with the key
// its manifest records; and failed, the first other HEAD that failed.
type keptChain struct {
	shown   []keyedObject
	unkeyed bool
	unshown *unshownVersion
	failed  *manifest.VersionDataKey
}

// unshownVersion is a version whose data's key can't be seen: id, the
// version, key, the KMS key its manifest records, "" for none, and why;
// and arn, the key that names (key itself when it names one key, and for an
// alias, as sync --kms-key-id records one, the key it points at now, "" when
// unresolved says why that can't be told: the #2657 review, round 2).
type unshownVersion struct {
	id, key, why string
	arn          string
	unresolved   error
}

// keptChainOf returns the keptChain of the DataKeys of a chain, whose
// versions' manifests byID holds.
func keptChainOf(keys []manifest.VersionDataKey, byID map[string]*manifest.Manifest) keptChain {
	var c keptChain
	for i, d := range keys {
		switch {
		case d.Err != nil && keyUnshown(d.Err):
			if c.unshown == nil {
				rec := manifest.ObjectEncryption{}
				if m := byID[d.ID]; m != nil {
					rec = recordedKey(m)
				}
				c.unshown = &unshownVersion{id: d.ID, key: rec.KMSKeyID, why: unshownWhy(d.Err)}
				if encryption.NamesOneKey(rec.KMSKeyID) {
					c.unshown.arn = rec.KMSKeyID
				}
			}
		case d.Err != nil:
			if c.failed == nil {
				c.failed = &keys[i]
			}
		case d.Found && d.Enc.KMS() && d.Enc.KMSKeyID == "":
			c.unkeyed = true
		case d.Found && d.Enc.KMS():
			if !c.shows(d.Enc.KMSKeyID) {
				c.shown = append(c.shown, keyedObject{key: d.Enc.KMSKeyID, object: d.Object})
			}
		}
	}
	return c
}

// unkeyedOnly reports whether c is taken as v0.54.0 took it: its data is
// found under SSE-KMS with no key ID, which can't be compared, and it shows
// nothing else. One such object, as a plant's dummy file on a store that
// omits the ID, skipped the check of a chain that showed another key (the
// #2657 review, round 4, finding 2): such data is left out of the
// comparison, and the rest of the chain compared.
func (c keptChain) unkeyedOnly() bool {
	return c.unkeyed && len(c.shown) == 0 && c.unshown == nil && c.failed == nil
}

// shows reports whether key is one c's data is found under.
func (c keptChain) shows(key string) bool {
	return slices.ContainsFunc(c.shown, func(k keyedObject) bool { return encryption.SameKey(k.key, key) })
}

// vouched reports whether trusted, --trust-manifest-key, vouches for c: it
// names a key c's data is found under; or, where a version's data's key
// can't be seen, the key its manifest records, as that version's data found
// under that key would need no flag (the #2657 review, round 5, 2); or it
// is none, and c shows no key and had no HEAD fail, a version that records
// none whose data's key can't be seen included. none vouched for a chain
// with such a version whatever else it showed (round 4, finding 1), so a
// version planted under another key over one that records none had prune
// delete data under the dataset's key on a word for no key: for a chain
// that shows a key, none vouches for nothing. A recorded alias is vouched
// for by the key it points at now (unshownVersion.arn), or by the alias
// itself, as recorded (round 2). keyContinuityRefusal names a value that
// vouches: the recorded key, or with none recorded, the key c shows.
func (c keptChain) vouched(trusted pruneDataKeys) bool {
	named := trusted.namesKey
	switch {
	case slices.ContainsFunc(c.shown, func(k keyedObject) bool { return named(k.key) }):
		return true
	case c.unshown != nil && c.unshown.key != "":
		return trusted.namesAlias(c.unshown.key) || c.unshown.arn != "" && named(c.unshown.arn)
	}
	return len(c.shown) == 0 && c.failed == nil && trusted.none
}

// recordedKey returns how m's manifest records its data stored: under the
// KMS key it records (data_kms_key_id), or under none.
func recordedKey(m *manifest.Manifest) manifest.ObjectEncryption {
	if m.Encryption != nil && m.Encryption.DataKMSKeyID != "" {
		return manifest.ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: m.Encryption.DataKMSKeyID}
	}
	return manifest.ObjectEncryption{}
}

// unshownWhy says why err, which keyUnshown reports, leaves the key of a
// version's data unseen.
func unshownWhy(err error) string {
	if manifest.IsAccessDenied(err) {
		return "S3 refused a HEAD of its data"
	}
	return "its data was stored over since its manifest"
}

// keyContinuityRefusal says why keyContinuity refuses kept, a version it
// keeps, in bucket, over removed, a version it removes whose data is under
// a KMS key, as is that of more other versions it removes.
func keyContinuityRefusal(bucket string, kept, removed keptData, more int) string {
	removedAt := fmt.Sprintf("the data of version %s, which prune removes, is under KMS key %s (s3://%s/%s)",
		removed.id, removed.key, bucket, removed.object)
	switch {
	case removed.unshown != "" && removed.alias != "" && removed.unresolved == nil:
		removedAt = fmt.Sprintf("the data of version %s, which prune removes, is under KMS key %s, as its manifest "+
			"records it by the alias %s, which names that key now (%s)", removed.id, removed.key, removed.alias,
			removed.unshown)
	case removed.unshown != "":
		removedAt = fmt.Sprintf("the data of version %s, which prune removes, is under KMS key %s, as its manifest "+
			"records (%s)", removed.id, removed.key, removed.unshown)
	}
	if more > 0 {
		removedAt += fmt.Sprintf(", as is that of %d more", more)
	}
	const vouch = "That vouch is for this run alone and never launders: the run stores nothing differently for it, " +
		"a compaction it writes is stored as the kept chain was, and a later run judges the versions it keeps again"
	switch {
	case kept.unshown != "":
		recorded, flag, resolve := "no KMS key", shellArg(kept.vouch()), ""
		switch {
		case kept.alias != "" && kept.unresolved == nil:
			recorded = fmt.Sprintf("KMS key %s (now %s)", kept.alias, kept.key)
		case kept.alias != "":
			recorded = "KMS key " + kept.alias
			resolve = aliasUnresolved(kept.alias, kept.unresolved, "name the key it points at") +
				fmt.Sprintf(" --trust-manifest-key %s vouches for the alias %s.", flag, asRecorded)
		case kept.key != "":
			recorded = "KMS key " + kept.key
		}
		return fmt.Sprintf("Kept version %s's data can't be seen (%s), and its manifest records it under %s, which "+
			"whoever stored that manifest chose, as a planted version's is; %s. If version %s is genuine, pass "+
			"--trust-manifest-key %s, which vouches that the versions this prune keeps store their data under %s, "+
			"or let prune HEAD that data (s3:GetObject on it). %s. If it isn't, find out who stored it before you "+
			"prune.%s", kept.id, kept.unshown, recorded, removedAt, kept.id, flag, recorded, vouch, resolve)
	case kept.key == "":
		return fmt.Sprintf("Kept version %s shows no KMS key, as none of the data its chain decides is found under "+
			"one, and %s. If version %s is genuine, as after moving the dataset's data out of KMS (a full version "+
			"with no files included), pass --trust-manifest-key %s, which vouches that the versions this prune "+
			"keeps store their data under no KMS key. %s. If it isn't, find out who stored it before you prune.",
			kept.id, removedAt, kept.id, shellArg(kept.vouch()), vouch)
	}
	also := ""
	for _, k := range kept.also {
		also += fmt.Sprintf(", and that of a version it builds on under %s (s3://%s/%s)", k.key, bucket, k.object)
	}
	resolve := ""
	if removed.unresolved != nil {
		resolve = aliasUnresolved(removed.alias, removed.unresolved, "compare it with the keys the kept versions show "+
			"itself") + fmt.Sprintf(" If it names the kept versions' key, pass --trust-manifest-key %s instead, which "+
			"vouches for the alias %s.", shellArg(removed.alias), asRecorded)
	}
	return fmt.Sprintf("Kept version %s's data is under KMS key %s (s3://%s/%s)%s, and %s. If %s is the dataset's key, "+
		"as after a key rotation (sync --force --kms-key-id naming a new key), pass --trust-manifest-key %s, which vouches "+
		"that it is. %s. If it isn't, find out who stored version %s before you prune.%s", kept.id, kept.key, bucket,
		kept.object, also, removedAt, kept.key, shellArg(kept.vouch()), vouch, kept.id, resolve)
}

// aliasUnresolved says that alias, which a manifest records its data under,
// can't be resolved, for why (pruneKeys.recordedKeyOf), and that granting
// kms:DescribeKey on it lets prune do what (the #2657 review, round 2).
func aliasUnresolved(alias string, why error, what string) string {
	return fmt.Sprintf(" The alias %s can't be resolved (kms:DescribeKey on it: %v): granting kms:DescribeKey on it "+
		"lets prune %s.", alias, why, what)
}

// asRecorded is what --trust-manifest-key naming an alias vouches for.
const asRecorded = "as the manifest records it, not for the key it points at today"

// pruneDataKeys is dataset prune's --trust-manifest-key (#2657): keys, the
// KMS keys a chain it keeps may show its data under, each named by its key
// ARN or key ID, as manifestKeys takes them, and none, set by the value
// "none", which vouches for a kept chain whose data is under no KMS key.
// "none", in any case, names no key: a key ID is a UUID, and an alias
// begins "alias/".
type pruneDataKeys struct {
	keys manifestKeys
	none bool
	// aliases are the aliases it names, each "alias/" and a name (the #2657
	// review, round 2), or an alias ARN, arn:...:alias/<name> (round 3,
	// finding 2): one vouches for an alias a manifest records its data
	// under, exactly as recorded, not for the key it points at today, which
	// a prune resolves only by kms:DescribeKey (pruneKeys.recordedKeyOf).
	aliases []string
}

// String joins the keys, the aliases, and "none".
func (k *pruneDataKeys) String() string {
	vals := slices.Concat([]string(k.keys), k.aliases)
	if k.none {
		vals = append(vals, "none")
	}
	return strings.Join(vals, ",")
}

// namesKey reports whether k names key, a KMS key ID or ARN S3 reports, as
// encryption.SameKey compares keys.
func (k pruneDataKeys) namesKey(key string) bool {
	return slices.ContainsFunc(k.keys, func(n string) bool { return encryption.SameKey(n, key) })
}

// namesAlias reports whether k names alias, an alias a manifest records,
// exactly as recorded.
func (k pruneDataKeys) namesAlias(alias string) bool {
	return alias != "" && slices.Contains(k.aliases, alias)
}

// Type names the value in help.
func (k *pruneDataKeys) Type() string { return "key-arn|alias|none" }

// namesAnAlias reports whether v names a KMS alias: "alias/<name>", or an
// alias ARN, "arn:...:alias/<name>", as sync --kms-key-id records either as
// typed (the #2657 review, round 3, finding 2).
func namesAnAlias(v string) bool {
	const a = "alias/"
	if name, ok := strings.CutPrefix(v, a); ok {
		return name != ""
	}
	i := strings.Index(v, ":"+a)
	return strings.HasPrefix(v, "arn:") && i >= 0 && len(v) > i+1+len(a)
}

// Set adds the keys s lists, separated by commas, the aliases, and "none";
// none when any of them is neither "none", nor an alias, nor names one key.
func (k *pruneDataKeys) Set(s string) error {
	var keys, aliases []string
	none := false
	for _, v := range strings.Split(s, ",") {
		switch v = strings.TrimSpace(v); {
		case strings.EqualFold(v, "none"):
			none = true
		case namesAnAlias(v):
			aliases = append(aliases, v)
		default:
			keys = append(keys, v)
		}
	}
	if len(keys) > 0 {
		if err := k.keys.Set(strings.Join(keys, ",")); err != nil {
			return fmt.Errorf("%w, or the alias a manifest records, or none for data under no KMS key", err)
		}
	}
	k.none = k.none || none
	k.aliases = append(k.aliases, aliases...)
	return nil
}
