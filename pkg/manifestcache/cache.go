// Package manifestcache persists the manifest of a completed upload locally so a
// later incremental sync can compute a delta without reading the previous manifest
// back from S3.
//
// It exists for the write-only fleet agent (#604). A strict write-only identity has
// PutObject but no GetObject on its own data, so `downloadLatestManifest` fails and
// ComputeDelta runs against a nil previous manifest — which marks every file New and
// re-uploads the entire source every cycle. That is correct but unusable past a few
// hundred GB. A locally cached manifest restores incremental behaviour without
// granting the agent read access to its own archive.
//
// # Trust posture
//
// The cache is a claim about what is already in S3, and a wrong claim means files are
// silently never uploaded. Every guard here therefore fails CLOSED: any doubt about an
// entry (missing, truncated, corrupt, written by a different schema, describing a
// different destination, or simply too old) makes Load reject it, and the caller falls
// back to a full sync. A full re-upload is expensive; a wrongly skipped file is data
// loss, so the asymmetry is deliberate. An entry refused only for its age (ErrExpired)
// may be read again with LoadExpired, and trusted again with Refresh, only by a caller
// that has just listed every data object it names as stored, and the manifest of every
// version a restore of its version reads (#1757).
//
// The cache is never authoritative. Callers must prefer the manifest in S3 whenever
// they can read it, and use the cache only as a fallback.
package manifestcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// SchemaVersion is the on-disk format version of a cache entry. Load rejects any
// entry written by a different version rather than guessing at its meaning, so this
// must be bumped whenever Entry's semantics change.
//
// 2: the entry holds the EFFECTIVE manifest — the whole dataset as of that cycle — not
// the raw per-cycle manifest. Version 1 stored the raw one, which lists only that
// cycle's increment, so a following cycle diffed against a near-empty file set and
// re-uploaded everything (#691). A v1 entry is rejected by Load, which costs one full
// sync and then self-corrects.
//
// The cache is a cache (#3170): an entry at an older schema is refused by every read,
// LoadIdentity's included, as no reason to refuse the cycle, and the next Save writes
// over it, with what the cycle read again. It kept its dataset identity for
// LoadIdentity (#1586), which the alpha reset dropped: a write-only writer whose entry
// is older starts a new dataset. An entry at a newer schema is a later release's, and
// is refused, and never written over (newerSchema, refuseOverLater).
const SchemaVersion = 2

// DefaultMaxAge bounds how long a cached manifest is trusted. The cache cannot detect
// that objects it vouches for were deleted, expired by a lifecycle rule, or lost, so
// trusting one indefinitely would let such a gap persist forever. Expiring it makes the
// writer re-establish the real contents of the destination: by listing them (#1757),
// or with a full sync.
const DefaultMaxAge = 30 * 24 * time.Hour

// ErrExpired is returned, wrapped, by Load for an entry that passed every other check
// and is refused only because it is older than maxAge (#1757). It is no reason for a
// full sync by itself: the caller may read the entry with LoadExpired, check it against
// what is stored, and trust it again with Refresh. A caller that doesn't check it treats
// it as any other refusal.
var ErrExpired = errors.New("manifestcache: the entry has expired")

// ErrNotFound reports that no cache entry exists for a key. It is an ordinary
// condition — the first sync of a source always hits it — and is distinguished from a
// rejected entry so callers can log the two differently.
var ErrNotFound = errors.New("manifestcache: no entry")

// Key identifies the destination a cached manifest describes. All four fields take
// part in both the filename and the integrity check: an entry whose stored key does
// not match the requested one is rejected, so a cache written for one
// bucket/prefix/source/writer can never satisfy a lookup for another.
type Key struct {
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	SourcePath string `json:"source_path"`
	WriterID   string `json:"writer_id"`
}

// filename derives the on-disk name for a key. The digest keeps arbitrary bucket
// names, prefixes and absolute source paths out of the filesystem namespace; the key
// is stored inside the file and re-verified on load, so the digest is a lookup
// shortcut and never the thing that establishes identity.
func (k Key) filename() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q|%q|%q|%q", k.Bucket, k.Prefix, k.SourcePath, k.WriterID)))
	return hex.EncodeToString(sum[:16]) + ".json"
}

// sha256Hex is the digest form recorded in and verified from Entry.ManifestSHA256.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Entry is one cached manifest together with everything needed to decide whether it
// can still be trusted.
type Entry struct {
	// Floor is the format floor the entry meets (#3166): floor.Mark, which
	// Save writes. An entry without it, as one a release before v0.58.0
	// wrote, is refused with floor.Message by every read.
	Floor            string          `json:"format_floor"`
	SchemaVersion    int             `json:"schema_version"`
	Key              Key             `json:"key"`
	CachedAt         time.Time       `json:"cached_at"`
	CargoshipVersion string          `json:"cargoship_version,omitempty"`
	UploadID         string          `json:"upload_id"`
	ManifestSHA256   string          `json:"manifest_sha256"`
	Manifest         json.RawMessage `json:"manifest"`
	// View is what Manifest, a view of the dataset merged from its versions
	// (manifest.MergeView), knows of its entries that its JSON doesn't keep
	// (manifest.MarshalViewState, #2704): the prefix and bucket each older
	// version records, whether a key is a full key or one a direct upload
	// before #2052 stored under the prefix as path.Join cleaned it, and the
	// format version that wrote each chunk. Read from Manifest alone, the
	// view resolved such keys by its newest version's prefix and format, at
	// objects that were never written, so the writer took their files for
	// lost and uploaded a full version. ViewSHA256 is its digest, checked as
	// ManifestSHA256 is. It is optional, as Chain is: an entry without it,
	// as one written before v0.55.0, or a view that knows nothing more, is
	// read from Manifest alone, as before.
	View       json.RawMessage `json:"view,omitempty"`
	ViewSHA256 string          `json:"view_sha256,omitempty"`
	// Chain is the upload IDs of the versions the manifest's dataset chains
	// through, newest (UploadID) first, back to its full version, when the
	// writer knows them all (#1757). Save extends it from the entry before;
	// it is empty when that entry didn't record it, as one written before
	// v0.52.0 doesn't, until the writer's next full version. It is optional,
	// so it needs no schema bump: a build that doesn't know it ignores it.
	Chain []string `json:"chain,omitempty"`
	// Stamps are the manifest objects of the versions of Chain, by upload
	// ID, as S3 reported each when the writer stored it, or as the writer
	// listed it when it re-validated the entry (#1830). A writer that can't
	// read its manifests compares them with a listing, so a manifest
	// replaced in place, by other bytes or by a copy of another version's
	// manifest, isn't trusted. A version whose write didn't report its
	// object has none. It is optional, as Chain is.
	Stamps map[string]manifest.ObjectStamp `json:"stamps,omitempty"`
	// Listed is the time S3 listed the manifest of the entry's version as
	// written, as the writer listed it once it stored it (#1861). A writer
	// that can't read its manifests takes a `cargoship balance --execute`
	// chunk stored at that time or after for a balance since the entry. It
	// is zero when the writer couldn't list it, for a full version, and for
	// an entry written before it was kept. It is optional, as Chain is.
	Listed time.Time `json:"listed,omitzero"`
	// Emptied are the versions the entry's dataset reads files from whose
	// roots the writer found empty after a balance since the entry, which
	// it took for one that moved their objects into a later version's root,
	// not for a delete (#1861). The writer can't read the manifest the
	// balance rewrote, so its dataset still names the objects where they
	// were: it judges each such version once, not again at every cycle,
	// when the balance is no longer since the entry. It is optional, as
	// Chain is.
	Emptied []string `json:"emptied,omitempty"`
	// KMS is set when S3 reported SSE-KMS (aws:kms or aws:kms:dsse) on a
	// write of the cycle that stored the entry's version, as it does for a
	// bucket whose default encryption is SSE-KMS (#1952 review G3). Such an
	// object's ETag isn't the MD5 of its bytes, so a writer that can't read
	// its manifests finds a version whose manifest write it couldn't confirm
	// by its size alone. It is optional, as Chain is.
	KMS bool `json:"kms,omitempty"`
	// ChainUnread is why the writer couldn't read the chain of the entry's
	// version, an entry that records no Chain, when it tried: S3 or KMS
	// refused it a manifest that is stored (#2016 review, N2). Set, the
	// writer doesn't try again for this version, since a role that can't
	// read its manifests is refused every time. The entry the next version's
	// Save writes, and a recorded Chain, clear it. It is optional, as Chain
	// is.
	ChainUnread string `json:"chain_unread,omitempty"`
	// Pruned are the versions the entry's dataset reads files from that a
	// cycle found with objects under their roots but no final manifest, as a
	// `dataset prune` leaves a version whose manifest it removed (#1984). A
	// root found empty since is taken for one a balance emptied only when its
	// version is one of these: only a delete removes a manifest besides a
	// prune, and a balance never does. Each cycle that finds one adds it,
	// through RecordPruned, and Save keeps them for a version built on the
	// entry's. It is optional, as Chain is.
	Pruned []string `json:"pruned,omitempty"`
	// Compacted is the version Chain ends at when the writer cut the chain
	// there because a `dataset prune` compacted it, so it builds on nothing,
	// and its stamp is the compaction's (#2078). A manifest written over the
	// compaction, as a put-back of the backup the prune keeps beside it is,
	// builds on the versions the prune removed, which Chain no longer names,
	// so the writer holds that version's manifest to its stamp at every
	// cycle. Refresh and RecordChain set it (CompactedAt), and keep it while
	// Chain ends at it, and so does Save. A full version clears it. It is
	// optional, as Chain is: an entry without it is checked as before.
	Compacted string `json:"compacted,omitempty"`
	// EffectiveAt is the time a read by date (`restore --as-of`) counts the
	// entry's version from (manifest.EffectiveTimes, #3053): the newest time
	// of it and of the versions it continues, back to its full version, and
	// the time that full version records, with its not_before. A writer
	// that can't read its manifests records it as not_before on the full
	// version it stores in place of the entry's, which a read counts from
	// the entry's version only while that is stored. A writer that listed
	// its manifests records the time it counted over them
	// (WithEffectiveAt); otherwise Save extends it from the entry before. It
	// is zero when that entry didn't record it, as one written before
	// v0.57.0 doesn't, until the writer next lists its manifests or stores a
	// full version, which records the entry's version's own time, a lower
	// bound, when it can't list them. It is optional, as Chain is.
	EffectiveAt time.Time `json:"effective_at,omitzero"`
}

// Recorded is what an entry records of the dataset it describes, besides its
// manifest: Entry.Chain, Entry.Stamps, Entry.Listed, Entry.Emptied,
// Entry.KMS, Entry.ChainUnread, Entry.Pruned, Entry.Compacted and
// Entry.EffectiveAt.
type Recorded struct {
	Chain       []string
	Stamps      map[string]manifest.ObjectStamp
	Listed      time.Time
	Emptied     []string
	KMS         bool
	ChainUnread string
	Pruned      []string
	Compacted   string
	EffectiveAt time.Time
}

// recorded returns what e records besides its manifest.
func (e Entry) recorded() Recorded {
	return Recorded{Chain: e.Chain, Stamps: e.Stamps, Listed: e.Listed, Emptied: e.Emptied, KMS: e.KMS,
		ChainUnread: e.ChainUnread, Pruned: e.Pruned, Compacted: e.Compacted, EffectiveAt: e.EffectiveAt}
}

// CompactedOf is the Compacted of an entry whose Chain becomes chain, given
// set, a version the caller found compacted, which chain ends at, or "", and
// was, the Compacted of the entry before (#2078): set, or else was while
// chain still ends at it.
func CompactedOf(chain []string, set, was string) string {
	switch {
	case len(chain) == 0:
		return ""
	case set != "" && chain[len(chain)-1] == set:
		return set
	case set == "" && chain[len(chain)-1] == was:
		return was
	}
	return ""
}

// SaveOption changes what Save records.
type SaveOption func(*saveOptions)

type saveOptions struct {
	stamp        *manifest.ObjectStamp
	listedStamp  bool   // stamp is a listing's (WithListedStamp)
	held         string // the ETag of the bytes the entry caches, a listed stamp's
	listed       time.Time
	emptied      []string
	kms          bool
	keepCachedAt bool
	effectiveAt  time.Time
	effectiveAll bool
}

// WithStamp records stamp, the manifest object of the version Save saves as
// S3 reported it when the writer stored it (#1830): to the PUT of the bytes
// this writer sent, or to the GET that read them back. #3170 review, round
// 3, item 2: it is S3's word that it stores the bytes Save caches, so the
// entry is a sound replacement of the one it writes over
// (keep.Record.ReplaceSound).
func WithStamp(stamp manifest.ObjectStamp) SaveOption {
	return func(o *saveOptions) { o.stamp, o.listedStamp = &stamp, false }
}

// WithListedStamp records stamp, the manifest object of the version Save
// saves as a listing reported it, as WithStamp records one. held is the
// ETag of the bytes Save caches, as a PUT of them would get it, when known
// (manifest.SentObject.Expected), and "" otherwise. A listing is S3's word
// that it stores those bytes only when its ETag is held (#3170 review,
// round 3, item 2): then the entry is a sound replacement, as with
// WithStamp; otherwise, as under a KMS key, whose ETag isn't the bytes'
// MD5, the listing says nothing of the bytes, and Save writes over no
// entry it couldn't write over unstamped.
func WithListedStamp(stamp manifest.ObjectStamp, held string) SaveOption {
	return func(o *saveOptions) { o.stamp, o.listedStamp, o.held = &stamp, true, held }
}

// sound reports whether o's stamp ties the bytes Save caches to the store:
// a PUT's or a GET's of them, or a listing's whose ETag is theirs.
func (o saveOptions) sound() bool {
	return o.stamp != nil && (!o.listedStamp || manifest.SameETag(o.stamp.ETag, o.held))
}

// WithListed records listed as the entry's Listed: the time S3 listed the
// manifest of the version Save saves as written (#1861).
func WithListed(listed time.Time) SaveOption {
	return func(o *saveOptions) { o.listed = listed }
}

// WithEffectiveAt records at as the time a read by date counts the version
// from (Entry.EffectiveAt, #3053), as the caller counted it over the
// versions it listed: in place of the time Save extends from the entry
// before, which records none when it was written before v0.57.0, or for
// another version (the #3089 review, round 1). The version's own time
// counts too. complete says that the caller listed the versions and read
// each one it listed: a read by date counts over those, so at is the time
// it counts, which may be earlier than the one the entry before records,
// as for a stamped version deleted since (round 4). Otherwise at is a lower
// bound, and the time the entry before records counts too, when it is of
// the version the one saved is built on, or of that version itself (round
// 3): the caller says that it is a lower bound. Zero gives Save's.
func WithEffectiveAt(at time.Time, complete bool) SaveOption {
	return func(o *saveOptions) { o.effectiveAt, o.effectiveAll = at, complete }
}

// WithEmptied records ids as the entry's Emptied (#1861). Save keeps none of
// the entry it replaces: the caller passes those still to be recorded.
func WithEmptied(ids []string) SaveOption {
	return func(o *saveOptions) { o.emptied = ids }
}

// WithKMS records kms as the entry's KMS: whether S3 reported SSE-KMS on a
// write of the cycle that stored the version Save saves (#1952 review G3).
func WithKMS(kms bool) SaveOption {
	return func(o *saveOptions) { o.kms = kms }
}

// KeepCachedAt keeps the CachedAt of the entry Save replaces, when there is
// one, so an entry saved over one that had expired has expired too (#1952
// review). The caller then lists what it names before it trusts it, as for
// the entry it replaced (#1757).
func KeepCachedAt() SaveOption {
	return func(o *saveOptions) { o.keepCachedAt = true }
}

// Store is a directory of cache entries.
type Store struct {
	dir string
	// fsync makes each record renamed into place survive a power loss
	// (#2959); a test replaces its calls.
	fsync fsync.Ops
	// replaced are the notes of the records of each key a sound
	// replacement wrote over or removed, this release's own older form of
	// one or a damaged one (#3170 review, round 4, rule C), until
	// TakeReplaced takes them.
	mu       sync.Mutex
	replaced map[Key][]string
}

// noteReplaced records note, of a record of k a sound replacement wrote
// over or removed, for TakeReplaced.
func (s *Store) noteReplaced(k Key, note string) {
	if note == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replaced == nil {
		s.replaced = map[Key][]string{}
	}
	s.replaced[k] = append(s.replaced[k], note)
}

// TakeReplaced returns the notes of the records of k, its entry, last scan
// and record of the versions found rewritten, that a sound replacement
// wrote over or removed since the last call, each this release's own older
// form of the record or a damaged one (#3170 review, round 4, rule C), and
// forgets them: a cycle says each once, in the heartbeat of the cycle it
// happened in.
func (s *Store) TakeReplaced(k Key) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	notes := s.replaced[k]
	delete(s.replaced, k)
	return notes
}

// DefaultDir is the default cache location, alongside the resume state in
// ~/.cargoship. In the fleet container this path is the mounted `cargoship-state`
// volume, so the cache survives container restarts — without that it would be
// recreated empty on every restart and every first cycle would re-upload everything.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("manifestcache: resolve home directory: %w", err)
	}
	return filepath.Join(home, ".cargoship", "manifest-cache"), nil
}

// NewStore returns a Store rooted at dir, or at DefaultDir when dir is empty. The
// directory is not created until a Save needs it.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		d, err := DefaultDir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	return &Store{dir: dir}, nil
}

// Dir reports the directory the store writes to.
func (s *Store) Dir() string { return s.dir }

// Save writes m to the cache under k, replacing any existing entry. It holds k's entry
// lock across its read of the entry it replaces and its write, as Refresh does, so two
// agents sharing the cache directory can't write over each other's entry (#1757).
//
// m must be the EFFECTIVE manifest — the full dataset as of this cycle, not the
// increment this cycle uploaded. Storing the raw per-cycle manifest is what caused
// #691: the next cycle diffs against it, sees a near-empty file set, and re-uploads the
// whole source. A write-only agent cannot walk the chain to work this out later, so the
// merge has to happen before the entry is written.
//
// Call it only after an upload has fully succeeded. Caching a manifest for an upload
// that failed partway would record files as present that were never stored, and the
// next delta would skip them.
//
// The write is atomic (temp file then rename) so a crash mid-write leaves the previous
// entry intact rather than a truncated one.
//
// The entry's Chain is m's alone for a full version (no PreviousManifestID), and m's
// followed by the Chain of the entry it replaces when that entry is m's previous
// version and recorded one (#1757). Otherwise the chain isn't known, and none is
// recorded. Its Stamps are those the entry it replaces recorded of that chain, and
// m's own when WithStamp gives it (#1830). Its Listed and Emptied are what WithListed
// and WithEmptied give, and none otherwise (#1861), and its KMS what WithKMS gives
// (#1952 review G3). Its Pruned are those of the entry it replaces when m is that
// entry's version or built on it, and none otherwise (#1984). Its Compacted is the
// entry's while its Chain ends at it (#2078). Its View is what m knows of its entries
// beyond its JSON (manifest.MarshalViewState, #2704), which Load sets on the manifest
// it reads back. It is cached now, unless KeepCachedAt keeps the time of the entry it
// replaces.
func (s *Store) Save(k Key, m *manifest.Manifest, cargoshipVersion string, opts ...SaveOption) (err error) {
	if m == nil {
		return errors.New("manifestcache: save: nil manifest")
	}
	raw, err := m.ToCompactJSON() // #3166: with the format floor
	if err != nil {
		return fmt.Errorf("manifestcache: marshal manifest: %w", err)
	}
	view, err := manifest.MarshalViewState(m) // #2704
	if err != nil {
		return fmt.Errorf("manifestcache: %w", err)
	}
	unlock, err := s.lockEntry(k)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	var o saveOptions
	for _, opt := range opts {
		opt(&o)
	}
	before, beforeErr := s.entry(k)
	chain := chainOf(before, beforeErr, m)
	stamps := stampsOf(before, beforeErr, m, chain)
	if o.stamp != nil && len(chain) > 0 {
		if stamps == nil {
			stamps = make(map[string]manifest.ObjectStamp, 1)
		}
		stamps[m.UploadID] = *o.stamp
	}
	cachedAt := time.Now().UTC()
	if o.keepCachedAt && beforeErr == nil && !before.CachedAt.IsZero() {
		cachedAt = before.CachedAt
	}
	e := Entry{
		Floor:            floor.Mark,
		SchemaVersion:    SchemaVersion,
		Key:              k,
		CachedAt:         cachedAt,
		CargoshipVersion: cargoshipVersion,
		UploadID:         m.UploadID,
		ManifestSHA256:   sha256Hex(raw),
		Manifest:         raw,
		View:             view,
		Chain:            chain,
		Stamps:           stamps,
		Listed:           o.listed.UTC(),
		KMS:              o.kms,
		Pruned:           prunedOf(before, beforeErr, m),
		EffectiveAt:      effectiveOf(before, beforeErr, m, o.effectiveAt, o.effectiveAll), // #3053
	}
	if beforeErr == nil {
		e.Compacted = CompactedOf(chain, "", before.Compacted) // #2078
	}
	if len(o.emptied) > 0 {
		e.Emptied = slices.Sorted(slices.Values(o.emptied))
	}
	if len(view) > 0 {
		e.ViewSHA256 = sha256Hex(view)
	}
	// #3170 review, round 3, item 2: a stamp tied to the bytes the entry
	// caches is S3's word that it stores them, so the entry is a sound
	// replacement (keep.Record.ReplaceSound).
	return s.writeEntry(k, e, o.sound())
}

// prunedOf is the Pruned of the entry Save writes for m, given before, the
// entry it replaces, and the error reading it (#1984): before's, when m is
// before's version or built on it, as a version built on another reads what
// it read. A full version reads no other version's root.
func prunedOf(before Entry, err error, m *manifest.Manifest) []string {
	if err != nil || len(before.Pruned) == 0 || m.PreviousManifestID == "" ||
		before.UploadID != m.UploadID && before.UploadID != m.PreviousManifestID {
		return nil
	}
	return slices.Clone(before.Pruned)
}

// effectiveOf is the EffectiveAt of the entry Save writes for m, given
// before, the entry it replaces, the error reading it, and given, the time
// the caller counted (WithEffectiveAt) (#3053): when the caller gives it,
// the later of given and m's own time, when complete, as the caller
// counted it over every version it listed, which a read by date counts
// over (the #3089 review, round 4); otherwise the latest of those and, for
// a version built on before's or before's saved again, before's, as given
// is then a lower bound (round 3). When the caller gives none: for a full
// version, the time it records, with the not_before that records the time
// of the version it replaced; for a version built on before's, or before's
// saved again, the later of its own and before's, when before records it;
// zero otherwise.
func effectiveOf(before Entry, err error, m *manifest.Manifest, given time.Time, complete bool) time.Time {
	at := m.NewestCreatedAt().UTC()
	continued := err == nil && before.UploadID != "" &&
		(before.UploadID == m.PreviousManifestID || before.UploadID == m.UploadID)
	switch {
	case !given.IsZero():
		if given.After(at) {
			at = given.UTC()
		}
		if !complete && continued && before.EffectiveAt.After(at) {
			at = before.EffectiveAt.UTC()
		}
		return at
	case m.PreviousManifestID == "":
		return at
	case !continued || before.EffectiveAt.IsZero():
		return time.Time{}
	case before.EffectiveAt.After(at):
		return before.EffectiveAt.UTC()
	}
	return at
}

// chainOf is the Chain of the entry Save writes for m, given before, the entry
// it replaces, and the error reading it (#1757).
func chainOf(before Entry, err error, m *manifest.Manifest) []string {
	if m.PreviousManifestID == "" {
		return []string{m.UploadID}
	}
	switch {
	case err != nil || len(before.Chain) == 0:
		return nil
	case before.UploadID == m.UploadID: // the same version, saved again
		return before.Chain
	case before.UploadID == m.PreviousManifestID:
		return append([]string{m.UploadID}, before.Chain...)
	}
	return nil
}

// stampsOf is the Stamps of the entry Save writes for m with chain, before
// m's own: those before, the entry it replaces, recorded of chain (#1830).
func stampsOf(before Entry, err error, m *manifest.Manifest, chain []string) map[string]manifest.ObjectStamp {
	if err != nil || m.PreviousManifestID == "" && before.UploadID != m.UploadID {
		return nil
	}
	return stampsFor(before.Stamps, chain)
}

// stampsFor returns those of stamps of the versions of chain, or nil when
// there are none.
func stampsFor(stamps map[string]manifest.ObjectStamp, chain []string) map[string]manifest.ObjectStamp {
	var out map[string]manifest.ObjectStamp
	for _, id := range chain {
		st, ok := stamps[id]
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]manifest.ObjectStamp, len(chain))
		}
		out[id] = st
	}
	return out
}

// write installs e as the entry for k, over none or a sound one
// (writeEntry).
func (s *Store) write(k Key, e Entry) error { return s.writeEntry(k, e, false) }

// writeEntry installs e as the entry for k. sound is set for an entry S3's
// stamp of its bytes ties to the store, which writes over this release's
// own older form of the entry, and a damaged one, too (install).
func (s *Store) writeEntry(k Key, e Entry, sound bool) error {
	// json.Marshal, NOT MarshalIndent: indenting the entry also RE-INDENTS the embedded
	// json.RawMessage, so the manifest bytes on disk would no longer be the bytes the
	// digest Save took over and every Load would fail the checksum. The entry is
	// machine-read, so compactness costs nothing.
	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("manifestcache: marshal entry: %w", err)
	}
	return s.install(k, data, sound)
}

// install writes data, an entry's encoding, as the entry for k, whichever
// writer this is: Save, Refresh, RecordChain, RecordPruned,
// RecordChainUnread. #3170 review, round 3: it reads the entry first, and
// keeps one a read refuses as it is (keep.MustKeep), which is the error;
// it refused only a later release's. Round 4, rule C: sound, an entry S3's
// stamp of its bytes ties to the store, is a sound replacement of the
// entry, a cache's (keep.KindCache), so it writes over this release's own
// older form of the entry, and a damaged one, too, and notes that for
// TakeReplaced (keep.Record.ReplaceSound); it keeps one a later release
// wrote and one it can't read. The write is the new entry, over the old
// one's file, in one rename, never a removal first.
func (s *Store) install(k Key, data []byte, sound bool) error {
	// 0700 to match the 0600 entries below: the cache enumerates the source tree, so
	// it is owner-only rather than the 0755 used for less sensitive local state.
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	final := filepath.Join(s.dir, k.filename())
	if sound {
		note, err := s.entryRecord(k).ReplaceSound(func() error { return s.installEntry(final, data) })
		s.noteReplaced(k, note)
		return err
	}
	return s.entryRecord(k).Replace(func() error { return s.installEntry(final, data) })
}

// entryToChange reads k's entry, as entry does, for a writer that changes
// it in place: Refresh, RecordChain, RecordPruned and RecordChainUnread.
// One a read refuses is kept as it is (keep.MustKeep, #3170 review, round
// 3), and the error is that, which names its file, with the way on.
func (s *Store) entryToChange(k Key) (Entry, error) {
	e, err := s.entry(k)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Entry{}, s.entryRecord(k).Kept("written over", err)
	}
	return e, err
}

// entryRecord is the keep.Record of k's entry (#3170 review, round 3), read
// by readEntry.
func (s *Store) entryRecord(k Key) keep.Record {
	return keep.Record{Name: keep.CacheEntry, What: "the manifest cache entry", Path: filepath.Join(s.dir, k.filename()),
		Read:  func() error { return s.readEntry(k) },
		WayOn: cacheWayOn("remove it, and the next cycle that reads the store records the entry anew")}
}

// readEntry reads k's entry with every check LoadExpired makes, tagged by
// what it finds (keep.ClassOf). #3170 review, round 4, rule A: the format
// floor's check comes first (load), so an entry a later release wrote is
// refused as that, floor.ErrNewer, even where its body doesn't decode:
// round 3 read it as JSON first, and took one that didn't decode for
// damage. None is fs.ErrNotExist.
func (s *Store) readEntry(k Key) error {
	_, _, err := s.load(k, 0, loadAnyAge)
	if errors.Is(err, ErrNotFound) {
		return fs.ErrNotExist
	}
	return err
}

// viewClass is err, a read's refusal of an entry's view, tagged by what it
// found (#3170 review, round 4, rule A): an entry of this release's floor,
// whose view is of an older version, is its own older form, and one whose
// view doesn't match its digest or doesn't describe its manifest, as one of
// a later view version, is damage, a view being the cache's own record of
// what it read, read from S3 again, not a format of the manifest's (#2848).
func viewClass(err error) error {
	if errors.Is(err, keep.ErrOlder) || errors.Is(err, manifest.ErrOlderViewState) {
		return keep.AsOlder(err)
	}
	return keep.AsDamaged(err)
}

// cacheWayOn is the WayOn of a keep.Record of the cache (#3170 review,
// round 3): way, for one kept but a later release's, whose way on is to
// upgrade.
func cacheWayOn(way string) func(error) string {
	return func(err error) string {
		if errors.Is(err, floor.ErrNewer) {
			return ""
		}
		return way
	}
}

// installEntry writes data, an entry's encoding, as the entry at final,
// through a temp file and a rename, synced (#2959). install calls it
// through the entry's keep.Record.
func (s *Store) installEntry(final string, data []byte) error {
	tmp := final + ".tmp"
	// 0600: a manifest enumerates every path and size under the source tree, which is
	// more than other local users need to know about the data being archived.
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the store's own dir
	if err != nil {
		return fmt.Errorf("manifestcache: write temp entry: %w", err)
	}
	// #2959: synced before the rename, and the directory after it, or a power
	// loss can leave a zero-length entry, which forks a fleet writer's dataset.
	_, werr := f.Write(data)
	if serr := s.fsync.SyncFile(f); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("manifestcache: write temp entry: %w", werr)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("manifestcache: install entry: %w", err)
	}
	_ = s.fsync.SyncDir(s.dir) // best-effort once the record is in place (#2960 review round 2)
	return nil
}

// Load returns the cached manifest for k, or an error explaining why no cached
// manifest can be trusted. maxAge <= 0 uses DefaultMaxAge. An entry refused only for
// its age is an error that wraps ErrExpired.
//
// Callers must treat any error as "no previous manifest" and fall back to a full sync,
// except ErrWrittenByNewerCargoship (#1582), ErrExpired (#1757) and floor.ErrBelow,
// an entry a release before v0.58.0 wrote (#3166): see there. Load
// never returns a partially validated manifest: the entry must parse, declare the
// current schema, carry the requested key, be within maxAge, and have a manifest whose
// SHA-256 matches the digest recorded when it was written. The manifest is the view
// Save saved, with what it knew of its entries that its JSON doesn't keep (Entry.View,
// #2704), which must match its digest and describe that manifest.
func (s *Store) Load(k Key, maxAge time.Duration) (*manifest.Manifest, error) {
	m, _, err := s.LoadRecorded(k, maxAge)
	return m, err
}

// LoadRecorded is Load, with what the entry records besides its manifest
// (#1861).
func (s *Store) LoadRecorded(k Key, maxAge time.Duration) (*manifest.Manifest, Recorded, error) {
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	m, e, err := s.load(k, maxAge, loadFresh)
	if err != nil {
		return nil, Recorded{}, err
	}
	return m, e.recorded(), nil
}

// LoadExpired returns the cached manifest for k, and the Chain its entry records,
// with every check Load makes except its age (#1757). It is for a caller whose entry
// Load refused with ErrExpired, and the manifest must not be diffed against until the
// caller has listed every data object it names, and the manifest of every version a
// restore of its version reads, as still stored: that is what the age limit exists to
// make it do. A caller that has then calls Refresh. An entry at an older schema is
// refused, as Load refuses it.
func (s *Store) LoadExpired(k Key) (*manifest.Manifest, Recorded, error) {
	m, e, err := s.load(k, 0, loadAnyAge)
	if err != nil {
		return nil, Recorded{}, err
	}
	return m, e.recorded(), nil
}

// Refresh records the entry for k as cached now (#1757): its caller has listed every
// data object the entry names, and the manifest of every version in chain, as still
// stored, so the entry is trusted again for another maxAge. chain is the versions a
// restore of the entry's version reads, newest (uploadID) first, as the caller found
// them, and becomes the entry's Chain (#1757 round 2): a `dataset prune` that compacts
// a version removes the manifests of the versions before it, so the chain the entry
// recorded may name versions a restore no longer reads. stamps are the manifest
// objects of chain's versions the caller checked, or listed of a version it read or
// found rewritten, and become the entry's Stamps, for chain's versions only (#1830).
// Its Compacted is the version CompactedAt gives, or else the entry's while chain
// ends at it (#2078). Nothing else in it changes.
// uploadID is the version the caller listed for: an entry that describes another
// version now, as one a second cycle saved since does, isn't refreshed, nor is one
// Load would refuse for anything but its age. Refresh holds k's entry lock, as Save
// does, so a Save by another agent sharing the cache directory isn't written over.
func (s *Store) Refresh(k Key, uploadID string, chain []string, stamps map[string]manifest.ObjectStamp,
	opts ...ChainOption) error {
	return s.setChain("refresh", k, uploadID, chain, stamps, true, opts)
}

// ChainOption changes what Refresh and RecordChain record.
type ChainOption func(*chainOptions)

type chainOptions struct {
	compacted string
}

// CompactedAt records id, the version the chain ends at, as one the caller
// found a `dataset prune` compacted, as the entry's Compacted (#2078). An id
// the chain doesn't end at is refused.
func CompactedAt(id string) ChainOption {
	return func(o *chainOptions) { o.compacted = id }
}

// RecordChain records chain and stamps as the entry for k's Chain and Stamps, as
// Refresh does, but keeps the time it was cached, so it expires when it would have
// (#2012 review). Its caller found the chain without listing the data objects the
// entry names: the versions a `dataset prune` cut from the chain the entry recorded,
// once it compacted one, or the chain of an entry that recorded none, as one written
// before v0.52.0 doesn't, read from S3. An entry that describes another version
// than uploadID now isn't changed, as Refresh changes none.
func (s *Store) RecordChain(k Key, uploadID string, chain []string, stamps map[string]manifest.ObjectStamp,
	opts ...ChainOption) error {
	return s.setChain("record chain", k, uploadID, chain, stamps, false, opts)
}

// RecordChainUnread records reason, why the chain of uploadID, the version
// the entry for k describes, couldn't be read, as the entry's ChainUnread,
// so the writer doesn't try again for this version (#2016 review, N2). It
// keeps the time the entry was cached, as RecordChain does, and changes
// nothing else. An entry that describes another version than uploadID now,
// or that records a chain, isn't changed.
func (s *Store) RecordChainUnread(k Key, uploadID, reason string) (err error) {
	if reason == "" {
		return fmt.Errorf("manifestcache: record chain unread: no reason given for upload %s", uploadID)
	}
	unlock, err := s.lockEntry(k)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	e, err := s.entryToChange(k)
	if err != nil {
		return err
	}
	switch {
	case e.UploadID != uploadID:
		return fmt.Errorf("manifestcache: record chain unread: the entry now describes upload %s, not %s", e.UploadID,
			uploadID)
	case len(e.Chain) > 0:
		return fmt.Errorf("manifestcache: record chain unread: the entry records the chain of upload %s", uploadID)
	}
	e.ChainUnread = reason
	return s.write(k, e)
}

// CachedAt returns when the entry for k was cached, with every check Load makes but
// its age, so the caller can say when it expires (#2016 review).
func (s *Store) CachedAt(k Key) (time.Time, error) {
	e, err := s.entry(k)
	if err != nil {
		return time.Time{}, err
	}
	return e.CachedAt, nil
}

// setChain is Refresh, as op, and with recache unset RecordChain.
func (s *Store) setChain(op string, k Key, uploadID string, chain []string, stamps map[string]manifest.ObjectStamp,
	recache bool, opts []ChainOption) (err error) {
	if len(chain) == 0 || chain[0] != uploadID {
		return fmt.Errorf("manifestcache: %s: the chain %v doesn't start at upload %s", op, chain, uploadID)
	}
	var o chainOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.compacted != "" && chain[len(chain)-1] != o.compacted {
		return fmt.Errorf("manifestcache: %s: the chain %v doesn't end at upload %s, the version compacted", op, chain,
			o.compacted)
	}
	unlock, err := s.lockEntry(k)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	e, err := s.entryToChange(k)
	if err != nil {
		return err
	}
	if e.UploadID != uploadID {
		return fmt.Errorf("manifestcache: %s: the entry now describes upload %s, not %s", op, e.UploadID, uploadID)
	}
	if recache {
		e.CachedAt = time.Now().UTC()
	}
	e.Chain = slices.Clone(chain)
	e.Stamps = stampsFor(stamps, chain)
	e.Compacted = CompactedOf(chain, o.compacted, e.Compacted)
	e.ChainUnread = ""
	return s.write(k, e)
}

// RecordPruned records pruned as the entry for k's Pruned, in place (#1984):
// the versions its dataset reads files from that the caller, or a cycle
// before, found with objects under their roots but no final manifest. Its
// age and everything else in it are left as they are: a cycle that records
// them hasn't checked what Refresh's caller has. uploadID is the version the
// caller listed for: an entry that describes another version now isn't
// changed, nor is one Load would refuse for anything but its age. It holds
// k's entry lock, as Save does.
func (s *Store) RecordPruned(k Key, uploadID string, pruned []string) (err error) {
	unlock, err := s.lockEntry(k)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	e, err := s.entryToChange(k)
	if err != nil {
		return err
	}
	if e.UploadID != uploadID {
		return fmt.Errorf("manifestcache: record pruned versions: the entry now describes upload %s, not %s", e.UploadID,
			uploadID)
	}
	e.Pruned = nil
	if len(pruned) > 0 {
		e.Pruned = slices.Compact(slices.Sorted(slices.Values(pruned)))
	}
	return s.write(k, e)
}

// entryLockSuffix names the file an entry's writes lock (lockEntry). It
// isn't ".json", so it is never taken for an entry, and it stays behind, as
// the LastScan's lock does (lastScanLockSuffix).
const entryLockSuffix = ".entry.lock"

func (s *Store) entryLockPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+entryLockSuffix)
}

// lockEntry takes an exclusive lock on k's entry, as UpdateLastScan takes one
// on its LastScan, and returns its release. Save and Refresh each read the
// entry before they write it (its Chain, its upload ID), and hold the lock
// across both.
func (s *Store) lockEntry(k Key) (func() error, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	lock, err := lockRecord(s.entryLockPath(k))
	if err != nil {
		return nil, fmt.Errorf("manifestcache: lock entry: %w", err)
	}
	return func() error {
		if err := unlockRecord(lock); err != nil {
			return fmt.Errorf("manifestcache: unlock entry: %w", err)
		}
		return nil
	}, nil
}

// entry reads the entry for k with every check load makes but its age and its
// manifest's format: it parses, is at SchemaVersion, carries k, its manifest
// matches its digest, and its View matches its own and describes that manifest
// (checkView). Of a manifest only a newer cargoship reads, the View's digest
// alone is checked: its view is that cargoship's, and load refuses the entry
// as one it wrote (newerEntry, the #2704 review, round 2, 2).
func (s *Store) entry(k Key) (Entry, error) {
	path := filepath.Join(s.dir, k.filename())
	data, err := os.ReadFile(path) // #nosec G304 -- dir + a digest-derived name
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, ErrNotFound
		}
		return Entry{}, fmt.Errorf("manifestcache: read entry: %w", err)
	}
	if err := entryFloor(path, data); err != nil {
		return Entry{}, err
	}
	var e Entry
	switch err := json.Unmarshal(data, &e); {
	case err != nil:
		return Entry{}, fmt.Errorf("manifestcache: entry is not valid JSON: %w", err)
	case e.SchemaVersion > SchemaVersion: // #3170: a later release's, as load refuses it
		return Entry{}, newerEntry(e, path, newerSchema(e.SchemaVersion))
	}
	if err := refuseIncomplete("the entry "+path, data, &e); err != nil { // #3170, as load checks it
		return Entry{}, err
	}
	switch {
	case e.SchemaVersion != SchemaVersion:
		return Entry{}, olderSchemaError{v: e.SchemaVersion}
	case e.Key != k:
		return Entry{}, errors.New("manifestcache: entry describes a different destination")
	case sha256Hex(e.Manifest) != e.ManifestSHA256:
		return Entry{}, errors.New("manifestcache: manifest checksum mismatch")
	}
	var m *manifest.Manifest
	if len(e.View) > 0 {
		read, err := manifest.FromJSON(e.Manifest)
		switch {
		case errors.Is(err, manifest.ErrNeedsNewerCargoship): // its format, which entry doesn't check
		case err != nil:
			return Entry{}, fmt.Errorf("manifestcache: cached manifest can't be read: %w", err)
		default:
			m = read
		}
	}
	if err := e.checkView(m); err != nil { // the #2704 review, 3: as load checks it
		return Entry{}, fmt.Errorf("manifestcache: %w", err)
	}
	return e, nil
}

// LoadIdentity returns the cached manifest for k with every check Load makes
// except its age, for the dataset identity it names (DatasetID, VersionOrdinal)
// and nothing else (#1454). A caller whose entry Load refused as too old
// uploads a full version, and continues that dataset rather than starting a new
// one. The file list of an expired entry must never be diffed against: that is
// what the age limit exists to prevent. The deletion guard checks that full
// version against the writer's LastScan, not this list (#1639).
//
// An entry at an older schema is refused, as Load refuses it (#3170: the
// cache is a cache). It was read for those two fields (#1586).
func (s *Store) LoadIdentity(k Key) (*manifest.Manifest, error) {
	m, _, err := s.load(k, 0, loadIdentity)
	return m, err
}

// loadMode is what load checks.
type loadMode int

const (
	loadFresh    loadMode = iota // Load: every check, the age against maxAge
	loadAnyAge                   // LoadExpired: every check but the age
	loadIdentity                 // LoadIdentity: every check but the age and the view's
)

// load reads and validates the entry for k, as mode says, and returns its
// manifest and the entry.
func (s *Store) load(k Key, maxAge time.Duration, mode loadMode) (*manifest.Manifest, Entry, error) {
	path := filepath.Join(s.dir, k.filename())
	data, err := os.ReadFile(path) // #nosec G304 -- path is dir + a digest-derived name
	if err != nil {
		if os.IsNotExist(err) {
			return nil, Entry{}, ErrNotFound
		}
		return nil, Entry{}, fmt.Errorf("manifestcache: read entry: %w", err)
	}
	if err := entryFloor(path, data); err != nil { // #3166: before anything it records is read
		return nil, Entry{}, err
	}

	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, Entry{}, keep.AsDamaged(fmt.Errorf("manifestcache: entry is not valid JSON (ignoring): %w", err))
	}
	// #3170: an entry at a newer schema is a later release's, and refused as
	// that; one at an older schema is a stale record of the cache, refused
	// as no reason to refuse the cycle, and written over by the next Save.
	if e.SchemaVersion > SchemaVersion {
		return nil, Entry{}, newerEntry(e, path, newerSchema(e.SchemaVersion))
	}
	// #3170 review, finding 1: every key an entry this release writes
	// records, as the entry's type says (ErrIncomplete). A later release's
	// was refused as that first; an older schema's without one is refused
	// as this, and written over by the next Save, as it is for its schema.
	if err := refuseIncomplete("the entry "+path, data, &e); err != nil {
		return nil, Entry{}, fmt.Errorf("%w (ignoring)", err)
	}
	if e.SchemaVersion != SchemaVersion {
		return nil, Entry{}, olderSchemaError{v: e.SchemaVersion, ignoring: true}
	}
	if e.Key != k {
		// Only reachable via a digest collision or a hand-edited file, but the whole
		// point of storing the key is to not take the filename's word for it.
		return nil, Entry{}, keep.AsDamaged(errors.New("manifestcache: entry describes a different destination (ignoring)"))
	}
	if sha256Hex(e.Manifest) != e.ManifestSHA256 {
		return nil, Entry{}, keep.AsDamaged(errors.New("manifestcache: manifest checksum mismatch (ignoring)"))
	}
	// The age after the entry's own checks, so that ErrExpired means the age
	// alone (#1757). Its manifest is read after it, and then its View: the
	// #2704 review, round 2, 2.
	if age := time.Since(e.CachedAt); mode == loadFresh && age > maxAge {
		return nil, Entry{}, fmt.Errorf("manifestcache: entry is %s old, limit %s (ignoring it until what it names "+
			"is listed as stored, or uploading a full version): %w", age.Truncate(time.Hour), maxAge, ErrExpired)
	}
	// #1504: through FromJSON, so a manifest from a newer format version, or
	// one requiring a feature this build doesn't know, is refused here as it
	// is when read from S3.
	m, err := manifest.FromJSON(e.Manifest)
	if errors.Is(err, manifest.ErrNeedsNewerCargoship) {
		return nil, Entry{}, newerEntry(e, path, err)
	}
	if err != nil {
		return nil, Entry{}, keep.AsDamaged(fmt.Errorf("manifestcache: cached manifest can't be read (ignoring): %w", err))
	}
	// #2704: what the view knew of its entries, which its JSON doesn't keep.
	// The #2704 review, round 2, 2: once the manifest is one this build reads,
	// and only for a read of the view, not of its identity. The View was
	// checked first, in every mode, so an entry a newer cargoship wrote, whose
	// manifest this build can't decode, or whose view describes what this
	// build reads of it otherwise, was refused as unreadable: corrupt, which a
	// full sync answers, so the cycle started a new dataset beside the one
	// the entry names, where #1582 refuses it (ErrWrittenByNewerCargoship).
	if mode != loadIdentity {
		// One of an earlier version, saved before the state kept a
		// duplicate's binding, isn't trusted: the view is read from S3
		// again, or a write-only writer uploads a full version of the
		// dataset the entry names (LoadIdentity). #2848: nor one of a later
		// version (manifest.UnmarshalViewState), as the #2775 review, round
		// 4, refused as a newer cargoship's entry (newerEntry), though this
		// build reads its manifest and the dataset it names, so after a
		// downgrade a write-only writer's every cycle failed until the entry
		// was removed by hand. A view state is the cache's, read again from
		// S3, and no format of the manifest's.
		if err := e.checkView(m); err != nil {
			return nil, Entry{}, viewClass(fmt.Errorf("manifestcache: %w (ignoring)", err))
		}
	}
	return m, e, nil
}

// checkView is what every read of e checks of its View (#2704): that it
// matches its digest, ViewSHA256, both empty or the digest View's, and that
// it describes m, e's manifest as this build reads it, as
// manifest.UnmarshalViewState sets it on m, which it does. A nil m, of a
// manifest only a newer cargoship reads, is checked for the digest alone
// (the #2704 review, round 2, 2). The #2704 review, 3: one rule, for load and for entry,
// the read Save, Refresh, RecordChain, RecordPruned and RecordChainUnread
// make of the entry they replace or change. entry checked the digest alone,
// so an entry Load refused for a state of another manifest was carried
// forward: written over as it was, its chain, stamps and pruned versions
// taken for the next version's.
func (e Entry) checkView(m *manifest.Manifest) error {
	switch {
	case len(e.View) == 0 && e.ViewSHA256 == "" && m != nil && manifest.StatelessDuplicate(m):
		// #2775 review, round 6, 1: an entry of a build before #2704, as
		// v0.54.0, which saved no state, holds a duplicate only a state
		// binds in its upload's root. Read back without it, the view reads
		// the duplicate under the prefix as typed, where nothing is stored.
		return keep.AsOlder(errors.New("cached manifest has no view state, which a build before this one's didn't save, " +
			"and a duplicate only one binds: read the view from its versions again"))
	case len(e.View) == 0 && e.ViewSHA256 == "":
		return nil
	case len(e.View) == 0 || sha256Hex(e.View) != e.ViewSHA256:
		return errors.New("manifest view checksum mismatch")
	case m == nil:
		return nil
	}
	if err := manifest.UnmarshalViewState(m, e.View); err != nil {
		return fmt.Errorf("cached manifest's view can't be read: %w", err)
	}
	return nil
}

// ErrWrittenByNewerCargoship is returned, wrapped, for an entry a newer
// cargoship wrote (#1582): its schema is newer than SchemaVersion, or its
// manifest requires a format feature this build doesn't know (#1504). Unlike
// a corrupt, stale or expired entry, it is no reason for a full sync. The
// entry names a dataset this build can't read, and LoadIdentity refuses it
// too, so a full sync would start a new dataset beside that one.
var ErrWrittenByNewerCargoship = errors.New("manifestcache: the entry was written by a newer cargoship")

// newerEntryError is an ErrWrittenByNewerCargoship for one entry.
type newerEntryError struct {
	path  string // the entry's file, "" when cause names it
	by    string // who wrote the entry
	cause error  // what this build can't read in it
}

// newerEntry returns the ErrWrittenByNewerCargoship for e, the entry at path,
// which this build can't read because of cause; path is "" when cause names
// it. #3170: every cause is a later release's refusal (floor.ErrNewer), with
// the way on from it, to upgrade: a newer schema (newerSchema), a manifest
// format feature or major version this build doesn't know (floor.Later), or
// a later format floor (entryFloor).
func newerEntry(e Entry, path string, cause error) error {
	by := "a newer cargoship"
	if e.CargoshipVersion != "" {
		by += " (" + e.CargoshipVersion + ")"
	}
	return &newerEntryError{path: path, by: by, cause: cause}
}

func (e *newerEntryError) Error() string {
	if e.path != "" {
		return fmt.Sprintf("manifestcache: the entry %s was written by %s: %v", e.path, e.by, e.cause)
	}
	return fmt.Sprintf("manifestcache: the entry was written by %s: %v", e.by, e.cause)
}

func (e *newerEntryError) Unwrap() []error { return []error{ErrWrittenByNewerCargoship, e.cause} }

// entryFloor refuses data, the entry at path, without this release's format
// floor (#3166), as a release before v0.58.0 wrote one, with floor.Message:
// floor.ErrBelow, which, as ErrWrittenByNewerCargoship, is no reason for a
// full sync. One that a later release's floor marks is a newer cargoship's
// entry (newerEntry). data that isn't a JSON object is left to the decode.
func entryFloor(path string, data []byte) error {
	err := floor.CheckJSON("manifestcache: the entry "+path, data)
	if errors.Is(err, floor.ErrNewer) {
		var e Entry
		_ = json.Unmarshal(data, &e) // who wrote it, when that decodes
		return newerEntry(e, "", err)
	}
	return err
}

// newerSchema is the refusal of an entry whose schema, v, is newer than
// SchemaVersion (#1582): a later release wrote it, so it is that release's
// refusal (floor.Later, #3170), whose way on is to upgrade. It was refused
// with the #1582 way on, to run the cargoship that wrote it or remove it,
// which rule G of the #3166 review (round 10) gave every other entry a
// later release wrote, and written over by a Save of a cycle that read S3.
func newerSchema(v int) error {
	return floor.Later(fmt.Errorf("its schema %d is newer than this cargoship's %d", v, SchemaVersion))
}

// errOlderSchema is the error, wrapped, of an entry at an older schema than
// SchemaVersion: the cache's own older form, which an entry a read of the
// store made writes over (install, #3170).
var errOlderSchema = errors.New("manifestcache: an entry at an older schema")

// olderSchemaError is the refusal of an entry at v, an older schema than
// SchemaVersion, which wraps errOlderSchema; ignoring is set for load's,
// which says the cycle ignores it.
type olderSchemaError struct {
	v        int
	ignoring bool
}

func (e olderSchemaError) Error() string {
	text := fmt.Sprintf("manifestcache: entry schema %d, want %d", e.v, SchemaVersion)
	if e.ignoring {
		text += " (ignoring)"
	}
	return text
}

// Is reports whether target is errOlderSchema, or keep.ErrOlder (#3170
// review, round 4, rule A).
func (olderSchemaError) Is(target error) bool {
	return target == errOlderSchema || target == keep.ErrOlder
}

// Delete removes everything the store keeps for k: its entry and that
// entry's lock file, its LastScan and that record's lock file, and its
// Rewrites (#1758 round 5). A missing one is not an error. It is for a
// source no cycle runs for: the locks stay behind while cycles run
// (lastScanLockSuffix, entryLockSuffix). #1928 review round 3: the
// record's lock, which marks that a record was written (LastScanWritten), is
// unmarked first and removed last, so a Delete that stops part way leaves k
// reading as never written, not as reset.
//
// #3170 review, round 3: it reads the three records first, and when a read
// refuses any (keep.MustKeep), it keeps all of them as they are, and
// removes and unmarks nothing; the error names each kept. Round 6, finding
// 5: the records are k's source's, which no cycle runs for, their owner,
// so the removal is a sound one (keep.CheckSound, RemoveSound): one that is
// this release's own older form, or damaged, is removed with the rest, and
// noted (TakeReplaced), as a plain removal kept it. One a later release
// wrote, one it can't read, and one a release before v0.58.0 wrote keep
// them all.
func (s *Store) Delete(k Key) error {
	records := []keep.Record{s.entryRecord(k), s.lastScanRecord(k), s.rewritesRecord(k)}
	if err := keep.CheckSound("removed", records...); err != nil {
		return fmt.Errorf("manifestcache: delete entry: %w", err)
	}
	if err := s.unmarkLastScan(k); err != nil {
		return fmt.Errorf("manifestcache: delete entry: %w", err)
	}
	for _, r := range records {
		note, err := r.RemoveSound(nil)
		if err != nil {
			return fmt.Errorf("manifestcache: delete entry: %w", err)
		}
		s.noteReplaced(k, note)
	}
	// The locks, which are no records, last: the LastScan's, the mark, after
	// the entry's.
	for _, path := range []string{s.entryLockPath(k), s.lastScanLockPath(k)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("manifestcache: delete entry: %w", err)
		}
	}
	return nil
}
