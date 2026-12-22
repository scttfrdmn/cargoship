package manifest

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"

	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
)

// RebalanceCheckClient is what CheckRebalancedFiles reads with: the HEAD of
// a backup or a chunk, and the GET of a backup or a chunk.
type RebalanceCheckClient interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// CompactionBackupSuffix is the suffix of the backup a prune stores of a
// version's manifest, beside it, before it compacts the version (#1013):
// uploads/<id>/manifest.json.gz.pre-compact.bak.
const CompactionBackupSuffix = ".pre-compact.bak"

// MovedFile is a file a balance before v0.52.0 moved that a check of a
// manifest's balanced files reports (#1940).
type MovedFile struct {
	// Path is the file's path in the dataset.
	Path string `json:"path"`
	// Key is the rebalance chunk its entry names, as the manifest records it.
	Key string `json:"key"`
	// Original is the chunk whose copy of the file it was compared with, as
	// the manifest records it, when one was found.
	Original string `json:"original,omitempty"`
	// Why says what the check found.
	Why string `json:"why"`
	// Archived are the objects, as stored, of the chunks its content check
	// needed that are archived and not restored (#2432): restoring them lets
	// the check read them.
	Archived []string `json:"archived,omitempty"`
}

// RebalanceCheckResult is what CheckRebalancedFiles found in one stored
// manifest.
type RebalanceCheckResult struct {
	// UploadID is the manifest's upload.
	UploadID string `json:"upload_id"`
	// CheckedBy is the release that marked the manifest checked
	// (RebalanceCheck), "" when it isn't: such a manifest isn't checked again.
	CheckedBy string `json:"checked_by,omitempty"`
	// Unrecorded counts the entries that name a rebalance chunk and record no
	// origin, as a balance before v0.52.0 left them.
	Unrecorded int `json:"unrecorded"`
	// ByOrder counts those the order of the balance and the compaction
	// clears: the balance ran on a manifest of one upload's chunks.
	ByOrder int `json:"by_order"`
	// ByMark counts those in a chunk a balance of v0.52.0 or later marked
	// (RebalanceChunkMetaKey).
	ByMark int `json:"by_mark"`
	// ByContent counts those whose bytes a per-file checksum, a duplicate's
	// hash, or the copy in their original chunk vouches for.
	ByContent int `json:"by_content"`
	// Misbalanced are the files whose bytes aren't their own (#1930).
	Misbalanced []MovedFile `json:"misbalanced,omitempty"`
	// Unresolved are the files at risk that nothing vouches for.
	Unresolved []MovedFile `json:"unresolved,omitempty"`
	// OrderUnknown are the files whose balance can't be ordered against the
	// compaction and that nothing vouches for: a warning, not a failure.
	OrderUnknown []MovedFile `json:"order_unknown,omitempty"`
	// ArchivedBackups say which compaction backups the order of an
	// OrderUnknown file needs are archived, and to restore them.
	ArchivedBackups []string `json:"archived_backups,omitempty"`
	// Accepted are the paths the mark of a manifest marked checked
	// (CheckedBy) records as unresolved, that an operator accepted as they are
	// (RebalanceCheck.Unresolved). verify --deep reports them (#2432).
	Accepted []string `json:"accepted,omitempty"`

	// cleared are the entries the order, the mark or the content cleared,
	// unknown those of OrderUnknown, and failed those of Misbalanced and
	// Unresolved, for MemberCheck.
	cleared, unknown, failed map[entryKey]bool
}

// MemberCheck is r as a compaction that merges r's manifest takes it
// (CompactionRebalanceCheck, #1940 design §6): the entries r cleared, by
// the order, the mark or their content, are cleared. With accept, r's
// OrderUnknown entries are accepted, as prune --accept-unresolved accepts
// them (#2432): the merge records their paths as unresolved, so verify
// --deep keeps reporting them. With failed too, so are its Misbalanced and
// Unresolved entries, as prune accepts them in a copy, which balance
// --repair refuses to repair (#2432 re-review). Of a manifest marked
// checked, it is that mark's.
func (r *RebalanceCheckResult) MemberCheck(accept, failed bool) *MemberRebalanceCheck {
	if r.CheckedBy != "" {
		mc := &MemberRebalanceCheck{marked: true, unresolved: make(map[string]bool, len(r.Accepted))}
		for _, p := range r.Accepted {
			mc.unresolved[p] = true
		}
		return mc
	}
	mc := &MemberRebalanceCheck{cleared: maps.Clone(r.cleared)}
	if mc.cleared == nil {
		mc.cleared = map[entryKey]bool{}
	}
	if accept {
		mc.accepted = maps.Clone(r.unknown)
		if mc.accepted == nil {
			mc.accepted = map[entryKey]bool{}
		}
		if failed {
			maps.Copy(mc.accepted, r.failed)
		}
	}
	return mc
}

// Failed reports whether the check found a misbalanced or an unresolved file.
func (r *RebalanceCheckResult) Failed() bool {
	return len(r.Misbalanced) > 0 || len(r.Unresolved) > 0
}

// orderVerdict is what the order evidence says of an unrecorded entry
// (#1940 design, rule 3).
type orderVerdict int

const (
	orderClean orderVerdict = iota
	orderAtRisk
	orderUnknown
)

// CheckRebalancedFiles checks the files of m, a manifest as stored (not a
// merged chain), that a balance of a release from v0.31.0 to v0.51.1 moved
// (#1940): each entry that names a rebalance chunk (IsRebalanceChunkKey) and
// records no RebalancedFrom. Such a balance of a manifest that listed more
// than one upload's chunks, as a compaction's does, could read a file from
// another version's chunk of the same ID (#1930), so its new chunk holds
// another version's bytes under the file's name.
//
// The check needs no per-file checksum. Each such entry is judged first by
// when the balance ran against the compaction (rule 3 of the design), from
// what survives: the upload the chunk's key names, and the backup a prune
// leaves beside a version it compacts, of the manifest it compacted, which
// names the chunk when the balance came first. Then an entry it
// doesn't clear is cleared by the chunk's mark, which a balance of v0.52.0 or
// later stores (RebalanceChunkMetaKey), or by its content: a per-file
// checksum, a duplicate's hash, or its copy in the original chunk (the
// manifest's own chunk, not a rebalance one, that holds the path with the
// entry's size and mtime). Bytes that differ from that copy, or from the
// checksum, are Misbalanced. What is left is Unresolved when the order says
// it is at risk, and OrderUnknown when the order can't be told.
//
// Only Files[].S3Key and Chunks[].S3Key are evidence; the deduplication
// index's FileReferences never are: their keys are those of the upload, and
// go stale with any balance. A manifest a check marked (RebalanceCheck) isn't
// checked again. bucket and readPrefix are where m is read from, which a
// copied archive's differ from what it records.
func CheckRebalancedFiles(ctx context.Context, c RebalanceCheckClient, m *Manifest, bucket, readPrefix string) (*RebalanceCheckResult, error) {
	r, _, err := newRebalanceChecker(c, m, bucket, readPrefix, false).check(ctx)
	return r, err
}

// CheckRebalancedFilesUnder is CheckRebalancedFiles of only the entries of m
// whose rebalance chunk is under the uploads/<id>/ of one of uploads: what
// a balance of one of those versions moved (#2432). A prune or a delete
// that removes those versions deletes the original chunks such an entry's
// content is checked against, which m, a version it keeps, may not list.
func CheckRebalancedFilesUnder(ctx context.Context, c RebalanceCheckClient, m *Manifest, bucket, readPrefix string,
	uploads []string) (*RebalanceCheckResult, error) {
	ck := newRebalanceChecker(c, m, bucket, readPrefix, false)
	ck.only = uploads
	r, _, err := ck.check(ctx)
	return r, err
}

// contentChecked is an entry the order and the mark didn't clear, and what
// its content showed.
type contentChecked struct {
	f       *FileEntry
	verdict orderVerdict
	found   vouchResult
	vouched bool
}

// check is CheckRebalancedFiles, and the entries it checked by content, as
// RepairRebalancedFiles needs them.
func (ck *rebalanceChecker) check(ctx context.Context) (*RebalanceCheckResult, []contentChecked, error) {
	m := ck.m
	r := &RebalanceCheckResult{UploadID: m.UploadID}
	if m.RebalanceCheck != nil {
		r.CheckedBy = m.RebalanceCheck.CargoshipVersion
		r.Accepted = slices.Clone(m.RebalanceCheck.Unresolved)
		return r, nil, nil
	}
	r.cleared, r.unknown, r.failed = map[entryKey]bool{}, map[entryKey]bool{}, map[entryKey]bool{}
	var entries []*FileEntry
	for i := range m.Files {
		f := &m.Files[i]
		if f.RebalancedFrom != "" || !IsRebalanceChunkKey(m.Prefix, m.Bucket, f.S3Key) {
			continue
		}
		if ck.only != nil && !slices.Contains(ck.only, uploadOfKey(m.Prefix, m.Bucket, f.S3Key)) {
			continue
		}
		entries = append(entries, f)
	}
	r.Unrecorded = len(entries)
	if len(entries) == 0 {
		return r, nil, nil
	}

	var left []contentChecked
	for _, f := range entries {
		v, err := ck.order(ctx, f)
		if err != nil {
			return nil, nil, err
		}
		if v == orderClean {
			r.ByOrder++
			r.cleared[entryKeyOf(f)] = true
			continue
		}
		marked, err := ck.marked(ctx, f.S3Key)
		if err != nil {
			return nil, nil, err
		}
		if marked {
			r.ByMark++
			r.cleared[entryKeyOf(f)] = true
			continue
		}
		left = append(left, contentChecked{f: f, verdict: v})
	}
	if len(left) == 0 {
		return r, nil, nil
	}

	// Each chunk is read once, for the members of it the content checks need.
	// A repair reads the candidates of an entry with a checksum too, to find
	// the original that holds the bytes it records.
	want := map[string]map[string]int64{}
	need := func(key string, f *FileEntry) {
		if want[key] == nil {
			want[key] = map[string]int64{}
		}
		want[key][memberName(f)] = memberSize(f)
	}
	for _, p := range left {
		need(p.f.S3Key, p.f)
		if ck.repair || expectedHash(m, p.f) == "" {
			for _, o := range ck.candidates(p.f) {
				need(o, p.f)
			}
		}
	}
	for _, key := range sortedKeys(want) {
		got, err := ck.readMembers(ctx, key, want[key])
		if err != nil {
			return nil, nil, err
		}
		ck.chunks[key] = got
	}

	for i := range left {
		p := &left[i]
		p.found, p.vouched = ck.vouch(p.f, ck.chunks)
		switch {
		case p.vouched:
			r.ByContent++
			r.cleared[entryKeyOf(p.f)] = true
		case p.found.misbalanced:
			r.Misbalanced = append(r.Misbalanced, p.found.MovedFile)
			r.failed[entryKeyOf(p.f)] = true
		case p.verdict == orderAtRisk:
			r.Unresolved = append(r.Unresolved, p.found.MovedFile)
			r.failed[entryKeyOf(p.f)] = true
		default:
			// #2032 review round 3, L1: a backup a lifecycle rule archived
			// is restored to be read, as an archived chunk is.
			if b := ck.backups[uploadOfKey(m.Prefix, m.Bucket, p.f.S3Key)]; b != nil && len(b.archived) > 0 {
				p.found.Why = strings.Join(b.archived, "; ") + "; and " + p.found.Why
				for _, a := range b.archived {
					if !slices.Contains(r.ArchivedBackups, a) {
						r.ArchivedBackups = append(r.ArchivedBackups, a)
					}
				}
			}
			r.OrderUnknown = append(r.OrderUnknown, p.found.MovedFile)
			r.unknown[entryKeyOf(p.f)] = true
		}
	}
	return r, left, nil
}

// rebalanceChecker holds what CheckRebalancedFiles has read of m's bucket.
type rebalanceChecker struct {
	c          RebalanceCheckClient
	m          *Manifest
	bucket     string
	readPrefix string
	keys       *ObjectKeys // where m's chunks are, as restore reads them
	repair     bool        // for RepairRebalancedFiles
	only       []string    // CheckRebalancedFilesUnder's uploads; nil checks every entry
	e1         *bool
	backups    map[string]*backupInfo // by upload ID
	marks      map[string]bool        // by chunk key, as recorded
	chunks     map[string]*chunkRead  // by chunk key, as recorded
	bounds     chunkBounds            // on the decodes of m's chunks (#2725)
}

// newRebalanceChecker is a checker of m, read from bucket and readPrefix.
func newRebalanceChecker(c RebalanceCheckClient, m *Manifest, bucket, readPrefix string, repair bool) *rebalanceChecker {
	return &rebalanceChecker{c: c, m: m, bucket: bucket, readPrefix: readPrefix, keys: NewObjectKeys(m, readPrefix),
		repair: repair, backups: map[string]*backupInfo{}, marks: map[string]bool{}, chunks: map[string]*chunkRead{}}
}

// backupInfo is what the compaction backups beside an upload's manifest
// show: whether one is stored, at each key the manifest may have
// (backupKeys), and the manifests they hold. A version a release before
// v0.44.0 stored at "<prefix>//uploads/" (#1012) has its manifest there, and
// a prune before v0.52.0 left its backup beside it; a later prune stores one
// at "<prefix>/uploads/" (#2032 review round 2). One such a release stored
// under s3://b//p has its manifest under "/p/uploads/" (#2132), and a prune
// of it up to v0.43.1 its backup beside it (#2144).
type backupInfo struct {
	keys       []string    // the backups stored, by backupKeys
	ms         []*Manifest // the manifests they hold
	unreadable bool        // one is gone at its GET, archived, or isn't a manifest
	archived   []string    // of each one archived, what it is and to restore it
}

// order is what rule 3 of the #1940 design says of f, an entry naming the
// rebalance chunk R = uploads/U/... of m, whose upload is V. A balance is
// clean when it ran on a manifest of one upload's chunks: when the upload it
// balanced, U, was never compacted, or was compacted after, which a backup of
// U's plain manifest, before the compaction, naming R shows. Each prune that
// compacted U left such a backup beside U's manifest. A balance of V or of
// a merged member is judged alike (#2032 review round 2, F2): by the
// backup's content, not its LastModified, which a copy of the archive
// rewrites.
func (ck *rebalanceChecker) order(ctx context.Context, f *FileEntry) (orderVerdict, error) {
	m := ck.m
	u := uploadOfKey(m.Prefix, m.Bucket, f.S3Key)
	own := u == m.UploadID
	e1 := own && ck.namesOtherUploads()
	if own && !e1 && m.PreviousManifestID != "" {
		return orderClean, nil // an incremental version: never a compaction's output, nor balanced as one
	}
	// #2032 review round 2, F1: a full version that names only its own
	// chunks may have been compacted, and then balanced by a release from
	// v0.31.0 to v0.51.1, which dropped the other uploads' chunks it read
	// files from: only its backup tells.
	b, err := ck.backup(ctx, u)
	if err != nil {
		return 0, err
	}
	switch {
	case len(b.keys) == 0 && e1:
		return orderUnknown, nil // §5.1: the backup is gone
	case len(b.keys) == 0:
		// Never compacted; or compacted and its backup gone: a merged member
		// (§5.2's residual), or a full version an old balance left naming
		// only its own chunks, which can't be told from one never compacted
		// (#2032 review round 3's accepted residual).
		return orderClean, nil
	}
	// Of two backups, either clears the entry only as one of a plain
	// manifest that names R: one that names other uploads is a relocated
	// copy's, or a later compaction's, multi-upload already.
	// #2032 review round 3, M1: R and the keys a backup names are compared
	// relative to the prefix each manifest records. A backup is a copy of the
	// manifest as stored, so a version moved here from another prefix
	// (#1032), then compacted, has a backup that records that prefix.
	// Round 4, Low B: or as the objects they resolve to. A balance before
	// v0.42.0 of a version moved into a nested prefix recorded R's full key
	// under the prefix the version was written at.
	r, abs := relKey(m.Prefix, m.Bucket, f.S3Key), ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)
	v := orderAtRisk
	for _, bm := range b.ms {
		if !namesOtherUploads(bm) && namesKey(bm, r, abs) {
			v = orderClean // balanced while plain, then compacted
		}
	}
	// A backup stored that can't be read clears nothing: what it holds may
	// say at risk. What the others hold may still say so.
	if b.unreadable && (v == orderClean || len(b.ms) == 0) {
		return orderUnknown, nil
	}
	return v, nil
}

// namesOtherUploads reports, once, whether m names a chunk of an upload but
// its own (E1).
func (ck *rebalanceChecker) namesOtherUploads() bool {
	if ck.e1 == nil {
		e1 := namesOtherUploads(ck.m)
		ck.e1 = &e1
	}
	return *ck.e1
}

// NamesOtherUploads reports whether m names, by a file's or a chunk's key, a
// chunk under another upload's uploads/<id>/, as a version dataset prune
// compacted does: it lists the chunks of the versions it merged. Such a
// manifest's shard statistics count only its own version's chunks
// (MergeChain doesn't recompute them), so list and info sum its chunks for
// its compressed size (#2679).
func NamesOtherUploads(m *Manifest) bool { return namesOtherUploads(m) }

// namesOtherUploads reports whether m names, by Files[].S3Key or
// Chunks[].S3Key, a chunk under another upload's uploads/<id>/: a compaction
// does, merging its versions. The deduplication index isn't read
// (FileReferences): its keys are the upload's own, and go stale.
func namesOtherUploads(m *Manifest) bool {
	other := func(key string) bool {
		u := uploadOfKey(m.Prefix, m.Bucket, key)
		return u != "" && u != m.UploadID
	}
	for i := range m.Chunks {
		if other(m.Chunks[i].S3Key) {
			return true
		}
	}
	for i := range m.Files {
		if other(m.Files[i].S3Key) {
			return true
		}
	}
	return false
}

// namesKey reports whether m names, in a file's or a chunk's key, the key
// that is rel relative to its manifest's prefix (relKey) and resolves to abs
// (ResolveObjectKey): a key of m equal to it relative to the prefix m
// records, or resolving to the same object.
func namesKey(m *Manifest, rel, abs string) bool {
	names := func(key string) bool {
		return relKey(m.Prefix, m.Bucket, key) == rel || ResolveObjectKey(m.Prefix, m.Bucket, key) == abs
	}
	for i := range m.Chunks {
		if names(m.Chunks[i].S3Key) {
			return true
		}
	}
	for i := range m.Files {
		if names(m.Files[i].S3Key) {
			return true
		}
	}
	return false
}

// relKey is key, of a manifest that records prefix and bucket, resolved
// under prefix (ResolveObjectKey) and relative to it: "uploads/<id>/...",
// whatever the prefix. A key at the legacy "<prefix>//uploads/" keeps its
// extra slash (#2032 review round 4, Low A): it is another object than the
// one at "<prefix>/uploads/", and a backup and a compaction copy keys as
// they are, so the two forms of a key mix only where a balance before
// v0.42.0 reused a chunk's name.
func relKey(prefix, bucket, key string) string {
	k := ResolveObjectKey(prefix, bucket, key)
	if p := strings.Trim(prefix, "/"); p != "" {
		k = strings.TrimPrefix(k, p+"/")
	}
	return k
}

// uploadOfKey is the <id> of the uploads/<id>/ a chunk key of a manifest
// that records prefix and bucket is under, "" when it isn't under one.
func uploadOfKey(prefix, bucket, key string) string {
	rel := ResolveObjectKey(prefix, bucket, key)
	if p := strings.Trim(prefix, "/"); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(rel, p+"/"); !ok {
			return ""
		}
	}
	rel = strings.TrimLeft(rel, "/")
	rest, ok := strings.CutPrefix(rel, "uploads/")
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	return id
}

// backup HEADs, once, the compaction backups beside upload id's manifest, at
// each key it may have (backupKeys), and reads each one stored. A HEAD or a
// GET that fails but as a missing object's does is an error: a backup that
// may be stored isn't taken as gone. One a HEAD finds and a GET then doesn't,
// or that isn't a manifest, is unreadable.
func (ck *rebalanceChecker) backup(ctx context.Context, id string) (*backupInfo, error) {
	if b := ck.backups[id]; b != nil {
		return b, nil
	}
	b := &backupInfo{}
	class := map[string]string{} // by key: the storage class its HEAD gave
	for _, key := range ck.backupKeys(id) {
		head, err := ck.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(ck.bucket), Key: aws.String(key)})
		switch {
		case err == nil:
			b.keys = append(b.keys, key)
			class[key] = string(head.StorageClass)
		case !isNotFound(err):
			return nil, fmt.Errorf("couldn't check for the compaction backup s3://%s/%s, which tells when upload %s "+
				"was balanced (#1940): %w", ck.bucket, key, id, err)
		}
	}
	for _, key := range b.keys {
		bm, archived, err := ck.readBackup(ctx, key, class[key])
		if err != nil {
			return nil, err
		}
		if archived != "" {
			b.archived = append(b.archived, archived)
		}
		if bm == nil {
			b.unreadable = true
			continue
		}
		b.ms = append(b.ms, bm)
	}
	ck.backups[id] = b
	return b, nil
}

// backupKeys are the keys a compaction backup of upload id may have, beside
// its manifest: under each of UploadsPrefixes(readPrefix), then, for m
// recording the prefix "/p" (IsRootedPrefix) and read from p, under
// "/p/uploads/" (rootedUploadsPrefixOf), or "/p//uploads/" for one that
// records "/p/" (#2545). A release before v0.44.0 stored an upload to
// s3://b//p there, and a prune of it, up to v0.43.1, left its backup beside
// it. Missing it, the check took a version a balance from
// v0.42.0 to v0.43.1 then left naming only its own chunks for one never
// compacted, and its files for clean (#2144). It is HEADed whether or not a
// listing found m under it (HeldRooted): a member prune merged into m may
// be there, and the HEAD only costs a request. m read from another prefix
// is a copy, whose objects are under that one, as ObjectKeys reads them.
func (ck *rebalanceChecker) backupKeys(id string) []string {
	name := ManifestFileNameGZ + CompactionBackupSuffix
	keys := uploadKeyCandidates(ck.readPrefix, id, name)
	if IsRootedPrefix(ck.m.Prefix) && NormalizePrefix(ck.readPrefix) == NormalizePrefix(ck.m.Prefix) {
		keys = append(keys, rootedUploadsPrefixOf(ck.m.Prefix)+id+"/"+name)
	}
	return keys
}

// readBackup reads the compaction backup at key, of the storage class its
// HEAD gave: nil when it is gone, is archived, or isn't a manifest.
// archived, when it is, says so and to restore it (#2032 review round 3,
// L1).
func (ck *rebalanceChecker) readBackup(ctx context.Context, key, headClass string) (m *Manifest, archived string, err error) {
	out, err := ck.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(ck.bucket), Key: aws.String(key)})
	if class, tier, ok := archivedObject(err); ok {
		if class == "" {
			class = headClass // a store whose error names no class
		}
		return nil, archivedBackupDetail(ck.bucket, key, class, tier), nil
	}
	switch {
	case isNotFound(err):
		return nil, "", nil
	case err != nil:
		return nil, "", fmt.Errorf("couldn't read the compaction backup s3://%s/%s (#1940): %w", ck.bucket, key, err)
	}
	data, err := io.ReadAll(io.LimitReader(out.Body, MaxManifestObjectBytes))
	_ = out.Body.Close()
	if err != nil {
		return nil, "", fmt.Errorf("couldn't read the compaction backup s3://%s/%s (#1940): %w", ck.bucket, key, err)
	}
	bm, err := FromJSONAuto(data)
	if err != nil {
		return nil, "", nil //nolint:nilerr // a backup that isn't a manifest clears nothing; order() says so
	}
	return bm, "", nil
}

// archivedBackupDetail says that the compaction backup at key is archived,
// in class (and, of INTELLIGENT_TIERING, tier), and to restore it. A restore
// of the dataset doesn't restore it, so it names S3's RestoreObject, as prune
// does of a backup it can't read (pendingBackupsOf).
func archivedBackupDetail(bucket, key, class, tier string) string {
	in := "an archival storage class"
	if class != "" {
		in = "the " + class + " storage class"
	}
	if tier != "" {
		in += ", in its " + tier + " tier"
	}
	return fmt.Sprintf("the compaction backup s3://%s/%s is in %s and can't be read until it is restored: "+
		"restore it (S3 RestoreObject), then run verify --deep again", bucket, key, in)
}

// objectKey is the key the chunk recorded as key is read at first; restore
// reads it at that key's ObjectKeys.Alternates when it isn't there.
func (ck *rebalanceChecker) objectKey(key string) string {
	return ck.keys.Key(key)
}

// marked reports, HEADing it once, whether the chunk recorded as key carries
// the mark of a balance of v0.52.0 or later (RebalanceChunkMetaKey).
func (ck *rebalanceChecker) marked(ctx context.Context, key string) (bool, error) {
	if v, ok := ck.marks[key]; ok {
		return v, nil
	}
	obj := ck.objectKey(key)
	head, _, err := ReadAtAlternates(obj, ck.keys.Alternates(obj), func(k string) (*s3.HeadObjectOutput, error) {
		return ck.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(ck.bucket), Key: aws.String(k)})
	})
	if err != nil && !isNotFound(err) {
		return false, fmt.Errorf("couldn't HEAD the balance's chunk s3://%s/%s (#1940): %w", ck.bucket, obj, err)
	}
	v := err == nil && head.Metadata[RebalanceChunkMetaKey] == RebalanceChunkByKey
	ck.marks[key] = v
	return v, nil
}

// candidates are the chunks of m, as recorded, that may be f's original: not
// a rebalance chunk, and listing f's path.
func (ck *rebalanceChecker) candidates(f *FileEntry) []string {
	var keys []string
	for i := range ck.m.Chunks {
		c := &ck.m.Chunks[i]
		if IsRebalanceChunkKey(ck.m.Prefix, ck.m.Bucket, c.S3Key) {
			continue
		}
		for _, p := range c.FilePaths {
			if p == f.Path {
				keys = append(keys, c.S3Key)
				break
			}
		}
	}
	return keys
}

// chunkMember is a tar member a check read: its header, where its data
// starts in the chunk's tar stream (FileEntry.ArchiveOffset), and the
// SHA-256 of its bytes when its size is the one wanted.
type chunkMember struct {
	hdr    *tar.Header
	offset int64
	sum    string
	read   bool
}

// chunkRead is what a check read of one chunk: the members it wanted, or why
// it couldn't be read.
type chunkRead struct {
	members  map[string]*chunkMember
	archived string // the archived chunk's detail, "" when it was read
}

// compressedSize is the CompressedSize m records for the chunk at key, 0
// when it lists none there.
func (ck *rebalanceChecker) compressedSize(key string) int64 {
	want := ResolveObjectKey(ck.m.Prefix, ck.m.Bucket, key)
	for i := range ck.m.Chunks {
		if c := &ck.m.Chunks[i]; ResolveObjectKey(ck.m.Prefix, ck.m.Bucket, c.S3Key) == want {
			return c.CompressedSize
		}
	}
	return 0
}

// readMembers reads the chunk recorded as key, and hashes those of its
// members named in want whose size is the one want gives: the bytes stream
// through the hash, so a large file isn't held in memory. A chunk that isn't
// stored has no members; one in an archival class that isn't restored says
// so. The read is bounded as deep verify's is (CSH-SEC-003), and its decode
// by what m records the chunk holds, as restore's is (#2725).
func (ck *rebalanceChecker) readMembers(ctx context.Context, key string, want map[string]int64) (*chunkRead, error) {
	obj := ck.objectKey(key)
	got := &chunkRead{members: map[string]*chunkMember{}}
	out, at, err := ReadAtAlternates(obj, ck.keys.Alternates(obj), func(k string) (*s3.GetObjectOutput, error) {
		return ck.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(ck.bucket), Key: aws.String(k)})
	})
	if isNotFound(err) {
		return got, nil
	}
	if class, tier, ok := archivedObject(err); ok {
		got.archived = archivedDetail("its chunk", obj, class, tier)
		return got, nil
	}
	if err != nil {
		return nil, fmt.Errorf("couldn't read chunk s3://%s/%s to check a balanced file (#1940): %w", ck.bucket, obj, err)
	}
	defer func() { _ = out.Body.Close() }()
	obj = at
	what := "chunk object " + obj
	limit := objectReadLimit(ck.compressedSize(key))
	if err := checkContentLength(out.ContentLength, limit, what); err != nil {
		return nil, fmt.Errorf("couldn't read chunk s3://%s/%s (#1940): %w", ck.bucket, obj, err)
	}
	var in io.Reader = &limitedBody{r: out.Body, max: limit, what: what}
	switch chunkCompression(obj, ck.m.CompressionType) {
	case "zstd":
		dec, err := zstdlimit.NewReader(in, zstd.WithDecoderConcurrency(1)) // #2303
		if err != nil {
			return nil, fmt.Errorf("couldn't decode chunk s3://%s/%s (#1940): %w", ck.bucket, obj, err)
		}
		defer dec.Close()
		in = dec
	case "gzip":
		gz, err := gzip.NewReader(in)
		if err != nil {
			return nil, fmt.Errorf("couldn't decode chunk s3://%s/%s (#1940): %w", ck.bucket, obj, err)
		}
		defer func() { _ = gz.Close() }()
		in = gz
	}
	// #2725: a chunk of zstd RLE blocks decodes to terabytes ahead of the
	// members wanted; one that decodes past what m records it holds isn't
	// the chunk recorded, and fails the check (#2701).
	in = decodeBounded(in, ck.bounds.of(ck.m, key))
	// After tr.Next() reads a header, the count is where the member's data
	// starts, as the archiver records it (#436).
	cr := &countingReader{r: in}
	tr := tar.NewReader(cr)
	for len(got.members) < len(want) {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("couldn't read chunk s3://%s/%s (#1940): %w", ck.bucket, obj, err)
		}
		size, ok := want[hdr.Name]
		if !ok || got.members[hdr.Name] != nil {
			continue
		}
		mem := &chunkMember{hdr: hdr, offset: cr.n}
		if hdr.Size == size {
			// Bounded by the size the entry records, which the header's
			// matches (CSH-SEC-003).
			h := sha256.New()
			if _, err := io.CopyN(h, tr, size); err != nil {
				return nil, fmt.Errorf("couldn't read %s in chunk s3://%s/%s (#1940): %w", hdr.Name, ck.bucket, obj, err)
			}
			mem.sum, mem.read = hex.EncodeToString(h.Sum(nil)), true
		}
		got.members[hdr.Name] = mem
	}
	return got, nil
}

// vouchResult is what the content of an entry showed.
type vouchResult struct {
	MovedFile
	misbalanced bool
}

// vouch checks f's bytes in its rebalance chunk, chunks[f.S3Key], against
// its checksum, or, with none, against its copy in its original chunk. ok is
// true when they are vouched for.
func (ck *rebalanceChecker) vouch(f *FileEntry, chunks map[string]*chunkRead) (vouchResult, bool) {
	name := memberName(f)
	res := vouchResult{MovedFile: MovedFile{Path: f.Path, Key: f.S3Key}}
	if c := chunks[f.S3Key]; c.archived != "" {
		res.Why = c.archived
		res.Archived = []string{ck.objectKey(f.S3Key)}
		return res, false
	}
	moved := chunks[f.S3Key].members[name]
	if moved == nil {
		res.Why = "its chunk doesn't hold it, or isn't stored"
		return res, false
	}
	size := memberSize(f)
	if !moved.read {
		res.misbalanced = true
		res.Why = fmt.Sprintf("its chunk holds %d bytes of it, and its entry records %d", moved.hdr.Size, size)
		return res, false
	}
	if want := expectedHash(ck.m, f); want != "" {
		if strings.EqualFold(moved.sum, want) {
			return res, true
		}
		res.misbalanced = true
		res.Why = "its bytes don't match its recorded SHA-256"
		return res, false
	}
	var matches, archived []string
	for _, o := range ck.candidates(f) {
		if chunks[o].archived != "" {
			archived = append(archived, o)
			res.Archived = append(res.Archived, ck.objectKey(o))
			continue
		}
		if c := chunks[o].members[name]; c != nil && c.read && sameSecond(c.hdr.ModTime, f.ModTime) {
			matches = append(matches, o)
		}
	}
	switch len(matches) {
	case 0:
		res.Why = "no per-file checksum, and no stored chunk of the manifest holds it with its size and mtime"
		if len(archived) > 0 {
			res.Why += fmt.Sprintf(" that can be read; archived, and not restored: %s. Restore them, then run "+
				"verify --deep again", strings.Join(archived, ", "))
		}
		return res, false
	case 1:
	default:
		first := chunks[matches[0]].members[name].sum
		for _, o := range matches[1:] {
			if chunks[o].members[name].sum != first {
				res.Why = fmt.Sprintf("no per-file checksum, and %d stored chunks hold it with its size and mtime, "+
					"with different bytes: %s", len(matches), strings.Join(matches, ", "))
				return res, false
			}
		}
	}
	res.Original = matches[0]
	if chunks[matches[0]].members[name].sum == moved.sum {
		return res, true
	}
	res.misbalanced = true
	res.Why = "its bytes differ from those of its original chunk"
	return res, false
}

// sameSecond reports whether a tar header's mtime, a, is an entry's, b, to
// the second. A header the archiver writes holds b rounded to the nearest
// second (archive/tar, with no format chosen), so the two are less than a
// second apart, either way.
func sameSecond(a, b time.Time) bool {
	return a.Sub(b).Abs() < time.Second
}

// expectedHash is the SHA-256 f's bytes must have, "" when nothing records
// one: its per-file checksum, or a duplicate's hash of its original, by
// which restore finds it (#970).
func expectedHash(m *Manifest, f *FileEntry) string {
	if f.TotalParts > 1 {
		return "" // a part of a split file: the checksum is the whole file's
	}
	if f.Checksum != "" && (m.ChecksumAlgorithm == "" || m.ChecksumAlgorithm == ChecksumAlgorithmSHA256) {
		return f.Checksum
	}
	if f.IsDuplicate && f.DuplicateOfHash != "" {
		return f.DuplicateOfHash
	}
	return ""
}

// memberName is the tar member that holds f: its path, or for a part of a
// split file, the part's name.
func memberName(f *FileEntry) string {
	if f.TotalParts > 1 {
		return fmt.Sprintf("%s.part%d", f.Path, f.PartIndex)
	}
	return f.Path
}

// memberSize is the size of the tar member that holds f: a split file's
// part holds Length bytes of it.
func memberSize(f *FileEntry) int64 {
	if f.TotalParts > 1 && f.Length > 0 {
		return f.Length
	}
	return f.Size
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
