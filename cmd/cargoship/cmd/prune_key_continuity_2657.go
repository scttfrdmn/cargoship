package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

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
// version, by its own data alone, a HEAD or two. Where that can't be seen,
// as S3 refuses a HEAD to a role without s3:GetObject on the data, or the
// data was stored over since its manifest (keyUnshown), the key its
// manifest records is taken (recordedKey): of a removed version, as what
// the kept chains must show, which only adds refusals; of a kept chain, as
// the key the flag must name for the prune to go on, which it does on the
// operator's word alone, since the record is the writer's. A key S3 reports
// no ID of, as a store may that reports SSE-KMS with none, can't be
// compared, and is taken as v0.54.0 took it. Another failed HEAD of the
// data is the run's error. A dataset none of whose manifests records a KMS
// key, and whose kept chains show none, is pruned as before, with no HEAD of
// the data it removes (the #2657 review, round 1, finding 2): one whose data
// is outside KMS, or under a bucket's default KMS key, stored without
// --kms-key-id. Only Object Lock or bucket versioning tells a planted version
// there from a genuine one.
func (t pruneTrust) keyContinuity(ctx context.Context, datasetID string, plan *manifest.PrunePlan,
	sources map[string]manifest.ManifestSource, trusted pruneDataKeys, deleting []string) error {
	type keyed struct {
		id, object string
		enc        manifest.ObjectEncryption
		// unshown says why the data's key can't be seen, which is then
		// the one its manifest records (recordedKey); "" when it is seen.
		unshown string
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
	// first, from what judgeKept's guards found, and a removed version's data
	// is HEADed only where its key can change the outcome: a kept chain is
	// open, neither vouched for nor taken as v0.54.0 took it, and a KMS key
	// is in play, which a version's manifest records or a kept chain shows.
	// A dataset whose manifests record no key and whose kept chains show none
	// makes no HEAD of removed data, as v0.54.0 made none: such a HEAD that
	// failed refused the prune of a dataset with no data under a key.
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
	recorded := false
	for _, m := range slices.Concat(plan.Keep, plan.Prune) {
		byID[m.UploadID] = m
		recorded = recorded || recordedKey(m).KMSKeyID != ""
	}
	type keptHead struct {
		m *manifest.Manifest
		c keptChain
	}
	var open []keptHead
	shown := false
	for _, m := range heads {
		c := keptChainOf(t.judged[m.UploadID].g.DataKeys(ctx), byID)
		if c.unkeyed || c.vouched(trusted) {
			continue
		}
		open = append(open, keptHead{m: m, c: c})
		shown = shown || len(c.shown) > 0
	}
	if len(open) == 0 || !recorded && !shown {
		return nil
	}
	gone := make(map[string]bool, len(deleting))
	for _, k := range deleting {
		gone[k] = true
	}
	var removed []keyed
	for _, m := range asked {
		g := manifest.NewManifestStorageGuard(t.judge.s3, t.judge.bucket, t.judge.prefix, m.UploadID).
			Chain(manifest.NewReadChain(t.judge.prefix, []*manifest.Manifest{deletedPart(m, t.judge.prefix, gone)},
				sources))
		keys := g.DataKeys(ctx)
		if len(keys) == 0 {
			continue // sealed: its key is its envelope's
		}
		d, unshown := keys[0], ""
		object, enc := d.Object, d.Enc
		switch {
		case d.Err != nil && keyUnshown(d.Err):
			// S3 refused a HEAD of its data, as it refuses one to a role
			// without s3:GetObject there, which a prune of v0.54.0 didn't
			// ask, or the data was stored over since: the version is taken
			// at the key its manifest records, as CheckChain takes it. A
			// removed version's word decides only what this check asks of
			// the versions kept.
			object, enc, unshown = "", recordedKey(m), unshownWhy(d.Err)
		case d.Err != nil:
			// Round 1, finding 2: the run's error, said as what it is.
			return fmt.Errorf("unable to prune dataset %s, so nothing was changed: a HEAD of s3://%s/%s, data of "+
				"version %s, which prune removes, failed: %w", datasetID, t.judge.bucket, d.Object, m.UploadID, d.Err)
		case !d.Found:
			continue
		}
		if enc.KMS() && enc.KMSKeyID != "" {
			removed = append(removed, keyed{id: m.UploadID, object: object, enc: enc, unshown: unshown})
		}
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
			// data's included.
			if c.shows(r.enc.KMSKeyID) {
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
		kept := keptData{id: m.UploadID}
		switch {
		case c.unshown != nil:
			kept.id, kept.key, kept.unshown = c.unshown.id, c.unshown.key, c.unshown.why
		case len(c.shown) > 0:
			kept.key, kept.object, kept.also = c.shown[0].key, c.shown[0].object, c.shown[1:]
		}
		for i, r := range others {
			refusals = append(refusals, keyContinuityRefusal(t.judge.bucket, kept, keptData{id: r.id, object: r.object,
				key: r.enc.KMSKeyID, unshown: r.unshown}, count[i]-1))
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

// deletedPart returns m as naming only the data objects of it that prune
// deletes, those at a key in gone at their key or one a read finds them at
// (the #2657 review, round 1, finding 3): data a version prune keeps names,
// as one an earlier prune compacted and stopped before its deletes names
// its pruned ancestors', is kept, and refuses nothing. m is unchanged.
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
}

// keyedObject is a KMS key and the first data object found under it.
type keyedObject struct {
	key, object string
}

// keptChain is what keyContinuity finds of a chain it keeps, from the
// guard's DataKeys of it (the #2657 review, round 1, finding 1): shown, each
// KMS key its versions' data is found under, by the first object under it,
// newest first; unkeyed, set when data was found under SSE-KMS with no key
// ID, which can't be compared and is taken as v0.54.0 took it; unshown, the
// newest version whose data's key can't be seen (keyUnshown), with the key
// its manifest records; and failed, the first other HEAD that failed.
type keptChain struct {
	shown   []keyedObject
	unkeyed bool
	unshown *unshownVersion
	failed  *manifest.VersionDataKey
}

// unshownVersion is a version whose data's key can't be seen: id, the
// version, key, the KMS key its manifest records, "" for none, and why.
type unshownVersion struct {
	id, key, why string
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

// shows reports whether key is one c's data is found under.
func (c keptChain) shows(key string) bool {
	return slices.ContainsFunc(c.shown, func(k keyedObject) bool { return encryption.SameKey(k.key, key) })
}

// vouched reports whether trusted, --trust-manifest-key, vouches for c: it
// names a key c's data is found under, or, where c's data's key can't be
// seen, the key its manifest records, or none for one that records none or
// a chain that shows no key.
func (c keptChain) vouched(trusted pruneDataKeys) bool {
	named := func(key string) bool {
		return slices.ContainsFunc(trusted.keys, func(k string) bool { return encryption.SameKey(k, key) })
	}
	switch {
	case slices.ContainsFunc(c.shown, func(k keyedObject) bool { return named(k.key) }):
		return true
	case c.unshown != nil:
		return c.unshown.key == "" && trusted.none || c.unshown.key != "" && named(c.unshown.key)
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
	if removed.unshown != "" {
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
		recorded, flag := "no KMS key", "none"
		if kept.key != "" {
			recorded, flag = "KMS key "+kept.key, shellArg(kept.key)
		}
		return fmt.Sprintf("Kept version %s's data can't be seen (%s), and its manifest records it under %s, which "+
			"whoever stored that manifest chose, as a planted version's is; %s. If version %s is genuine, pass "+
			"--trust-manifest-key %s, which vouches that the versions this prune keeps store their data under %s, "+
			"or let prune HEAD that data (s3:GetObject on it). %s. If it isn't, find out who stored it before you "+
			"prune.", kept.id, kept.unshown, recorded, removedAt, kept.id, flag, recorded, vouch)
	case kept.key == "":
		return fmt.Sprintf("Kept version %s shows no KMS key, as none of the data its chain decides is found under "+
			"one, and %s. If version %s is genuine, as after moving the dataset's data out of KMS (a full version "+
			"with no files included), pass --trust-manifest-key none, which vouches that the versions this prune "+
			"keeps store their data under no KMS key. %s. If it isn't, find out who stored it before you prune.",
			kept.id, removedAt, kept.id, vouch)
	}
	also := ""
	for _, k := range kept.also {
		also += fmt.Sprintf(", and that of a version it builds on under %s (s3://%s/%s)", k.key, bucket, k.object)
	}
	return fmt.Sprintf("Kept version %s's data is under KMS key %s (s3://%s/%s)%s, and %s. If %s is the dataset's key, "+
		"as after a key rotation (sync --force --kms-key-id naming a new key), pass --trust-manifest-key %s, which vouches "+
		"that it is. %s. If it isn't, find out who stored version %s before you prune.", kept.id, kept.key, bucket,
		kept.object, also, removedAt, kept.key, shellArg(kept.key), vouch, kept.id)
}

// pruneDataKeys is dataset prune's --trust-manifest-key (#2657): keys, the
// KMS keys a chain it keeps may show its data under, each named by its key
// ARN or key ID, as manifestKeys takes them, and none, set by the value
// "none", which vouches for a kept chain whose data is under no KMS key.
// "none", in any case, names no key: a key ID is a UUID, and an alias
// begins "alias/".
type pruneDataKeys struct {
	keys manifestKeys
	none bool
}

// String joins the keys, and "none".
func (k *pruneDataKeys) String() string {
	vals := slices.Clone([]string(k.keys))
	if k.none {
		vals = append(vals, "none")
	}
	return strings.Join(vals, ",")
}

// Type names the value in help.
func (k *pruneDataKeys) Type() string { return "key-arn|none" }

// Set adds the keys s lists, separated by commas, and "none"; none when any
// of them is neither "none" nor names one key.
func (k *pruneDataKeys) Set(s string) error {
	var keys []string
	none := false
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); strings.EqualFold(v, "none") {
			none = true
			continue
		}
		keys = append(keys, v)
	}
	if len(keys) > 0 {
		if err := k.keys.Set(strings.Join(keys, ",")); err != nil {
			return fmt.Errorf("%w, or none for data under no KMS key", err)
		}
	}
	k.none = k.none || none
	return nil
}
