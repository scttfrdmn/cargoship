package cost

// The accrual ledger's store (#1444 §2.5, #1472). The ledger lives beside the
// budget store's legacy objects, never in them (R1): every released binary
// rewrites global.json, projects/<id>.json and budgets.json in its own shape,
// dropping what it doesn't know, and none of them opens, writes or deletes
// anything else.
//
//   - A local store's ledger is a sibling file, budgets.accrual.json beside
//     budgets.json (accrualSibling), with a lock and a content-hash token of
//     its own, as the budget file has.
//   - An S3 store's is under <prefix>accrual/v1/: meta.json and 16 shards,
//     shard-00.json to shard-15.json. A project's entries and digest are in
//     shard fnv32a(project) % 16, fixed at format 1, so a budget set or
//     removed never moves them, and a settlement or adoption of a project is
//     one object's write. Each object is written with a conditional PUT, as
//     the legacy objects are. Its offline mirror is the sibling of the legacy
//     mirror's file, which names the S3 location it mirrors (mirror_of). The
//     mirror is the location's own file (s3MirrorPath, #1776); it was the
//     default local store's, which another store's mirror could have
//     written, so the mirror is still served only for that location, and
//     never saved from.
//
// Every document carries its "format": 1, or 2 for one that holds an entry
// a build of format 1 would bill low once it had dropped what it doesn't
// know (docFormat, #2306), or would refuse (a carried entry's re-pricing,
// #2280), or 3 for one that holds an entry a build of format 2 would refuse
// or misread (an adoption opened at its snapshot and dated before it,
// #3011, or a continuation of an entry a listing opened, #3088 review,
// round 7). A document of a format above accrualFormat was written by a newer
// cargoship, and this one neither reads nor writes it (R4).

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

const (
	// accrualFormat is the newest format of the accrual documents, the
	// highest this build reads. Any change a binary of an older format would
	// drop or misread bumps it, for the documents that hold it (docFormat):
	// that binary then refuses them (errAccrualNewerFormat), as v0.52.0 and
	// later do, instead of rewriting them without what it doesn't know.
	//   - 1: every document through v0.53.0.
	//   - 2: one that holds an entry whose resumed runs (AccrualEntry.Resumed,
	//     #2199), or whose small objects in a class with a 128 KB minimum
	//     (Small, #2198), a build of format 1 would bill low without
	//     (AccrualEntry.format). v0.53.0 added both fields, and wrote them in
	//     format 1, so any save by a v0.52.x binary rewrote such a document
	//     without them, for good (#2306): each such entry was then billed on
	//     its average object size, and a resumed upload's from its record,
	//     both erring low. Also one that holds a carried entry re-priced to
	//     its ceiling (#2280), which a build of format 1 finds corrupt.
	//   - 3: one that holds an entry a reconcile opened with Resumed: an
	//     adoption dated from its earliest object's LastModified, opened at
	//     its snapshot (#3011 review, round 2). A build of format 2 refuses
	//     Resumed on such an entry, and without it would take the entry for
	//     opened at its start, older than it is.
	// A digest's dropped records (AccrualDigest.Recorded, #2587) bump none:
	// a build of format 1 rewrites them away, and reconcile then holds the
	// upload as it did before them, which errs high.
	accrualFormat = 3

	// accrualShards is how many shard objects an S3 store's ledger has.
	accrualShards = 16

	// accrualDir is where an S3 store keeps its ledger, under its prefix.
	accrualDir = "accrual/v1/"
)

// errAccrualAccessDenied reports that the budget store's credentials may not
// read or write the accrual ledger's objects: an IAM policy scoped to the
// legacy objects.
var errAccrualAccessDenied = errors.New("access to the accrual ledger is denied")

// errAccrualNewerFormat reports an accrual document a newer cargoship wrote.
var errAccrualNewerFormat = errors.New("a newer cargoship wrote the accrual ledger")

// accrualDoc is one accrual document: a local store's file, or an S3 store's
// meta.json or a shard. meta.json holds the format, the global budget's
// window and the first sightings; the shards hold the entries and digests;
// a local store's file holds them all.
type accrualDoc struct {
	Format  int                      `json:"format"`
	Entries []AccrualEntry           `json:"entries,omitempty"`
	Digests map[string]AccrualDigest `json:"digests,omitempty"`
	// GlobalPeriod is the global budget's window (AccrualLedger.GlobalPeriod),
	// absent for lifetime.
	GlobalPeriod *config.BudgetPeriod `json:"global_period,omitempty"`
	// Sightings is the ledger's first sightings of uncounted data
	// (AccrualLedger.Sightings), which only meta.json holds of an S3 store's.
	Sightings []AccrualSighting `json:"sightings,omitempty"`
	// Reattributing is the ledger's re-attributes under way
	// (AccrualLedger.Reattributing), which only meta.json holds of an S3
	// store's.
	Reattributing []AccrualReattributing `json:"reattributing,omitempty"`
	// Closing is the ledger's closes by hand under way
	// (AccrualLedger.Closing), which only meta.json holds of an S3 store's.
	Closing []AccrualClosing `json:"closing,omitempty"`
	// MirrorOf is the S3 location (s3://bucket/prefix) a local file mirrors,
	// when an S3 store's mirror wrote it; empty for a local store's own.
	MirrorOf string `json:"mirror_of,omitempty"`
}

// decodeAccrualDoc parses an accrual document, of any format from 1 to
// accrualFormat. One of a format above accrualFormat is
// errAccrualNewerFormat, and one with no format isn't one. A format-1
// document that holds format 2's fields, as v0.53.0 wrote them, is read
// with them; the next save writes it as format 2 (docFormat).
func decodeAccrualDoc(data []byte) (accrualDoc, error) {
	var probe struct {
		Format *int `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return accrualDoc{}, err
	}
	switch {
	case probe.Format == nil || *probe.Format < 1:
		return accrualDoc{}, errors.New(`it has no "format"`)
	case *probe.Format > accrualFormat:
		return accrualDoc{}, fmt.Errorf("%w: format %d, and this cargoship reads formats 1 to %d", errAccrualNewerFormat, *probe.Format, accrualFormat)
	}
	var d accrualDoc
	if err := json.Unmarshal(data, &d); err != nil {
		return accrualDoc{}, err
	}
	return d, nil
}

// encodeAccrualDoc renders a document of entries and digests, the entries
// sorted by project, start and id, so an unchanged ledger is the same bytes
// and isn't written again.
func encodeAccrualDoc(entries []AccrualEntry, digests map[string]AccrualDigest) ([]byte, error) {
	return encodeDoc(accrualDoc{Entries: entries, Digests: digests})
}

// encodeDoc renders d, of its format (docFormat), as encodeAccrualDoc does.
func encodeDoc(d accrualDoc) ([]byte, error) {
	d.Format = docFormat(d)
	d.Entries = slices.Clone(d.Entries)
	slices.SortFunc(d.Entries, func(a, b AccrualEntry) int {
		return cmp.Or(strings.Compare(a.Project, b.Project), a.Start.Compare(b.Start), strings.Compare(a.ID, b.ID))
	})
	if len(d.Digests) == 0 {
		d.Digests = nil
	}
	return json.MarshalIndent(d, "", "  ")
}

// docFormat is the format d is written in: the oldest that holds each of
// its entries (AccrualEntry.format). A binary of an older format reads every
// document whose entries it would bill as high or higher without what it
// doesn't know, and refuses the rest, rather than erase what they hold and
// bill them low (#2306). So a store whose entries are all format 1's, as a
// STANDARD upload's that records its small objects was before #3011, is
// still shared with the binaries of format 1; a record that books its run's
// storage from its first store holds Resumed, which is format 2 in any
// class. A document that holds one of format 2's is protected from them as
// soon as it is written, including one v0.53.0 wrote in format 1: the next
// save writes it again, though nothing else in it changed. meta.json holds
// no entries, so it is format 1.
func docFormat(d accrualDoc) int {
	format := 1
	for i := range d.Entries {
		format = max(format, d.Entries[i].format())
	}
	return format
}

// accrualRead is one read of the accrual ledger.
type accrualRead struct {
	ledger AccrualLedger
	token  Token
	// now is the store's clock at the read: an S3 response's Date header, or
	// this host's clock for a local store. Zero when it isn't known, and a
	// save from the read then doesn't settle: settling only bounds the
	// ledger's size, and no total changes without it.
	now time.Time
	// clocked is set when now is the store's own clock, an S3 response's
	// Date header, not a host's (#3044 review, round 3).
	clocked bool
	// mirror is a read the local mirror served, S3 being unreachable: a view
	// only, which no save is made from (errAccrualFromMirror).
	mirror bool
}

// accrualStore persists the accrual ledger. A save is a compare-and-swap
// against the token of the read it was made from, as BudgetStore.Save is: it
// fails with ErrBudgetStoreConflict if the ledger changed since.
type accrualStore interface {
	loadAccrual() (accrualRead, error)
	saveAccrual(l AccrualLedger, tok Token) error
}

// accrualStorer is a BudgetStore that keeps an accrual ledger beside it.
type accrualStorer interface {
	accrualStore() accrualStore
}

// accrualStoreFor is store's accrual ledger, or nil for a store that keeps
// none (a test's).
func accrualStoreFor(store BudgetStore) accrualStore {
	if s, ok := store.(accrualStorer); ok {
		return s.accrualStore()
	}
	return nil
}

func (s localStore) accrualStore() accrualStore { return &localAccrualStore{budget: s} }

// accrualStore is s's accrual ledger, with s's mirror's sibling as its own
// mirror. It is made once per Manager, so a save knows what the read before
// it read.
func (s *s3Store) accrualStore() accrualStore {
	a := &s3AccrualStore{client: s.client, bucket: s.bucket, prefix: s.prefix, ctx: s.ctx}
	if s.mirror != nil {
		a.mirror = &localAccrualStore{budget: *s.mirror, mirrorOf: a.location()}
	}
	return a
}

// location is the store's S3 location, as its mirror names it.
func (s *s3AccrualStore) location() string { return "s3://" + s.bucket + "/" + s.prefix }

// accrualSibling is the accrual ledger's file beside a local store's file:
// budgets.json's is budgets.accrual.json, and a file not named .json gets
// .accrual.json added.
func accrualSibling(path string) string {
	if base, ok := strings.CutSuffix(path, ".json"); ok {
		return base + ".accrual.json"
	}
	return path + ".accrual.json"
}

// localAccrualStore is a local store's accrual ledger: one document in the
// sibling file (accrualSibling), written atomically under a lock file of its
// own, its token a content hash of the file a load read.
type localAccrualStore struct {
	budget localStore
	// clock is the store's clock; nil is time.Now.
	clock func() time.Time
	// mirrorOf is the S3 location this file mirrors, for an S3 store's
	// mirror: a save names it in the file, and a load refuses a file that
	// names another (or none), which is another store's ledger. Empty for a
	// local store's own ledger, which reads the file whatever it names.
	mirrorOf string
}

// file is the ledger's file.
func (s *localAccrualStore) file() (string, error) {
	path, err := s.budget.file()
	if err != nil {
		return "", err
	}
	return accrualSibling(path), nil
}

func (s *localAccrualStore) now() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

// loadAccrual reads the ledger. A missing file is an empty ledger with the
// absent token. One that doesn't parse, or that Validate refuses, matches
// ErrBudgetStoreCorrupt; one of a newer format, errAccrualNewerFormat. A
// mirror's file that mirrors another location is an error too.
func (s *localAccrualStore) loadAccrual() (accrualRead, error) {
	path, err := s.file()
	if err != nil {
		return accrualRead{}, err
	}
	l, mirrorOf, tok, err := readAccrualFile(path)
	if err != nil {
		return accrualRead{}, err
	}
	if s.mirrorOf != "" && tok != localTokenAbsent && mirrorOf != s.mirrorOf {
		return accrualRead{}, fmt.Errorf("accrual ledger %q mirrors %q, not %s", path, mirrorOf, s.mirrorOf)
	}
	return accrualRead{ledger: l, token: tok, now: s.now()}, nil
}

// readAccrualFile reads and checks the ledger file at path, and the S3
// location it names as the one it mirrors.
func readAccrualFile(path string) (AccrualLedger, string, Token, error) {
	data, err := readStoreFile(path)
	if os.IsNotExist(err) {
		return AccrualLedger{}, "", localTokenAbsent, nil
	}
	if isStoreDocTooLarge(err) {
		return AccrualLedger{}, "", "", accrualDocError(fmt.Sprintf("%q", path), err)
	}
	if err != nil {
		return AccrualLedger{}, "", "", fmt.Errorf("read accrual ledger %q: %w", path, err)
	}
	d, err := decodeAccrualDoc(data)
	if err == nil {
		l := AccrualLedger{Entries: d.Entries, Digests: d.Digests, GlobalPeriod: d.GlobalPeriod, Sightings: d.Sightings, Reattributing: d.Reattributing,
			Closing: d.Closing}
		if err = l.Validate(); err == nil {
			return l, d.MirrorOf, localToken(data), nil
		}
	}
	return AccrualLedger{}, "", "", accrualDocError(fmt.Sprintf("%q", path), err)
}

// accrualDocError is the error for an accrual document, where, that can't be
// read: a newer format's, or else one matching ErrBudgetStoreCorrupt.
func accrualDocError(where string, err error) error {
	if errors.Is(err, errAccrualNewerFormat) {
		return fmt.Errorf("accrual ledger %s: %w", where, err)
	}
	return fmt.Errorf("%w: accrual ledger %s: %v (cargoship will not overwrite it)", ErrBudgetStoreCorrupt, where, err)
}

// saveAccrual writes l, under the ledger's lock, if the file is still the one
// tok was read from; an empty tok skips that check. It never writes over a
// file it can't read.
func (s *localAccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	path, err := s.file()
	if err != nil {
		return err
	}
	data, err := encodeDoc(accrualDoc{Entries: l.Entries, Digests: l.Digests, GlobalPeriod: l.GlobalPeriod, Sightings: l.Sightings,
		Reattributing: l.Reattributing, Closing: l.Closing, MirrorOf: s.mirrorOf})
	if err != nil {
		return fmt.Errorf("encode accrual ledger: %w", err)
	}
	unlock, err := lockStoreFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	_, _, current, err := readAccrualFile(path)
	if err != nil {
		return err
	}
	if tok != "" && tok != current {
		return fmt.Errorf("save accrual ledger %q: %w", path, ErrBudgetStoreConflict)
	}
	return atomicWriteFile(path, data)
}

// s3AccrualStore is an S3 store's accrual ledger: meta.json and the shards
// under <prefix>accrual/v1/.
type s3AccrualStore struct {
	client s3API
	bucket string
	prefix string
	ctx    context.Context

	// mirror is the local copy served when S3 can't be reached; nil for none.
	mirror *localAccrualStore

	// loaded is each object as the last load read it, so a save can skip an
	// object it would rewrite byte-for-byte.
	loaded map[string]loadedObject
}

func (s *s3AccrualStore) metaKey() string { return s.prefix + accrualDir + "meta.json" }

func (s *s3AccrualStore) shardKey(i int) string {
	return fmt.Sprintf("%s%sshard-%02d.json", s.prefix, accrualDir, i)
}

// keys is the ledger's objects: meta.json, then each shard.
func (s *s3AccrualStore) keys() []string {
	keys := []string{s.metaKey()}
	for i := range accrualShards {
		keys = append(keys, s.shardKey(i))
	}
	return keys
}

// accrualShard is the shard project's entries and digest are in.
func accrualShard(project string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(project)) // a hash.Hash never returns an error
	return int(h.Sum32() % accrualShards)
}

// accrualObject is one ledger object as a load got it.
type accrualObject struct {
	body []byte // nil: absent
	etag string
	date time.Time
	err  error
}

// loadAccrual reads meta.json and every shard, in parallel. An absent object
// is empty. AccessDenied is errAccrualAccessDenied, naming the object and the
// permission, and is never served from the mirror: a permission change
// mustn't hide behind an older copy. A document that doesn't parse, that
// Validate refuses, or that holds a project another shard should, matches
// ErrBudgetStoreCorrupt; one of a newer format is errAccrualNewerFormat.
// Neither is served from the mirror. When S3 can't be reached, a mirror that
// was written, for this location (localAccrualStore.mirrorOf), is served as
// a view: marked as the mirror's, which no save is made from, with an empty
// token and no time.
func (s *s3AccrualStore) loadAccrual() (accrualRead, error) {
	keys := s.keys()
	objs := make([]accrualObject, len(keys))
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Go(func() { objs[i] = s.getObject(key) })
	}
	wg.Wait()

	for i, o := range objs {
		if o.err == nil {
			continue
		}
		if isAccessDenied(o.err) {
			return accrualRead{}, s.accessError(keys[i], "s3:GetObject", o.err)
		}
		if isStoreDocTooLarge(o.err) { // #3003: not served from the mirror
			return accrualRead{}, accrualDocError(fmt.Sprintf("s3://%s/%s", s.bucket, keys[i]), o.err)
		}
		if s.mirror != nil && !errors.Is(o.err, context.Canceled) && !errors.Is(o.err, context.DeadlineExceeded) {
			if r, err := s.mirror.loadAccrual(); err == nil && r.token != localTokenAbsent {
				return accrualRead{ledger: r.ledger, mirror: true}, nil
			}
		}
		return accrualRead{}, fmt.Errorf("read accrual ledger s3://%s/%s: %w", s.bucket, keys[i], o.err)
	}

	var l AccrualLedger
	etags := map[string]string{}
	loaded := map[string]loadedObject{}
	var now time.Time
	for i, o := range objs {
		now = latest(now, o.date)
		if o.body == nil {
			continue
		}
		key := keys[i]
		etags[key] = o.etag
		loaded[key] = loadedObject{etag: o.etag, body: o.body}
		d, err := decodeAccrualDoc(o.body)
		switch {
		case err != nil:
		case i == 0 && (len(d.Entries) > 0 || len(d.Digests) > 0):
			err = errors.New("meta.json holds entries or digests, which only the shards hold")
		case i > 0 && d.GlobalPeriod != nil:
			err = errors.New("it holds the global budget's window (global_period), which only meta.json holds")
		case i > 0 && len(d.Sightings) > 0:
			err = errors.New("it holds first sightings (sightings), which only meta.json holds")
		case i > 0 && len(d.Reattributing) > 0:
			err = errors.New("it holds re-attributes under way (reattributing), which only meta.json holds")
		case i > 0 && len(d.Closing) > 0:
			err = errors.New("it holds closes by hand under way (closing), which only meta.json holds")
		case i > 0:
			if err = misplaced(d, i-1); err == nil {
				err = AccrualLedger{Entries: d.Entries, Digests: d.Digests}.Validate()
			}
		}
		if err != nil {
			return accrualRead{}, accrualDocError("s3://"+s.bucket+"/"+key, err)
		}
		if i == 0 {
			l.GlobalPeriod, l.Sightings, l.Reattributing, l.Closing = d.GlobalPeriod, d.Sightings, d.Reattributing, d.Closing
		}
		l.Entries = append(l.Entries, d.Entries...)
		for p, dg := range d.Digests {
			if l.Digests == nil {
				l.Digests = map[string]AccrualDigest{}
			}
			l.Digests[p] = dg
		}
	}
	if err := l.Validate(); err != nil { // across the shards: an entry id in two
		return accrualRead{}, accrualDocError("s3://"+s.bucket+"/"+s.prefix+accrualDir, err)
	}
	tok, err := json.Marshal(etags)
	if err != nil {
		return accrualRead{}, fmt.Errorf("encode accrual ledger token: %w", err)
	}
	s.loaded = loaded
	return accrualRead{ledger: l, token: Token(tok), now: now, clocked: !now.IsZero()}, nil
}

// misplaced reports an entry or digest in shard that belongs in another: a
// hand edit or a copy, which a save would leave behind in its old shard.
func misplaced(d accrualDoc, shard int) error {
	for _, e := range d.Entries {
		if accrualShard(e.Project) != shard {
			return fmt.Errorf("it holds entry %q of project %q, which shard %02d holds", e.ID, e.Project, accrualShard(e.Project))
		}
	}
	for p := range d.Digests {
		if accrualShard(p) != shard {
			return fmt.Errorf("it holds project %q's digest, which shard %02d holds", p, accrualShard(p))
		}
	}
	return nil
}

// getObject reads key: its body (nil when absent), ETag and the response's
// Date.
func (s *s3AccrualStore) getObject(key string) accrualObject {
	out, err := s.client.GetObject(s.ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return accrualObject{date: errorDate(err)}
		}
		return accrualObject{err: err}
	}
	defer func() { _ = out.Body.Close() }()
	body, err := readBounded(out.Body, objectSize(out.ContentLength), maxStoreDocBytes)
	if err != nil {
		return accrualObject{err: err}
	}
	return accrualObject{body: body, etag: aws.ToString(out.ETag), date: responseDate(out.ResultMetadata)}
}

// saveAccrual writes each object of l that changed since the read tok came
// from, meta.json first, each with a conditional PUT: If-Match its ETag at
// that read, or If-None-Match for one the read found absent. A 412, or a 409
// (isWriteConflict), is ErrBudgetStoreConflict; objects already written stay written, which is safe, as the caller re-reads and applies the
// same changes again. A shard with nothing in it isn't created. The mirror is
// then written, best effort.
func (s *s3AccrualStore) saveAccrual(l AccrualLedger, tok Token) error {
	etags := map[string]string{}
	if tok != "" {
		_ = json.Unmarshal([]byte(tok), &etags) // a token that doesn't parse knows no object: create-only
	}
	shards := make([]accrualDoc, accrualShards)
	for _, e := range l.Entries {
		i := accrualShard(e.Project)
		shards[i].Entries = append(shards[i].Entries, e)
	}
	for _, p := range slices.Sorted(maps.Keys(l.Digests)) {
		i := accrualShard(p)
		if shards[i].Digests == nil {
			shards[i].Digests = map[string]AccrualDigest{}
		}
		shards[i].Digests[p] = l.Digests[p]
	}
	for i, key := range s.keys() {
		d := accrualDoc{GlobalPeriod: l.GlobalPeriod, Sightings: l.Sightings, Reattributing: l.Reattributing, Closing: l.Closing}
		if i > 0 {
			d = shards[i-1]
		}
		if i > 0 && len(d.Entries) == 0 && len(d.Digests) == 0 && etags[key] == "" {
			continue
		}
		data, err := encodeDoc(d)
		if err != nil {
			return fmt.Errorf("encode %s: %w", key, err)
		}
		known := etags[key]
		if lo, ok := s.loaded[key]; ok && known != "" && lo.etag == known && bytes.Equal(lo.body, data) {
			continue
		}
		if err := s.put(key, data, known); err != nil {
			return err
		}
	}
	if s.mirror != nil {
		_ = s.mirror.saveAccrual(l, "")
	}
	return nil
}

// put writes data to key if it is still at known (If-Match), or still absent
// when known is empty (If-None-Match: *). A 412, or a 409 ConditionalRequestConflict
// (isWriteConflict), is ErrBudgetStoreConflict.
func (s *s3AccrualStore) put(key string, data []byte, known string) error {
	in := &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(data)}
	if known == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(known)
	}
	_, err := s.client.PutObject(s.ctx, in)
	switch {
	case err == nil:
		return nil
	case isWriteConflict(err):
		return fmt.Errorf("conditional put %s: %w (%w)", key, ErrBudgetStoreConflict, err)
	case isAccessDenied(err):
		return s.accessError(key, "s3:PutObject", err)
	}
	return fmt.Errorf("conditional put %s: %w", key, err)
}

// accessError is errAccrualAccessDenied for action on key, with the policy
// the store needs. It names s3:ListBucket too (#2880 review, round 6): S3
// answers the read of an object that doesn't exist, as a shard with no
// project in it, or the budget gate's reservations before the first gate,
// with 403 to credentials whose s3:ListBucket doesn't cover it.
func (s *s3AccrualStore) accessError(key, action string, err error) error {
	return fmt.Errorf("%w: %s on s3://%s/%s was refused: %v. Since v0.52.0 cargoship keeps an accrual ledger under %saccrual/, beside global.json and projects/, and every machine that shares the store needs s3:GetObject and s3:PutObject on arn:aws:s3:::%s/%saccrual/*, and s3:ListBucket on arn:aws:s3:::%s with no condition that leaves %saccrual/ out: S3 answers the read of one of these objects that doesn't exist yet with 403, not 404, to credentials without it (see \"The accrual ledger\" in the budgets guide)",
		errAccrualAccessDenied, action, s.bucket, key, err, s.prefix, s.bucket, s.prefix, s.bucket, s.prefix)
}

// isAccessDenied reports whether err is S3 refusing the credentials access:
// AccessDenied, or any 403.
func isAccessDenied(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "AccessDenied" || apiErr.ErrorCode() == "AllAccessDisabled") {
		return true
	}
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusForbidden
}

// responseDate is the Date header of the response md came with, or zero.
func responseDate(md middleware.Metadata) time.Time {
	resp, ok := awsmiddleware.GetRawResponse(md).(*smithyhttp.Response)
	if !ok || resp == nil {
		return time.Time{}
	}
	return headerDate(resp.Header)
}

// errorDate is the Date header of the response err came with, or zero.
func errorDate(err error) time.Time {
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.Response == nil {
		return time.Time{}
	}
	return headerDate(re.Response.Header)
}

// headerDate parses h's Date, or is zero.
func headerDate(h http.Header) time.Time {
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// accrualContext is the context store's requests are made under: an S3
// store's, the context it was opened under, or context.Background() for a
// store that keeps none. In the CLI that is the command's context
// (cmd.Context()), which no signal handler cancels: upload's covers only its
// run, and ghostship run and fleet monitor open the store before theirs. A
// Ctrl-C during a save ends the process instead, leaving no stale lock. A
// library caller's context is its own, and ends the store's requests when it
// ends.
func accrualContext(store accrualStore) context.Context {
	if s, ok := store.(*s3AccrualStore); ok && s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// saveAccrualMerged reads store, applies the writer's changes to what it read
// (apply, given the attempt, from 0), and writes the result against the
// read's token, again from a fresh read when another writer got in first.
// The first attempt applies to first, a read the caller made, when it isn't
// nil. It never writes when the read fails, so a ledger it can't read is
// never overwritten. It returns what it wrote.
//
// wait backs off before each attempt after the first; nil is
// mergeSaveDelay's backoff, cut short when the store's context ends
// (accrualContext). Once it has ended, no further attempt is made. It gives
// up as saveMerged does, once mergeSaveBudget has passed since bound's
// operation began and it has made minMergeSaveAttempts (#3096); a nil bound
// is one of its own, on this host's clock.
func saveAccrualMerged(store accrualStore, first *accrualRead, apply func(r accrualRead, attempt int) (AccrualLedger, error),
	wait func(attempt int), bound *mergeSaveDeadline) (AccrualLedger, error) {
	ctx := accrualContext(store)
	if bound == nil {
		bound = newMergeSaveDeadline(nil, nil)
	}
	var lastErr error
	attempt := 0
	for ; bound.more(attempt); attempt++ {
		if attempt > 0 {
			if err := bound.backoff(ctx, attempt, wait); err != nil {
				return AccrualLedger{}, fmt.Errorf("save accrual ledger: %w (after %w)", err, lastErr)
			}
		}
		r := first
		if attempt > 0 || r == nil {
			read, err := store.loadAccrual()
			if err != nil {
				return AccrualLedger{}, err
			}
			r = &read
		}
		l, err := apply(*r, attempt)
		if err != nil {
			return AccrualLedger{}, err
		}
		err = store.saveAccrual(l, r.token)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) {
			return AccrualLedger{}, err
		}
		lastErr = err
	}
	return AccrualLedger{}, fmt.Errorf("accrual ledger kept changing across %d save attempts in %s: %w", attempt,
		bound.elapsed(), lastErr)
}
