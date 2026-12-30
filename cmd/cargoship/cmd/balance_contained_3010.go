package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceContainedIssue is the issue a balance's refusal of an object that
// isn't its upload's names.
const balanceContainedIssue = "https://github.com/scttfrdmn/cargoship/issues/3010"

// balanceOwnRoots returns the roots a balance of upload m, read under
// prefix, takes as that upload's own: its upload roots there, in either
// spelling (uploadRoots), and, for one a release before v0.44.0 stored
// rooted, its rooted roots (manifest.RootedUploadRoots). Every chunk an
// upload, a sync or a balance stores is in one of them (#3010).
func balanceOwnRoots(prefix string, m *manifest.Manifest) []string {
	return append(uploadRoots(prefix, m.UploadID), manifest.RootedUploadRoots(m)...)
}

// balanceTakenKeys returns, sorted, each once, the keys of the chunks of m
// that a balance takes as its upload's own (manifest.EntryOwners.Own),
// resolved as the balance resolves them (manifest.ResolveObjectKey): those
// it moves files out of, and deletes once it vacates them. A file is moved
// only out of a chunk whose entry has its key, so a direct upload's files,
// which no chunk holds, are none.
func balanceTakenKeys(m *manifest.Manifest) []string {
	owners := manifest.NewEntryOwners(m)
	seen := map[string]bool{}
	for i := range m.Chunks {
		if k := m.Chunks[i].S3Key; k != "" && owners.Own(k) {
			seen[manifest.ResolveObjectKey(m.Prefix, m.Bucket, k)] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// balanceChunk is a chunk a balance takes as its upload's own
// (balanceTakenKeys): its key, and each key a balance may read it at, and
// delete it at once it vacates it (the #3010 review, round 2, 3): that key,
// then its alternates (manifest.ObjectKeys.Alternates), its pre-#1012
// slashed twin, its key before #1637 and its rooted twin, as
// pipeline.InspectSourceChunks and the move read it when S3 doesn't hold it
// at its key.
type balanceChunk struct {
	key string
	at  []string
}

// balanceReadKeys returns the chunks of m a balance takes, with the keys it
// may read each at, as the balance resolves them (pipeline's chunkKeys).
func balanceReadKeys(m *manifest.Manifest) []balanceChunk {
	keys := manifest.NewObjectKeys(m, m.Prefix)
	var out []balanceChunk
	for _, k := range balanceTakenKeys(m) {
		out = append(out, balanceChunk{key: k, at: append([]string{k}, keys.Alternates(k)...)})
	}
	return out
}

// ownRootOf returns the longest of own that key is under, "" for none.
func ownRootOf(own []string, key string) string {
	root := ""
	for _, o := range own {
		if strings.HasPrefix(key, o) && len(o) > len(root) {
			root = o
		}
	}
	return root
}

// counterpartRoot returns the upload root at at, a key a balance may read
// the chunk whose key is key at, that is to at what root, the upload's own
// root key is in, is to key: under the prefix "uploads", the bucket root's
// uploads/<id>/ for the key before #1637 of uploads/uploads/<id>/shard-0/…,
// where the same upload copied to the bucket root stores its objects. It is
// "" when at has no such root.
func counterpartRoot(root, key, at string) string {
	r, ok := strings.CutSuffix(at, strings.TrimPrefix(key, root))
	if !ok || !slices.Contains(manifest.UploadRootsOf(at), r) {
		return ""
	}
	return r
}

// balanceForeignKey is a chunk a manifest names as its upload's own that a
// balance refuses to move files out of, and why (chunkReadCheck.check).
type balanceForeignKey struct {
	key string
	// at is the other key a balance may read it at that is another
	// upload's, "" when that is its key.
	at string
	// held is the root of another upload, whose manifest is stored there,
	// that it is in; "" for none.
	held string
	// nested is the upload root nested in the upload's own that it is in,
	// or beside, that holds what CargoShip writes in an upload's root, with
	// or without a manifest yet (nestedUploads); nil for none.
	nested *nestedTouch
	// counterpart is what the upload root outside the upload's own that at
	// is in (counterpartRoot) holds, when it holds what CargoShip writes in
	// an upload's root other than the chunks the manifest names, or anything
	// at a key no CargoShip run writes there (#3079); nil for none.
	counterpart *counterpartMark
}

// counterpartMark is what a counterpart root holds that refuses a balance
// that reads a chunk in it (chunkReadCheck.mark): each object CargoShip
// writes in an upload's root, other than a key the manifest's chunks may be
// read at, and each multipart upload. The #3010 review, round 4, 1: each may
// be the upload's own leftover, which a balance can't tell from another
// upload's under the same ID, so the refusal names each, with how to check
// it and how to remove it.
//
// Round 5, 1: only what a balance writes there may be a leftover, a chunk
// under shard-N/ or a multipart upload of one (chunks, multiparts). What
// else marks it, a file under files/ or a manifest, or a multipart upload
// of one (others, otherUploads), no balance writes, and an upload does:
// that is another upload's. Round 6: a multipart upload counts as an object
// at its key does (counterpartKind), and reads is the keys there the
// manifest's chunks may be read at, which the refusal names to keep. Round
// 7: what is another upload's is so whether the manifest reads a chunk at
// it or not, and a multipart upload at a key it reads one at is another
// upload's too, so no key is both a possible leftover and one to keep.
//
// #3079, 2: an object or a multipart upload at a key no CargoShip run writes
// in an upload's root, outside shard-N/, files/ and its manifests (unknown,
// unknownUploads), refused nothing, though something else stored it there
// and may keep data in it. It refuses outright, as another upload's does,
// erring safe, even at a key the manifest reads a chunk at: only a chunk's
// relative key, under shard-N/, has a key before #1637 that a balance reads
// in such a root. Its review, round 2: only a key exactly as a run writes a
// chunk is one (counterpartChunkKind), and one that can't be shown on one
// line as it is refuses outright too (lineSafe); of multipart uploads, only
// one of a balance's chunk, shard-N/chunk-rebalance-M, may be a leftover,
// as no balance writes an upload's.
type counterpartMark struct {
	root                                     string
	chunks, others, unknown, reads           []string
	multiparts, otherUploads, unknownUploads []counterpartUpload
}

// counterpartUpload is a multipart upload in a counterpart root: its key and
// its upload ID.
type counterpartUpload struct{ key, id string }

// counterpartKind is what an object, or a multipart upload, in a
// counterpart root is to a balance that reads a chunk there
// (counterpartKindOf).
type counterpartKind int

const (
	// counterpartUnknown is at a key no CargoShip run writes in an upload's
	// root, which the #3010 review, round 6, 2, had refuse nothing, and which
	// refuses outright since #3079; or at a key, or with an upload ID, that
	// can't be shown on one line as it is (lineSafe), which refuses outright
	// too (the #3079 review, round 2, 2).
	counterpartUnknown counterpartKind = iota
	// counterpartAnother is what an upload writes there and no balance does,
	// a file under files/ or a manifest: another upload's.
	counterpartAnother
	// counterpartUploadChunk is a chunk an upload writes, shard-N/chunk-M.
	counterpartUploadChunk
	// counterpartBalanceChunk is a chunk a balance writes,
	// shard-N/chunk-rebalance-M.
	counterpartBalanceChunk
)

// counterpartKindOf returns what the object, or the multipart upload, at
// key, rel in its counterpart root, is to a balance that reads a chunk
// there. The #3079 review, round 2, 1: every key under a shard- directory
// was a chunk, each a possible leftover, as shard-backup/db.sqlite,
// shard-1/files/x or shard-1/../notes.txt is not; only a key exactly as a
// run writes a chunk is one (counterpartChunkKind).
func counterpartKindOf(key, rel string) counterpartKind {
	switch {
	case !lineSafe(key):
		return counterpartUnknown
	case !strings.Contains(rel, "/") && strings.HasPrefix(rel, "manifest."),
		len(rel) > len(nestedFilesDir) && strings.HasPrefix(rel, nestedFilesDir):
		return counterpartAnother
	}
	return counterpartChunkKind(rel)
}

// counterpartChunkKind returns what rel, a key in an upload root, is when it
// is exactly a chunk a CargoShip run writes there, .tar.zst or .tar: an
// upload's shard-N/chunk-M (archiver), or a balance's
// shard-N/chunk-rebalance-M (pipeline.RebalanceShards), N and M decimal
// (parsePlainChunkName, parseBalanceChunkName), so with one segment under
// shard-N/, and no "." or ".." segment, nor an empty one. Anything else is
// counterpartUnknown.
//
// The #3079 review, round 3, 1: those parsers take any run of digits, so
// shard-01/chunk-rebalance-0007.tar.zst was a balance's chunk, and a
// multipart upload there was given the command that aborts it. Every
// release writes N and M as %d (archiver, RebalanceShards), never padded,
// so a key is one only as it spells its own N and M; the parsers, which
// restore and sync read with, stay as they are.
func counterpartChunkKind(rel string) counterpartKind {
	ext := ".tar"
	if strings.HasSuffix(rel, ".tar.zst") {
		ext = ".tar.zst"
	}
	if n, id, ok := parseBalanceChunkName(rel); ok && rel == fmt.Sprintf("shard-%d/chunk-rebalance-%d%s", n, id, ext) {
		return counterpartBalanceChunk
	}
	if n, id, ok := parsePlainChunkName(rel); ok && rel == fmt.Sprintf("shard-%d/chunk-%d%s", n, id, ext) {
		return counterpartUploadChunk
	}
	return counterpartUnknown
}

// lineSafe reports whether s, a key or an upload ID from a listing, shows on
// one line as it is (termsafe.Line): no control character, nothing else a
// terminal acts on, and valid UTF-8. The #3079 review, round 2, 2: a key with
// a newline in it wrote a line of its own into a refusal, in its list and in
// its commands, which could name a key this upload reads in a command.
func lineSafe(s string) bool {
	return termsafe.Line(s) == s
}

// escapedKey follows a key, a root or an upload ID shown escaped
// (termsafe.Line), as it can't be shown on one line as it is (lineSafe): it
// says why no command names it.
const escapedKey = ", shown escaped: " + unsafeKeyWhy

// unsafeKeyWhy is why no command names a key shown escaped (escapedKey).
const unsafeKeyWhy = "it holds a character a terminal acts on, or bytes that aren't UTF-8, so no command here can " +
	"name it"

// keyCommand returns the command aws s3api op that names key in bucket with
// flag, as --key or --prefix; or, when key can't be shown on one line as it
// is (lineSafe), what it would be of, key shown escaped, and why no command
// names it. The #3079 review, round 3, 2: a command was built from the key,
// then escaped, so the command printed named another key.
func keyCommand(op, flag, bucket, key string) string {
	if !lineSafe(key) {
		return "a " + op + " of s3://" + bucket + "/" + termsafe.Line(key) + " (" + strings.TrimPrefix(escapedKey, ", ") + ")"
	}
	return "aws s3api " + op + " --bucket " + shellarg.Quote(bucket) + " " + flag + " " + shellarg.Quote(key)
}

// firstLineSafe returns the first of keys that shows on one line as it is
// (lineSafe), for a command that checks it, or keys[0] when none does.
func firstLineSafe(keys []string) string {
	if i := slices.IndexFunc(keys, lineSafe); i >= 0 {
		return keys[i]
	}
	return keys[0]
}

// another reports whether c's root holds what no balance writes there, so
// another upload's, or something else's (#3079, 2): not this upload's
// leftovers.
func (c *counterpartMark) another() bool {
	return len(c.others)+len(c.otherUploads)+len(c.unknown)+len(c.unknownUploads) > 0
}

// holds says what c's root holds that refuses a balance that reads a chunk
// in it, for the line that names that chunk.
func (c *counterpartMark) holds() string {
	var what []string
	if len(c.chunks)+len(c.others)+len(c.multiparts)+len(c.otherUploads) > 0 {
		what = append(what, "what CargoShip writes in one, besides the chunks this manifest names")
	}
	if len(c.unknown)+len(c.unknownUploads) > 0 {
		what = append(what, "what no CargoShip run writes in one")
	}
	return strings.Join(what, ", and ")
}

// chunkReadCheck checks the keys a balance of m, read under prefix in bucket
// from src, reads the chunks it takes as its upload's own at (#3010): before
// it plans (refuse), and at a key S3 then gives one at that it didn't check
// (readElsewhere). Before it plans it keeps what it listed, so each root is
// listed once; at the read it lists afresh (the #3010 review, round 4, 2).
// It is not safe for concurrent use: the balance checks one chunk at a time.
type chunkReadCheck struct {
	client         nestedListAPI
	bucket, prefix string
	m              *manifest.Manifest
	src            manifest.ManifestSource
	own, trees     []string
	chunks         []balanceChunk
	stored         *manifest.StoredUploads
	// srcRoot is the root src is in, which holds a manifest, so
	// StoredUploads.Holding lists no root of a key beyond it.
	srcRoot string
	// present is the roots refuse listed for the chunks at their keys.
	present []string
	// objects is the keys of what is under each of listed, the roots
	// listed whole.
	objects map[string]bool
	listed  []string
	// marks is each counterpart root looked at, to what it holds that
	// marks it.
	marks map[string]*counterpartMark
	// readable is every key a balance may read one of chunks at, which a
	// counterpart root's mark leaves out: those are the upload's own.
	readable map[string]bool
}

// newChunkReadCheck is the chunkReadCheck of a balance of m, read under prefix
// in bucket from src, that lists with client.
func newChunkReadCheck(client nestedListAPI, bucket, prefix string, m *manifest.Manifest,
	src manifest.ManifestSource) *chunkReadCheck {
	r := &chunkReadCheck{client: client, bucket: bucket, prefix: prefix, m: m, src: src,
		own: balanceOwnRoots(prefix, m), trees: manifest.UploadsPrefixes(prefix), chunks: balanceReadKeys(m),
		stored: manifest.NewStoredUploads(client, bucket), objects: map[string]bool{},
		marks: map[string]*counterpartMark{}, readable: map[string]bool{}}
	if i := strings.LastIndex(src.Key, "/"); i >= 0 && manifest.IsManifestObjectName(src.Key[i+1:]) {
		r.srcRoot = src.Key[:i+1]
	}
	for _, c := range r.chunks {
		for _, at := range c.at {
			r.readable[at] = true
		}
	}
	return r
}

// refuseBalanceForeign returns the refusal of a balance of m, read under
// prefix in bucket from src with client, when m names as its upload's own a
// chunk that may be another upload's (#3010), or that it can't tell is
// none; nil otherwise (chunkReadCheck.refuse).
func refuseBalanceForeign(ctx context.Context, client nestedListAPI, bucket, prefix string,
	m *manifest.Manifest, src manifest.ManifestSource) error {
	return newChunkReadCheck(client, bucket, prefix, m, src).refuse(ctx)
}

// refuse returns the refusal of the balance when its manifest names as its
// upload's own a chunk that may be another upload's (#3010), or that it
// can't tell is none; nil otherwise. It is checked before the balance plans
// anything. A balance moved such a chunk's files into the upload, stored the
// upload's manifest naming them, and deleted the chunk once it was vacated:
// a manifest planted by anyone who may write under the prefix (#1505) had it
// take another dataset's chunk, silently, exit 0. A chunk is refused:
//
//   - when its key is outside the upload's own roots (balanceOwnRoots), as
//     placeKey places it, as delete and dataset prune place what they remove
//     (#2653, #2662);
//   - when the key the balance reads it at is in the root of another upload
//     whose manifest is stored there (manifest.StoredUploads.Holding);
//   - when that key is in, or beside, an upload root nested in the upload's
//     own, or in the counterpart of one of those at another key
//     (counterpartRoot), that holds what CargoShip writes in an upload's
//     root (nestedUploads, #2877), as an upload still storing its first
//     chunks holds them before it stores its manifest (the #3010 review,
//     round 2, 2);
//   - when that key is in a counterpart root that holds what CargoShip
//     writes in an upload's root, other than the chunks the manifest
//     names, or a multipart upload (round 3, 4).
//
// The key the balance reads a chunk at is its key, when a listing of the
// upload's own roots holds it there; and otherwise each key it may read it
// at (balanceReadKeys), its key and its alternates, as it reads it at the
// first that S3 holds it at (the #3010 review, round 3, 3). Where S3 then
// gives it at another, the balance checks that one before it writes
// anything (readElsewhere). A listing that fails refuses the balance too,
// naming the prefixes s3:ListBucket must cover for the check to run (round
// 2, 5; round 3, 2).
func (r *chunkReadCheck) refuse(ctx context.Context) error {
	var found []balanceForeignKey
	var in []balanceChunk
	var keys []string
	for _, c := range r.chunks {
		if !placeKey(r.own, r.trees, c.key).own {
			found = append(found, balanceForeignKey{key: c.key})
			continue
		}
		in = append(in, c)
		keys = append(keys, c.key)
	}
	r.present = slices.DeleteFunc(slices.Clone(r.own), func(o string) bool { return !hasKeyUnder(keys, o) })
	if err := r.list(ctx, r.present); err != nil {
		return r.unlisted(in, err)
	}
	read := make([]balanceChunk, len(in))
	for i, c := range in {
		read[i] = c
		if r.objects[c.key] {
			read[i].at = []string{c.key}
		}
	}
	more, err := r.check(ctx, read)
	if err != nil {
		return r.unlisted(read, err)
	}
	found = append(found, more...)
	if len(found) > 0 {
		slices.SortStableFunc(found, func(a, b balanceForeignKey) int { return cmp.Compare(a.key, b.key) })
		return balanceForeignRefusal(r.bucket, r.m.UploadID, r.own[0], r.src.Key, found, false)
	}
	return nil
}

// readElsewhere is pipeline.RebalanceConfig.ReadElsewhere: S3 gave the chunk
// whose key is key at found, another key. It is checked as refuse checks
// one, and refused so, before the balance writes anything (the #3010 review,
// round 3, 3): refuse asks only about the key S3 listed a chunk at, and S3
// can answer a HEAD or a GET of it at another, once the chunk is gone from
// its key, or a read of it there is refused.
//
// Round 4, 2: with nothing refuse listed, nor what its StoredUploads
// cached: what was stored where found is since refuse looked, as an upload
// that began storing there, was unseen. It lists afresh the roots that tell
// (recheck), which takes a few LISTs a chunk, and only for a chunk read away
// from its key.
func (r *chunkReadCheck) readElsewhere(ctx context.Context, key, found string) error {
	fresh := newChunkReadCheck(r.client, r.bucket, r.prefix, r.m, r.src)
	c := balanceChunk{key: key, at: []string{found}}
	refused, prefixes, multiparts, err := fresh.recheck(ctx, c)
	if err != nil {
		return balanceUnlisted(r.bucket, r.m.UploadID, outermostRoots(append(prefixes, r.holdingRoots(found)...)),
			multiparts, true, err)
	}
	if len(refused) > 0 {
		return balanceForeignRefusal(r.bucket, r.m.UploadID, r.own[0], r.src.Key, refused, true)
	}
	return nil
}

// recheck returns c refused at found, its one key, as check refuses it, with
// r listing afresh: found's counterpart root (counterpartRoot), with its
// multipart uploads; each upload root nested in the upload's own, or in that
// root, that found is in (nestedUploads.rootsOf); and the uploads/ of each
// directory found is under below its root, where an upload root found is
// beside is. It returns the prefixes it lists, and whether it lists
// multipart uploads, for the refusal of a listing that fails.
func (r *chunkReadCheck) recheck(ctx context.Context, c balanceChunk) (refused []balanceForeignKey, prefixes []string,
	multiparts bool, err error) {
	found := c.at[0]
	_, counterparts := r.plan([]balanceChunk{c})
	n := newNestedUploads(r.prefix, []string{found}, r.own, counterparts)
	prefixes = append(slices.Clone(counterparts), n.rootsOf(found)...)
	for _, o := range n.own {
		rest, ok := strings.CutPrefix(found, o)
		if !ok {
			continue
		}
		for i := range len(rest) {
			if rest[i] == '/' {
				prefixes = append(prefixes, o+rest[:i+1]+uploadsSegment)
			}
		}
	}
	multiparts = len(counterparts) > 0
	held, err := r.stored.Holding(ctx, found)
	if err != nil {
		return nil, prefixes, multiparts, err
	}
	if held != "" && !slices.Contains(r.own, held) {
		return []balanceForeignKey{{key: c.key, at: otherKey(found, c.key), held: held}}, prefixes, multiparts, nil
	}
	if err := r.list(ctx, prefixes); err != nil {
		return nil, prefixes, multiparts, err
	}
	n.looks++
	for _, k := range slices.Sorted(maps.Keys(r.objects)) {
		n.object(k)
	}
	if err := r.mark(ctx, counterparts); err != nil {
		return nil, prefixes, multiparts, err
	}
	if t := n.touching([]string{found}); len(t.roots) > 0 {
		return []balanceForeignKey{{key: c.key, at: otherKey(found, c.key), nested: &t.roots[0]}}, prefixes, multiparts, nil
	}
	if cr := counterpartRoot(ownRootOf(r.own, c.key), c.key, found); cr != "" && r.marks[cr] != nil {
		return []balanceForeignKey{{key: c.key, at: otherKey(found, c.key), counterpart: r.marks[cr]}}, prefixes,
			multiparts, nil
	}
	return nil, prefixes, multiparts, nil
}

// holdingRoots returns the roots StoredUploads.Holding may list for key:
// each UploadRootsOf gives, up to the root the manifest the balance read is
// in, which holds it, so Holding lists no root after it.
func (r *chunkReadCheck) holdingRoots(key string) []string {
	var roots []string
	for _, root := range manifest.UploadRootsOf(key) {
		roots = append(roots, root)
		if root == r.srcRoot {
			break
		}
	}
	return roots
}

// plan returns the keys check asks about for read, each chunk with the keys
// a balance reads it at, and the counterpart roots of those outside the
// upload's own roots.
func (r *chunkReadCheck) plan(read []balanceChunk) (looked, counterparts []string) {
	for _, c := range read {
		root := ownRootOf(r.own, c.key)
		for _, at := range c.at {
			looked = append(looked, at)
			if ownRootOf(r.own, at) != "" {
				continue
			}
			if cr := counterpartRoot(root, c.key, at); cr != "" && !slices.Contains(counterparts, cr) {
				counterparts = append(counterparts, cr)
			}
		}
	}
	return looked, counterparts
}

// nested returns the look for an upload root nested in the upload's own, or
// in counterparts, for looked, and the roots of its own it lists for them.
func (r *chunkReadCheck) nested(looked, counterparts []string) (*nestedUploads, []string) {
	n := newNestedUploads(r.prefix, looked, r.own, counterparts)
	var roots []string
	for _, o := range n.own {
		if hasKeyUnder(looked, o) {
			roots = append(roots, o)
		}
	}
	return n, roots
}

// check returns the chunks of read refused at the keys given for each
// (refuse).
func (r *chunkReadCheck) check(ctx context.Context, read []balanceChunk) ([]balanceForeignKey, error) {
	looked, counterparts := r.plan(read)
	var found []balanceForeignKey
	refused := map[string]bool{}
	for _, c := range read {
		for _, at := range c.at {
			held, err := r.stored.Holding(ctx, at)
			if err != nil {
				return nil, err
			}
			if held != "" && !slices.Contains(r.own, held) {
				found = append(found, balanceForeignKey{key: c.key, at: otherKey(at, c.key), held: held})
				refused[c.key] = true
				break
			}
		}
	}
	n, roots := r.nested(looked, counterparts)
	if err := r.list(ctx, append(roots, counterparts...)); err != nil {
		return nil, err
	}
	seen := nestedSeen{objectRoots: r.listed}
	for k := range r.objects {
		if hasPrefixIn(k, roots) {
			seen.objects = append(seen.objects, k)
		}
	}
	if err := n.lookObjects(ctx, r.client, r.bucket, looked, seen, false); err != nil {
		return nil, err
	}
	if err := r.mark(ctx, counterparts); err != nil {
		return nil, err
	}
	for _, c := range read {
		if refused[c.key] {
			continue
		}
		root := ownRootOf(r.own, c.key)
		for _, at := range c.at {
			if t := n.touching([]string{at}); len(t.roots) > 0 {
				found = append(found, balanceForeignKey{key: c.key, at: otherKey(at, c.key), nested: &t.roots[0]})
				break
			}
			if cr := counterpartRoot(root, c.key, at); cr != "" && r.marks[cr] != nil {
				found = append(found, balanceForeignKey{key: c.key, at: otherKey(at, c.key), counterpart: r.marks[cr]})
				break
			}
		}
	}
	return found, nil
}

// hasPrefixIn reports whether key is under one of roots.
func hasPrefixIn(key string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(key, r) })
}

// list lists each of roots whole, unless it is under one listed already.
func (r *chunkReadCheck) list(ctx context.Context, roots []string) error {
	var todo []string
	for _, root := range roots {
		if !hasPrefixIn(root, r.listed) && !slices.Contains(todo, root) {
			todo = append(todo, root)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	listed, err := listObjectsUnder(ctx, r.client, r.bucket, todo)
	if err != nil {
		return err
	}
	for k := range listed {
		r.objects[k] = true
	}
	r.listed = append(r.listed, todo...)
	return nil
}

// mark looks at what each of counterparts, roots list listed whole, holds
// that marks it, and at the multipart uploads under it (the #3010 review,
// round 3, 4): an object CargoShip writes in an upload's root, or a
// multipart upload of one (counterpartKind), other than a chunk under
// shard-N/ at a key the balance may read one of its chunks at; and a
// multipart upload at such a key (round 7); and an object, or a multipart
// upload, at a key no CargoShip run writes there (#3079, 2). An upload still
// storing its first chunks there holds them before it stores its manifest;
// and so may this upload's own leftovers there, of what a balance writes
// there (counterpartMark).
func (r *chunkReadCheck) mark(ctx context.Context, counterparts []string) error {
	for _, root := range counterparts {
		if _, ok := r.marks[root]; ok {
			continue
		}
		t := counterpartMark{root: root}
		for _, k := range slices.Sorted(maps.Keys(r.objects)) {
			rel, ok := strings.CutPrefix(k, root)
			if !ok {
				continue
			}
			// The #3010 review, round 7, 1: a key under files/, or a
			// manifest, is another upload's even when the manifest reads a
			// chunk there: no CargoShip chunk is stored at one, so a
			// manifest that names one isn't one CargoShip wrote.
			// #3079, 2: so is one at a key no CargoShip run writes, which
			// refuses outright too; and, its review, round 2, 1 and 2, one
			// not exactly a chunk's key, or one not shown as it is.
			switch kind := counterpartKindOf(k, rel); {
			case kind == counterpartAnother:
				t.others = append(t.others, k)
			case kind == counterpartUnknown:
				t.unknown = append(t.unknown, k)
			case r.readable[k]:
				t.reads = append(t.reads, k)
			default:
				t.chunks = append(t.chunks, k)
			}
		}
		p := s3list.NewListMultipartUploadsPaginator(r.client, &s3.ListMultipartUploadsInput{
			Bucket: aws.String(r.bucket), Prefix: aws.String(root)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return fmt.Errorf("list the multipart uploads under s3://%s/%s: %w", r.bucket, termsafe.Line(root), err)
			}
			for _, u := range page.Uploads {
				k := aws.ToString(u.Key)
				rel, ok := strings.CutPrefix(k, root)
				if !ok {
					continue
				}
				// Round 7, 2: one open at a key the manifest reads a chunk
				// at is another upload's too: a balance writes only new
				// chunk-rebalance-M keys, never one a manifest names.
				// #3079, 2: one at a key no CargoShip run writes refuses
				// outright too, and, its review, round 2, 2, one whose key or
				// upload ID can't be shown as it is. Round 2, 1: so does one
				// of an upload's chunk, shard-N/chunk-M, which no balance
				// writes: another upload's, still storing there. Only one of
				// a balance's chunk may be this upload's leftover.
				open := counterpartUpload{key: k, id: aws.ToString(u.UploadId)}
				kind := counterpartKindOf(k, rel)
				if !lineSafe(open.id) {
					kind = counterpartUnknown
				}
				switch {
				case kind == counterpartUnknown:
					t.unknownUploads = append(t.unknownUploads, open)
				case kind != counterpartBalanceChunk || r.readable[k]:
					t.otherUploads = append(t.otherUploads, open)
				default:
					t.multiparts = append(t.multiparts, open)
				}
			}
		}
		r.marks[root] = nil
		if len(t.chunks)+len(t.multiparts) > 0 || t.another() {
			r.marks[root] = &t
		}
	}
	return nil
}

// unlisted is the refusal of the balance when a listing that tells whether
// a chunk of read, each with the keys a balance reads it at, is another
// upload's failed with err (balanceUnlisted): it names each prefix the
// check lists for them, and refuse listed, the outermost of them, so that
// s3:ListBucket on those, and what is under them, lets it run (the #3010
// review, round 3, 2).
func (r *chunkReadCheck) unlisted(read []balanceChunk, err error) error {
	looked, counterparts := r.plan(read)
	_, roots := r.nested(looked, counterparts)
	roots = append(append(slices.Clone(r.present), roots...), counterparts...)
	for _, at := range looked {
		roots = append(roots, r.holdingRoots(at)...)
	}
	return balanceUnlisted(r.bucket, r.m.UploadID, outermostRoots(roots), len(counterparts) > 0, false, err)
}

// outermostRoots returns roots, each once, in order, less each under another
// of them.
func outermostRoots(roots []string) []string {
	var out []string
	for _, r := range roots {
		if !slices.Contains(out, r) && !slices.ContainsFunc(roots, func(o string) bool {
			return o != r && strings.HasPrefix(r, o)
		}) {
			out = append(out, r)
		}
	}
	return out
}

// otherKey returns at when it isn't key, and "" when it is.
func otherKey(at, key string) string {
	if at == key {
		return ""
	}
	return at
}

// balanceUnlisted is the refusal of the balance of upload id in bucket when
// a listing that tells whether a chunk its manifest names is another
// upload's failed with err: what to allow, s3:ListBucket on roots, the
// prefixes it lists, and, with multiparts, s3:ListBucketMultipartUploads,
// for the balance to run (the #3010 review, round 2, 5; round 3, 2). late
// is the check at a key S3 gave a chunk at, once the balance had read, but
// not written, anything.
func balanceUnlisted(bucket, id string, roots []string, multiparts, late bool, err error) error {
	done, when := "read or written", "before it plans"
	if late {
		done, when = "written", "at a key S3 gives a chunk at other than the one it checked before it planned"
	}
	also := ""
	if multiparts {
		also = ", and s3:ListBucketMultipartUploads on the bucket"
	}
	return fmt.Errorf("refusing to balance upload %s, so nothing was %s: unable to tell whether a chunk its manifest "+
		"names as this upload's own is another upload's (%s): %w. A balance lists each upload root a chunk may be "+
		"read at, and what is in it, for another upload stored there, %s. Allow s3:ListBucket on the prefixes %s, "+
		"and those under them%s, and run the balance again, as a dry run first: with that, it goes on unless a "+
		"chunk is another upload's, and names any that is", id, done, balanceContainedIssue, err, when,
		joinAnd(balanceRootURLs(bucket, roots)), also)
}

// balanceForeignRefusal is the refusal of the balance of upload id in
// bucket, whose own root is root and whose manifest is the object at
// manifestKey, over found, the chunks its manifest names as its own that
// may be another upload's: each named, the first ten, with where it is,
// then how to tell whether the manifest is genuine and whose each root
// holds, with the commands that check it, and what to do either way. late
// is the check at a key S3 gave a chunk at (chunkReadCheck.readElsewhere).
func balanceForeignRefusal(bucket, id, root, manifestKey string, found []balanceForeignKey, late bool) error {
	var b strings.Builder
	if late {
		fmt.Fprintf(&b, "refusing to balance upload %s, so nothing was written: S3 gave %d chunk(s) its manifest "+
			"names as this upload's own at another key than the one the balance checked before it planned, which "+
			"may be another upload's, whose files a balance would move into this upload. CargoShip stores an "+
			"upload's chunks in its own root, s3://%s/%s, and in no other upload's root nested in it, and a manifest "+
			"rewritten by anyone who may write under the prefix can name another dataset's chunks (%s):", id,
			len(found), bucket, termsafe.Line(root), balanceContainedIssue)
	} else {
		fmt.Fprintf(&b, "refusing to balance upload %s, so nothing was read or written: its manifest names %d "+
			"chunk(s) as this upload's own, which a balance would move files out of and delete once it vacated "+
			"them, that may be another upload's. CargoShip stores an upload's chunks in its own root, s3://%s/%s, "+
			"and in no other upload's root nested in it, and a manifest rewritten by anyone who may write under "+
			"the prefix can name another dataset's chunks (%s):", id, len(found), bucket, termsafe.Line(root),
			balanceContainedIssue)
	}
	// The #3079 review, round 2, 2: each key and root is shown on one line
	// (termsafe.Line), as a manifest or a listing may hold any; one that
	// isn't as it is gets no command, which couldn't name it (keyCommand,
	// nestedTouched.checks; round 3, 2).
	show := termsafe.Line
	var checked nestedTouched
	check := func(r string) {
		if !slices.ContainsFunc(checked.roots, func(t nestedTouch) bool { return t.root == r }) {
			checked.roots = append(checked.roots, nestedTouch{root: r})
		}
	}
	elsewhere := false
	var leftovers []*counterpartMark
	for _, f := range found {
		if f.counterpart != nil && !slices.ContainsFunc(leftovers, func(c *counterpartMark) bool {
			return c.root == f.counterpart.root
		}) {
			leftovers = append(leftovers, f.counterpart)
		}
	}
	for i, f := range found {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(found)-10)
			break
		}
		name := "s3://" + bucket + "/" + show(f.key)
		if f.at != "" {
			name += ", which a balance may read at s3://" + bucket + "/" + show(f.at)
			elsewhere = true
		}
		switch r := uploadRootIn(f.key); {
		case f.nested != nil:
			fmt.Fprintf(&b, "\n  - %s: that is in, or beside, s3://%s/%s, an upload root inside this upload's own that "+
				"holds %s; an upload still storing there holds its chunks before its manifest", name, bucket,
				show(f.nested.root), show(f.nested.holding()))
			check(f.nested.root)
		case f.counterpart != nil:
			fmt.Fprintf(&b, "\n  - %s: that is in s3://%s/%s, an upload root outside this upload's own that holds %s "+
				"(below)", name, bucket, show(f.counterpart.root), f.counterpart.holds())
			check(f.counterpart.root)
		case f.held != "":
			fmt.Fprintf(&b, "\n  - %s: that is in s3://%s/%s, the root of another upload, whose manifest is stored there",
				name, bucket, show(f.held))
			check(f.held)
		case r != "":
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in the upload root s3://%s/%s", name, bucket, show(r))
			check(r)
		default:
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in no upload root", name)
		}
	}
	fmt.Fprintf(&b, "\nTo tell whether the manifest is genuine: %s shows when it was last written, and CloudTrail's "+
		"PutObject events for that key say who wrote it. No release of CargoShip writes a manifest that names a chunk "+
		"outside its upload's root, or in another upload's root nested in it, so one that does was rewritten by "+
		"something else.", keyCommand("head-object", "--key", bucket, manifestKey))
	if elsewhere {
		b.WriteString(" A chunk a balance may read at another key, where a release before #1012 or #1637 stored " +
			"chunks, may be this upload's at its own key; but where S3 doesn't hold it there, the balance reads, and " +
			"takes, the object at the other key, which is another upload's.")
	}
	if len(checked.roots) > 0 {
		b.WriteString("\nTo tell what each root holds: cargoship list lists the upload stored there once it has saved " +
			"its final manifest, and fails on one still running or interrupted; aws s3 ls --recursive lists every " +
			"object there, and when each was written; aws s3api list-multipart-uploads lists a chunk still being " +
			"stored there:")
		checked.checks(&b, bucket)
	}
	for _, c := range leftovers {
		c.say(&b, bucket)
	}
	// The #3079 review, round 2, 3: only multipart uploads a balance may have
	// left can be confirmed and aborted; a chunk there is kept, so with one,
	// nothing said gets past the refusal.
	unless := ""
	if len(leftovers) > 0 && !slices.ContainsFunc(found, func(f balanceForeignKey) bool { return f.counterpart == nil }) &&
		!slices.ContainsFunc(leftovers, func(c *counterpartMark) bool { return c.another() || len(c.chunks) > 0 }) {
		unless = "unless you confirm that each multipart upload said above, in an upload root outside this upload's " +
			"own, is a leftover of an earlier balance of this upload, and abort it with the command given for it, "
	}
	fmt.Fprintf(&b, "\nWhat to do: %sdon't balance this upload; no flag makes balance take those chunks, and nothing "+
		"needs a balance, which only evens out how an upload's files are spread over its shards. If the manifest "+
		"isn't genuine, the files it names in those chunks are another upload's, which a restore or verify of this "+
		"upload reads as its own: find out who rewrote it, and put back the manifest this upload's run wrote, from a "+
		"copy or an earlier object version you trust (%s lists those, when the bucket keeps them).", unless,
		keyCommand("list-object-versions", "--prefix", bucket, manifestKey))
	if late {
		fmt.Fprintf(&b, " If %s finds the chunk at its own key now, S3 answered the balance otherwise as it ran: run "+
			"the balance again, as a dry run first; it reads each chunk at its own key when S3 holds it there, and "+
			"checks again any other key S3 gives it at.", keyCommand("head-object", "--key", bucket, found[0].key))
	}
	return errors.New(b.String())
}

// counterpartNamed is how many of what a counterpart root holds that isn't
// this upload's its refusal names, and of the keys there to keep
// (counterpartMark.say): the #3010 review, round 5, 2, as a root may hold
// any number. What may be this upload's leftovers it names every one of
// (#3079, 1).
const counterpartNamed = 10

// say writes what c's root holds that refused the balance (the #3010 review,
// rounds 4 to 6): what it is, how many, and each, with the command that
// checks it by its exact key; and the keys there the manifest's chunks may
// be read at, to keep.
//
// What no balance writes there is another upload's, or something else's
// (#3079, 2): it names the first counterpartNamed, what refuses the balance
// first, says to leave all of it, and gives no command that removes
// anything. What a balance writes there may be the upload's own leftovers,
// which CargoShip can't tell from another upload's under the same ID: it
// named ten a run, so a genuine upload with thousands took hundreds of runs
// (#3079, 1), and names every one.
//
// The #3079 review, round 2, 3: it gave each the command that removes it,
// once its run was shown to be this upload's. That doesn't show nothing
// names it: a balance since #3010 keeps a chunk it vacated there, as another
// upload, or a dataset's compacted version, may still name it (#2781), and
// such a chunk can't be told from one a balance that failed before #1781
// left. So it says to keep each chunk, and gives the command that aborts
// each multipart upload of a balance's chunk only, which leaves no object an
// upload or a version may name, once it has said how to tell it is a
// leftover.
func (c *counterpartMark) say(b *strings.Builder, bucket string) {
	url := "s3://" + bucket + "/" + termsafe.Line(c.root)
	if c.another() {
		c.sayAnother(b, bucket, url)
		c.sayReads(b, bucket, url)
		return
	}
	fmt.Fprintf(b, "\nWhat %s holds under shard-N/ besides the chunks this manifest names may be this upload's own "+
		"leftovers, or another upload's under this upload's ID: CargoShip can't tell which. It holds %d chunk(s) and "+
		"%d multipart upload(s) there that this manifest doesn't name, each named here, with the command that shows "+
		"when it was written, or began:", url, len(c.chunks), len(c.multiparts))
	sayItems(b, bucket, c.chunks, c.multiparts)
	if len(c.chunks) > 0 {
		b.WriteString("\nKeep each chunk named here where it is. A balance since #3010 leaves there the chunks it " +
			"vacates, as another upload, or a dataset's compacted version, may still name one there (#2781); a balance " +
			"that failed before #1781 left there the chunks it wrote; and an upload still storing there holds its " +
			"chunks before its manifest. CargoShip can't tell which each is, nor whether anything still names it, so " +
			"this upload isn't balanced while they are there, and nothing needs a balance.")
	}
	c.sayReads(b, bucket, url)
	if len(c.multiparts) == 0 {
		return
	}
	b.WriteString("\nTo tell whether a multipart upload named here is a leftover: only a balance writes a chunk named " +
		"chunk-rebalance-M, and since #1637 it writes it in its upload's own root, so one begun here was begun by a " +
		"balance of this upload by a release before #1637, which left it when it failed before #1781, or which is " +
		"still running. The command beside each shows when it began (Initiated) and who began it (Initiator), as " +
		"CloudTrail's CreateMultipartUpload events for its key do. If one began while no balance of this upload ran, " +
		"or a balance of it may be running now, or you can't tell, leave them all.")
	then := ", and its parts are no longer billed"
	if len(c.chunks) == 0 {
		then = ", and with them gone the balance runs, as a dry run first, unless something else keeps it from " +
			"balancing"
	}
	fmt.Fprintf(b, "\nOnly once you have confirmed that each one is such a leftover, these commands abort them, each by "+
		"its exact key and upload ID: an abort removes no stored object, only the parts of one never completed%s:",
		then)
	for _, u := range c.multiparts {
		fmt.Fprintf(b, "\n  aws s3api abort-multipart-upload --bucket %s --key %s --upload-id %s", shellarg.Quote(bucket),
			shellarg.Quote(u.key), shellarg.Quote(u.id))
	}
}

// sayAnother writes what c's root, at url in bucket, holds that isn't this
// upload's (counterpartMark.another): what it is, how many, and the first
// counterpartNamed, what refuses the balance first, and to leave all of it.
func (c *counterpartMark) sayAnother(b *strings.Builder, bucket, url string) {
	const unknown = "at keys no CargoShip run writes in an upload's root, outside its chunks (shard-N/chunk-M and " +
		"shard-N/chunk-rebalance-M), files/ and its manifests, or whose key or upload ID holds a character a terminal " +
		"acts on, or bytes that aren't UTF-8, isn't this upload's%s: no balance writes one, and no manifest CargoShip " +
		"writes names a chunk at one; something else stored it there, and may keep data in it."
	var holds []string
	if len(c.others)+len(c.otherUploads) > 0 {
		fmt.Fprintf(b, "\nWhat %s holds is another upload's, stored under this upload's ID: no balance writes there a "+
			"file under files/, a manifest, a multipart upload of one or of an upload's chunk (shard-N/chunk-M), or a "+
			"multipart upload at a key this manifest names, and no manifest CargoShip writes names a chunk at a file or "+
			"a manifest; an upload writes them, as one still storing there, or interrupted, holds them before its final "+
			"manifest.", url)
		if len(c.unknown)+len(c.unknownUploads) > 0 {
			fmt.Fprintf(b, " What it holds "+unknown, " either")
		}
		holds = append(holds, fmt.Sprintf("%d such object(s) and %d such multipart upload(s)", len(c.others),
			len(c.otherUploads)))
	} else {
		fmt.Fprintf(b, "\nWhat %s holds "+unknown, url, "")
	}
	if len(c.unknown)+len(c.unknownUploads) > 0 {
		holds = append(holds, fmt.Sprintf("%d object(s) and %d multipart upload(s) at keys no CargoShip run writes",
			len(c.unknown), len(c.unknownUploads)))
	}
	fmt.Fprintf(b, " It holds %s, and %d chunk(s) and %d multipart upload(s) under shard-N/ that this manifest "+
		"doesn't name:", strings.Join(holds, ", "), len(c.chunks), len(c.multiparts))
	// What refuses the balance first: another upload's objects and multipart
	// uploads, then what no run writes, then the chunks and multipart
	// uploads under shard-N/.
	left := counterpartNamed
	for _, part := range []struct {
		keys    []string
		uploads []counterpartUpload
	}{{c.others, c.otherUploads}, {c.unknown, c.unknownUploads}, {c.chunks, c.multiparts}} {
		keys := part.keys[:min(len(part.keys), left)]
		left -= len(keys)
		uploads := part.uploads[:min(len(part.uploads), left)]
		left -= len(uploads)
		sayItems(b, bucket, keys, uploads)
	}
	all := len(c.others) + len(c.otherUploads) + len(c.unknown) + len(c.unknownUploads) + len(c.chunks) +
		len(c.multiparts)
	if more := all - counterpartNamed; more > 0 {
		fmt.Fprintf(b, "\n  ... and %d more", more)
	}
	b.WriteString("\nEach command shows when it was written, or began. Leave all of it where it is: ")
	if len(c.others)+len(c.otherUploads) > 0 {
		b.WriteString("that upload's data is there")
	} else {
		b.WriteString("what stored it there may need it")
	}
	b.WriteString(", and nothing needs a balance.")
}

// sayItems writes each of keys, objects in bucket, and of uploads, multipart
// uploads there, a line each, with the command that shows when it was
// written, or began, by its exact key. The #3079 review, round 2, 2: one
// whose key or upload ID can't be shown as it is on one line (lineSafe) is
// shown escaped (termsafe.Line), with no command, which couldn't name it.
func sayItems(b *strings.Builder, bucket string, keys []string, uploads []counterpartUpload) {
	const escaped = escapedKey + "; the commands above that list its root show it"
	for _, k := range keys {
		if !lineSafe(k) {
			fmt.Fprintf(b, "\n  - s3://%s/%s%s", bucket, termsafe.Line(k), escaped)
			continue
		}
		fmt.Fprintf(b, "\n  - s3://%s/%s: aws s3api head-object --bucket %s --key %s", bucket, k,
			shellarg.Quote(bucket), shellarg.Quote(k))
	}
	for _, u := range uploads {
		if !lineSafe(u.key) || !lineSafe(u.id) {
			fmt.Fprintf(b, "\n  - a multipart upload at s3://%s/%s, upload ID %s%s", bucket, termsafe.Line(u.key),
				termsafe.Line(u.id), escaped)
			continue
		}
		fmt.Fprintf(b, "\n  - a multipart upload at s3://%s/%s, upload ID %s: aws s3api list-multipart-uploads "+
			"--bucket %s --prefix %s", bucket, u.key, u.id, shellarg.Quote(bucket), shellarg.Quote(u.key))
	}
}

// sayReads writes the keys in c's root, at url in bucket, that the
// manifest's chunks may be read at, the first counterpartNamed, to keep.
func (c *counterpartMark) sayReads(b *strings.Builder, bucket, url string) {
	if len(c.reads) == 0 {
		return
	}
	fmt.Fprintf(b, "\nKeep these: this upload reads them, as its manifest names a chunk a balance may read at each when "+
		"S3 doesn't hold it at its own key; a listing of %s lists them beside those above:", url)
	for _, k := range c.reads[:min(len(c.reads), counterpartNamed)] {
		fmt.Fprintf(b, "\n  - s3://%s/%s", bucket, termsafe.Line(k))
	}
	if len(c.reads) > counterpartNamed {
		fmt.Fprintf(b, "\n  ... and %d more", len(c.reads)-counterpartNamed)
	}
}

// keepVacated returns keys, the vacated chunks of the upload whose own roots
// are own, read under prefix in bucket, that a balance is to delete, less
// those it keeps (#3010): each outside own, outside, as at its key before
// #1637, where another upload, or a dataset's compacted version that no
// manifest there names, may store an object (the #3010 review, round 2, and
// #2781, where delete keeps one); and each in, or beside, an upload root
// nested in own that holds what CargoShip writes in an upload's root
// (nestedUploads, #2877), kept, with the roots they touch, touched. It lists
// each of own one of keys is in, just before the deletes: a balance's check
// before it planned (refuseBalanceForeign) refused a chunk there, but an
// upload that began storing there since isn't. A listing that fails is err,
// and the caller keeps them all.
func keepVacated(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) (rest, outside, kept []string, touched nestedTouched, err error) {
	var in []string
	for _, k := range keys {
		if ownRootOf(own, k) == "" {
			outside = append(outside, k)
		} else {
			in = append(in, k)
		}
	}
	if len(in) == 0 {
		return in, outside, nil, nestedTouched{}, nil
	}
	n := newNestedUploads(prefix, in, own)
	if err := n.lookObjects(ctx, client, bucket, in, nestedSeen{}, false); err != nil {
		return nil, nil, nil, nestedTouched{}, err
	}
	touched = n.touching(in)
	if len(touched.roots) == 0 {
		return in, outside, nil, touched, nil
	}
	for _, k := range in {
		if len(n.touching([]string{k}).roots) > 0 {
			kept = append(kept, k)
		} else {
			rest = append(rest, k)
		}
	}
	return rest, outside, kept, touched, nil
}

// keepVacatedOrSay is keepVacated, which it says on w: the chunks it keeps,
// each named, or, when it couldn't look, that it keeps them all, each
// named. It returns those a balance may delete.
func keepVacatedOrSay(ctx context.Context, w io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) []string {
	rest, outside, kept, touched, err := keepVacated(ctx, client, bucket, prefix, own, keys)
	if err != nil {
		printKeptUnlooked(w, bucket, own, keys, err)
		return nil
	}
	printKeptOutside(w, bucket, own, outside)
	printKeptNested(w, bucket, kept, touched)
	return rest
}

// printKeptUnlooked warns on w that a balance left keys, the chunks it
// vacated, in bucket, in place, as the look for an upload stored inside
// own, the upload's own roots, failed with err (keepVacated): each named,
// with the commands that check it, and when it may be removed by hand.
//
// The #3010 review, round 3, 1: it said to run the balance again, as a dry
// run first, to have it delete them, once s3:ListBucket was allowed. That
// can't work: the deletes run once the rebalanced manifest is stored (#903),
// which no longer names them, so no balance after this one sees them.
func printKeptUnlooked(w io.Writer, bucket string, own, keys []string, err error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: unable to look for an upload stored inside this upload's root (%s), which may hold some "+
		"of the %d vacated chunk(s), so each is left in place: %v. The rebalanced manifest no longer names them, so "+
		"no balance after this one deletes them, and each is billed until it is removed. The chunk(s) left:",
		nestedUploadsIssue, len(keys), err)
	listVacated(&b, bucket, keys)
	if len(keys) == 0 {
		_, _ = fmt.Fprintln(w, b.String())
		return
	}
	var roots []string
	for _, k := range keys {
		r := ownRootOf(own, k)
		if r == "" {
			r = uploadRootIn(k)
		}
		if r != "" && !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	fmt.Fprintf(&b, "\nCheck each before you remove it: %s shows when it was written, and CloudTrail's PutObject "+
		"events say who wrote it, and so for each of the others.", keyCommand("head-object", "--key", bucket,
		firstLineSafe(keys)))
	if len(roots) > 0 {
		b.WriteString(" aws s3 ls --recursive lists every object in the root each is in, and when each was written, " +
			"any upload stored inside it, under uploads/<id>/ there, among them:")
		for _, r := range roots {
			if !lineSafe(r) { // the #3079 review, round 3, 2
				fmt.Fprintf(&b, "\n  s3://%s/%s%s", bucket, termsafe.Line(r), escapedKey)
				continue
			}
			fmt.Fprintf(&b, "\n  aws s3 ls --recursive %s", shellarg.Quote("s3://"+bucket+"/"+r))
		}
	}
	b.WriteString("\nIf another upload is stored where one is, or it was written after this upload's own chunks were, " +
		"leave it: it may be that upload's. Only once you are sure none is may you remove each by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}

// balanceRootURLs returns the S3 URL of each of roots in bucket, each shown
// on one line (termsafe.Line, the #3079 review, round 3, 3), as a listing
// or a manifest may give any.
func balanceRootURLs(bucket string, roots []string) []string {
	urls := make([]string, len(roots))
	for i, r := range roots {
		urls[i] = "s3://" + bucket + "/" + termsafe.Line(r)
	}
	return urls
}

// listVacated writes each of keys in bucket, a line each: every one, as
// once the rebalanced manifest is stored nothing else names them (the #3010
// review, round 3, 1).
func listVacated(b *strings.Builder, bucket string, keys []string) {
	for _, k := range keys {
		fmt.Fprintf(b, "\n  - %s", vacatedItem(bucket, k))
	}
}

// vacatedItem is key in bucket as a list of vacated chunks names it: shown
// on one line, and, when it can't be as it is (lineSafe), escaped, with why
// no command names it (the #3079 review, round 3, 2).
func vacatedItem(bucket, key string) string {
	if !lineSafe(key) {
		return "s3://" + bucket + "/" + termsafe.Line(key) + escapedKey
	}
	return "s3://" + bucket + "/" + key
}

// printKeptOutside warns on w that a balance left outside, vacated chunks at
// keys outside own, the upload's own roots in bucket, in place
// (keepVacated): each named, with the commands that check it, and when it
// may be removed by hand.
func printKeptOutside(w io.Writer, bucket string, own, outside []string) {
	if len(outside) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: left %d vacated chunk(s) in place, at keys outside this upload's own root, s3://%s/%s: "+
		"the balance read each there, where a release before #1637 stored it, and another upload, or a dataset's "+
		"compacted version that no manifest there names, may store an object at that key, which a balance can't "+
		"tell from this upload's (%s). The chunk(s) left:", len(outside), bucket, termsafe.Line(own[0]),
		balanceContainedIssue)
	listVacated(&b, bucket, outside)
	var roots nestedTouched
	for _, k := range outside {
		if r := uploadRootIn(k); r != "" && !slices.ContainsFunc(roots.roots, func(t nestedTouch) bool { return t.root == r }) {
			roots.roots = append(roots.roots, nestedTouch{root: r})
		}
	}
	fmt.Fprintf(&b, "\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names "+
		"them, and each is billed until it is removed. Check each before you remove it: %s shows when it was "+
		"written, and CloudTrail's PutObject events say who wrote it, and so for each of the others.",
		keyCommand("head-object", "--key", bucket, firstLineSafe(outside)))
	if len(roots.roots) > 0 {
		b.WriteString(" What else the upload root each is in holds: cargoship list lists the upload stored there once " +
			"it has saved its final manifest, and fails on one still running or interrupted, or on a dataset's " +
			"compacted version, which holds no manifest there; aws s3 ls --recursive lists every object there, and " +
			"when each was written; aws s3api list-multipart-uploads lists a chunk still being stored there:")
		roots.checks(&b, bucket)
	}
	b.WriteString("\nIf anything else is stored there, or it was written after this upload's own chunks were, leave " +
		"it: it may be another upload's. Only once you are sure nothing but this upload ever stored it may you " +
		"remove it by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}

// printKeptNested warns on w that a balance left kept, vacated chunks in, or
// beside, the nested upload roots of touched in bucket (keepVacated), with
// those roots, the commands that check what each holds, and when the chunks
// may be removed by hand.
func printKeptNested(w io.Writer, bucket string, kept []string, touched nestedTouched) {
	if len(kept) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: left %d vacated chunk(s) in place, which may be another upload's: each is in, or beside, "+
		"an upload root inside this upload's own, uploads/<id>/ below it, that holds what CargoShip writes in an "+
		"upload's root, %s, and this upload's manifest named it as its own (%s, %s). The root(s):", len(kept),
		nestedMarks(false), balanceContainedIssue, nestedUploadsIssue)
	touched.list(&b, bucket, "\n  - ", "\n  ", termsafe.Line)
	b.WriteString("\nThe chunk(s) left:")
	listVacated(&b, bucket, kept)
	b.WriteString("\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names them. " +
		"Check each root before you remove anything there. cargoship list lists an upload only once it has saved its " +
		"final manifest, and fails on one still running or interrupted; aws s3 ls --recursive lists every object a " +
		"root holds, and when each was written; aws s3api list-multipart-uploads lists a chunk still being stored " +
		"there; CloudTrail's PutObject events say who wrote them:")
	touched.checks(&b, bucket)
	b.WriteString("\nIf another upload is stored there, or anything there is recent, leave them: they are that " +
		"upload's. Only once you are sure none is may you remove them by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}
