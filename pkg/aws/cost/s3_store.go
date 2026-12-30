package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// s3API is the subset of *s3.Client that s3Store uses. Extracted as an interface
// so the compare-and-swap loop can be exercised by a fake client in unit tests
// (mirrors the pricingAPIClient pattern in pricing_api.go). *s3.Client satisfies it.
type s3API interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

const (
	globalObjectName   = "global.json"
	projectsPrefix     = "projects/"
	defaultStorePrefix = ".cargoship/"
)

// s3Store is an S3-backed BudgetStore. It persists one object per project plus a
// global object, and uses S3 conditional writes (If-Match / If-None-Match) for
// optimistic-concurrency compare-and-swap so concurrent writers from different
// machines converge without lost updates (#246 Phase B).
//
// The BudgetStore interface stays whole-document (Load returns the full
// LedgerState); the per-object layout and CAS live entirely inside this type.
// The opaque Token carries a serialized map of per-object ETags (s3Token). A
// conditional write that fails with 412, or with 409 ConditionalRequestConflict
// (isWriteConflict), is reported as ErrBudgetStoreConflict;
// the caller re-loads and re-applies its own changes (saveMerged, #1031), so
// this type never merges on its own.
type s3Store struct {
	client s3API
	bucket string
	prefix string // normalized to end with "/"
	ctx    context.Context

	// mirror is an optional local write-through cache used to serve reads when S3
	// is unreachable. Nil disables mirroring.
	mirror *localStore

	// loaded is each object's ETag and body as of the most recent Load, so Save
	// can skip objects it would rewrite byte-for-byte. Not writing an unchanged
	// object keeps writers that touch different projects from conflicting.
	loaded map[string]loadedObject

	// wait backs off between Load's reads of a store that changed while it
	// read it (#1609); nil is mergeSaveDelay's backoff, cut short when ctx is
	// done.
	wait func(attempt int)

	// lastMoved is the last of saveMerged's re-reads (reread) that met a
	// move, for its stable-object rule.
	lastMoved *storeRead

	// logger gets the store's warnings; nil is slog.Default.
	logger *slog.Logger

	// mirrorCause is why the last Load served the mirror: S3's error; nil
	// when it read S3 (servedMirror). mirrorWritten is when the mirror it
	// served was last written, zero when that can't be told.
	mirrorCause   error
	mirrorWritten time.Time
}

// loadedObject is one store object as read by Load.
type loadedObject struct {
	etag string
	body []byte
}

// s3Token is the concrete payload serialized into the opaque cost.Token. It maps
// each persisted object to the ETag observed at Load time. An empty ETag for a
// key means the object did not exist (first write uses If-None-Match:*).
type s3Token struct {
	Global   string            `json:"global"`
	Projects map[string]string `json:"projects"`
}

func encodeToken(t s3Token) Token {
	b, err := json.Marshal(t)
	if err != nil {
		return ""
	}
	return Token(b)
}

// decodeToken is tolerant: an empty or malformed token decodes to the zero value,
// which drives every object down the "unknown ETag" path (re-GET before write)
// rather than risking an unsafe unconditional overwrite.
func decodeToken(tok Token) s3Token {
	t := s3Token{Projects: map[string]string{}}
	if tok == "" {
		return t
	}
	_ = json.Unmarshal([]byte(tok), &t)
	if t.Projects == nil {
		t.Projects = map[string]string{}
	}
	return t
}

// projectDoc is the per-project S3 object: one budget plus that project's ledger.
// Carried is the project's carried-forward totals (#1275). It lives with the
// records it summarizes, so trimming a record and carrying it forward is one
// object write, never split by a save that lands partly.
type projectDoc struct {
	Version int                  `json:"version"`
	Budget  config.ProjectBudget `json:"budget"`
	Records []CostRecord         `json:"records,omitempty"`
	Carried *CarriedTotals       `json:"carried,omitempty"`
}

// globalDoc is the global.json S3 object: the global budget plus records that
// aren't attributable to a project with its own object, and those records'
// carried-forward totals by project ID (#1275).
type globalDoc struct {
	Version      int                      `json:"version"`
	Records      []CostRecord             `json:"records,omitempty"`
	Carried      map[string]CarriedTotals `json:"carried,omitempty"`
	GlobalBudget *config.GlobalBudget     `json:"global_budget,omitempty"`
	AlertConfig  *BudgetAlertConfig       `json:"alert_config,omitempty"` // #630

	// ProjectObjects names, sorted, the projects that had objects of their own
	// when this was written (#1609): the objects holding the records that
	// aren't here. Save always writes it, an empty list for none, so it is nil
	// only in a global.json an older version wrote. Older versions ignore it.
	ProjectObjects []string `json:"project_objects"`
}

// parseStoreSpec classifies a budget-store location. An empty spec means the
// default local store, and a local file path means the local store at that
// file. An s3://bucket/prefix spec selects the S3 store; the prefix is
// normalized to end with "/" and defaults to ".cargoship/" when only a bucket is
// given. Any other URL is an error: it used to be taken as a local file named
// after the URL (#1317).
func parseStoreSpec(spec string) (isS3 bool, bucket, prefix string, err error) {
	if spec == "" {
		return false, "", "", nil
	}
	if !strings.HasPrefix(spec, "s3://") {
		if isStoreURL(spec) {
			return false, "", "", fmt.Errorf("unsupported budget store %q: use s3://bucket/prefix or a local file path", spec)
		}
		return false, "", "", nil
	}
	rest := strings.TrimPrefix(spec, "s3://")
	if rest == "" {
		return false, "", "", fmt.Errorf("invalid s3 store spec %q: missing bucket", spec)
	}
	bucket, prefix, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return false, "", "", fmt.Errorf("invalid s3 store spec %q: missing bucket", spec)
	}
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		prefix = strings.TrimSuffix(defaultStorePrefix, "/")
	}
	return true, bucket, prefix + "/", nil
}

// isStoreURL reports whether a store spec is a URL (scheme://...) rather than
// a local file path.
func isStoreURL(spec string) bool {
	return strings.Contains(spec, "://")
}

// ValidateStoreSpec checks a budget store location: empty (the default), a
// local file path, or s3://bucket[/prefix] (#1317).
func ValidateStoreSpec(spec string) error {
	_, _, _, err := parseStoreSpec(spec)
	return err
}

// newS3Store builds an S3-backed store. client must be non-nil (*s3.Client in
// production, a fake in tests). mirror may be nil to disable the local cache.
func newS3Store(ctx context.Context, client s3API, bucket, prefix string, mirror *localStore) *s3Store {
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &s3Store{
		client: client,
		bucket: bucket,
		prefix: prefix,
		ctx:    ctx,
		mirror: mirror,
	}
}

func (s *s3Store) globalKey() string { return s.prefix + globalObjectName }

func (s *s3Store) projectKey(projectID string) string {
	return s.prefix + projectsPrefix + url.PathEscape(projectID) + ".json"
}

// Load lists and fetches every store object, reassembling the whole LedgerState
// and a composite token of per-object ETags. A missing/empty store is not an
// error (empty state). When S3 is unreachable and a mirror is configured, it
// serves the cached state with an empty token (so a Save against it can only
// create objects, never overwrite them off stale cache). An object that exists
// but does not parse is an error wrapping ErrBudgetStoreCorrupt, and is never
// papered over with the mirror. Nor is a mirror that was never written (#1078):
// it would load as an empty state, and every budget would silently go
// unenforced while S3 is down. Nor is a store that S3 served but other writers
// kept changing while it was read (ErrBudgetStoreConflict, #1609): S3 is up,
// so the caller retries it; the mirror's copy is older than either read, and a
// gate reading it would count less than the store holds. Nor is a read cut
// short by its context (Ctrl-C). Nor is an object that holds another
// project's budget (misfiledObjectError).
//
// saveMerged's re-read after another writer got in first is reread, which
// reads once.
func (s *s3Store) Load() (LedgerState, Token, error) {
	return s.load(s.loadFromS3)
}

// reread is saveMerged's re-read after another writer got in first
// (loadFor): Load, reading once (rereadOnce).
func (s *s3Store) reread() (LedgerState, Token, error) {
	return s.load(s.rereadOnce)
}

// load is Load, reading the store with read.
func (s *s3Store) load(read func() (LedgerState, Token, error)) (LedgerState, Token, error) {
	state, tok, err := read()
	s.mirrorCause, s.mirrorWritten = nil, time.Time{}
	if err != nil {
		if s.mirror != nil && !errors.Is(err, ErrBudgetStoreCorrupt) &&
			!errors.Is(err, ErrBudgetStoreConflict) && !errors.Is(err, errStoreMoved) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			if ms, mTok, mErr := s.mirror.Load(); mErr == nil && mTok != localTokenAbsent {
				s.mirrorCause, s.mirrorWritten = err, s.mirror.modTime()
				return ms, "", nil // empty token: reads OK, writes must re-Load from S3
			}
		}
		return LedgerState{}, "", err
	}
	return state, tok, nil
}

// servedMirror is why a Load of store that returned tok served the S3
// store's local mirror, a *BudgetsFromMirrorError; nil when it read the
// store (#1987 review I2). Only the mirror gives an S3
// store's read an empty token: S3's always names its objects' ETags.
func servedMirror(store BudgetStore, tok Token) error {
	s, ok := store.(*s3Store)
	if !ok || s.mirror == nil || tok != "" {
		return nil
	}
	cause := s.mirrorCause
	if cause == nil {
		cause = errors.New("the cause wasn't kept")
	}
	return &BudgetsFromMirrorError{Store: "s3://" + s.bucket + "/" + s.prefix, Written: s.mirrorWritten, Err: cause}
}

// corruptObjectError names an unparseable store object (#1031).
func (s *s3Store) corruptObjectError(key string, err error) error {
	return fmt.Errorf("%w: s3://%s/%s: %v (budgets cannot be enforced from it; cargoship will not overwrite it, so repair or remove the object)",
		ErrBudgetStoreCorrupt, s.bucket, key, err)
}

// misfiledObjectError names a project object, key, whose budget is another
// project's: the object is keyID's, as its key names it, and the budget in it
// names innerID. cargoship never writes one; a hand edit or a copy does.
//
// It matches ErrBudgetStoreCorrupt, so the read fails, the local copy isn't
// served, and nothing is written over the object. Read as keyID's (the
// review's round 4), the budget was enforced on keyID, innerID had none, and
// the next save moved the records in it that innerID recorded to global.json,
// all without a word. Read as innerID's, as v0.51 and older read it, a save
// wrote the budget to innerID's object on the condition of the ETag of
// keyID's, and left keyID's in place. cargoship can't tell which project the
// budget is for, so it enforces neither (the review's round 6).
func (s *s3Store) misfiledObjectError(key, keyID, innerID string) error {
	return fmt.Errorf("%w: s3://%s/%s is project %q's object, but the budget in it is project %q's (cargoship can't tell which project the budget is for, so it enforces neither and will not overwrite the object: set its project_id to %q, or move it to s3://%s/%s)",
		ErrBudgetStoreCorrupt, s.bucket, key, keyID, innerID, keyID, s.bucket, s.projectKey(innerID))
}

// loadAttempts is how many reads of the store loadFromS3 makes for one that no
// write changed while it ran (#1609).
const loadAttempts = 5

// errStoreMoved reports that the store's objects changed while loadOnce read
// them, so what it read may not add up.
var errStoreMoved = errors.New("the store's objects changed while they were read")

// loadFromS3 reads the whole store, again if a budget move may have hidden
// records from the read (#1609), backing off between reads, and gives up with
// ErrBudgetStoreConflict after loadAttempts reads.
//
// A read lists the objects and then gets them one at a time. `budget set` and
// `budget remove` move a project's records between global.json and the
// project's object in two writes (Save): a set writes the project's object,
// then global.json without the records; a remove writes global.json with them,
// then deletes the object. A read that met a move halfway could find the
// records in neither object, and a budget gate reading then under-counted the
// project's spend. Only a move can hide a record, and a move shows in one of
// two ways:
//
//   - a listed object is gone when it is read (a remove deleted it), or
//   - the global.json read names a project object the read didn't list (a set
//     created it, then moved records out of global.json into it).
//
// Records appended by other uploads, the steady writes of a fleet, move no
// record, so a read that meets them stands (the review's second round: every
// changed ETag counted as a move, and under a fleet's writes reads retried and
// gave up). A global.json an older version wrote doesn't name its project
// objects, so for it the read lists again and any change in the names is a
// move, as before.
//
// global.json can name an object that is gone for good: a remove's delete that
// landed after another writer rewrote global.json from a read taken before the
// remove. That is not a move under way, so when a second read finds the same
// global.json naming the same missing objects, the read stands, with a warning,
// rather than failing every Load until the store is repaired by hand. Any
// budget change rewrites global.json from what exists, and repairs it.
func (s *s3Store) loadFromS3() (LedgerState, Token, error) {
	wait := s.wait
	if wait == nil {
		// Cut short by Ctrl-C (the review's round 4): time.Sleep waited out
		// every backoff.
		wait = func(attempt int) { sleepCtx(s.ctx, mergeSaveDelay(attempt)) }
	}
	var last *storeRead
	for attempt := 1; ; attempt++ {
		read, err := s.loadOnce()
		if err != nil && !errors.Is(err, errStoreMoved) {
			return LedgerState{}, "", err
		}
		if err == nil && len(read.unlisted) == 0 {
			s.loaded = read.loaded
			return read.state, read.token, nil
		}
		if err == nil {
			if last != nil && sameETag(last.globalETag, read.globalETag) && slices.Equal(last.unlisted, read.unlisted) {
				s.log().Warn("budget store: global.json names project objects that don't exist; their spend can't be counted, and the next budget change rewrites global.json without them",
					"store", "s3://"+s.bucket+"/"+s.prefix, "projects", quoteIDs(read.unlisted))
				s.loaded = read.loaded
				return read.state, read.token, nil
			}
			last = &read
			err = s.unlistedError(read.unlisted)
		}
		if attempt == loadAttempts {
			return LedgerState{}, "", fmt.Errorf("%w: s3://%s/%s: %d reads in a row: %w",
				ErrBudgetStoreConflict, s.bucket, s.prefix, loadAttempts, err)
		}
		wait(attempt)
		if cerr := s.ctx.Err(); cerr != nil {
			return LedgerState{}, "", fmt.Errorf("read budget store s3://%s/%s: %w", s.bucket, s.prefix, cerr)
		}
	}
}

// rereadOnce is saveMerged's re-read after another writer got in first
// (reread): one read of the store, and a read that met a move is
// ErrBudgetStoreConflict for saveMerged to retry after its own backoff. Each
// of saveMerged's attempts re-read with a full Load, so a move retried up to
// loadAttempts reads, with backoffs, inside each of up to
// maxMergeSaveAttempts attempts (the review's round 4).
//
// As in loadFromS3, a global.json naming the same missing objects at the same
// ETag as the last such read is a stable missing object, and the read stands.
// A read that met a move is never written from, so this never under-counts.
//
// Only saveMerged reads this way, and it says so (loadFor). This used to be
// any Load within 2s of a lost conditional write or a Load that gave up, so a
// budget gate's Reload then read once too, and failed on a move that a full
// Load reads through (the review's round 6).
func (s *s3Store) rereadOnce() (LedgerState, Token, error) {
	read, err := s.loadOnce()
	if err == nil && len(read.unlisted) > 0 {
		last := s.lastMoved
		if last != nil && sameETag(last.globalETag, read.globalETag) && slices.Equal(last.unlisted, read.unlisted) {
			s.log().Warn("budget store: global.json names project objects that don't exist; their spend can't be counted, and the next budget change rewrites global.json without them",
				"store", "s3://"+s.bucket+"/"+s.prefix, "projects", quoteIDs(read.unlisted))
		} else {
			s.lastMoved = &read
			err = s.unlistedError(read.unlisted)
		}
	}
	if errors.Is(err, errStoreMoved) {
		return LedgerState{}, "", fmt.Errorf("%w: s3://%s/%s: one read: %w",
			ErrBudgetStoreConflict, s.bucket, s.prefix, err)
	}
	if err != nil {
		return LedgerState{}, "", err
	}
	s.lastMoved = nil
	s.loaded = read.loaded
	return read.state, read.token, nil
}

// unlistedError is errStoreMoved for a global.json naming project objects the
// read didn't list.
func (s *s3Store) unlistedError(unlisted []string) error {
	return fmt.Errorf("%w: %s names project objects that weren't listed: %s",
		errStoreMoved, s.globalKey(), quoteIDs(unlisted))
}

// log is the store's logger.
func (s *s3Store) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

// quoteIDs renders project IDs for a log line or an error, each quoted: they
// are user input (the review's round 4).
func quoteIDs(ids []string) string {
	q := make([]string, len(ids))
	for i, id := range ids {
		q[i] = strconv.Quote(id)
	}
	return strings.Join(q, ", ")
}

// sleepCtx sleeps d, or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// storeRead is one read of the whole store.
type storeRead struct {
	state  LedgerState
	token  Token
	loaded map[string]loadedObject

	// globalETag is global.json's ETag as read, and unlisted the project
	// objects it names that the read didn't list, sorted.
	globalETag string
	unlisted   []string
}

// sameETag reports whether two ETags name the same object version. S3 quotes
// them; some S3-compatible stores and proxies don't, or change the hex case.
func sameETag(a, b string) bool {
	return strings.EqualFold(strings.Trim(a, `"`), strings.Trim(b, `"`))
}

// projectObjectIDs is the sorted IDs of budgets' project objects, as
// globalDoc.ProjectObjects names them: never nil, so an empty list is written.
func projectObjectIDs(budgets map[string]config.ProjectBudget) []string {
	ids := make([]string, 0, len(budgets))
	for id := range budgets {
		if id != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// storeKeys is the store's own objects among keys, global.json and the project
// objects, sorted.
func (s *s3Store) storeKeys(keys []string) []string {
	pfx := s.prefix + projectsPrefix
	var out []string
	for _, k := range keys {
		if k == s.globalKey() || strings.HasPrefix(k, pfx) && strings.HasSuffix(k, ".json") {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// loadOnce is one read of the whole store, or errStoreMoved when a listed
// object was gone by the time it was read. A global.json that names project
// objects the read didn't list is reported in storeRead.unlisted, for
// loadFromS3 to judge.
func (s *s3Store) loadOnce() (storeRead, error) {
	keys, err := s.listKeys()
	if err != nil {
		return storeRead{}, err
	}

	state := LedgerState{Version: StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{}}
	tokenData := s3Token{Projects: map[string]string{}}
	loaded := map[string]loadedObject{}
	seen := map[string]bool{} // record identities contributed by earlier objects
	read := storeRead{}
	var named []string // the project objects global.json names; nil if it doesn't
	hasGlobal := hasKey(keys, s.globalKey())

	// Global object.
	if hasGlobal {
		body, etag, gErr := s.getObject(s.globalKey())
		if gErr != nil {
			return storeRead{}, gErr
		}
		if body == nil {
			return storeRead{}, fmt.Errorf("%w: %s was listed, then gone", errStoreMoved, s.globalKey())
		}
		var gd globalDoc
		if uErr := json.Unmarshal(body, &gd); uErr != nil {
			return storeRead{}, s.corruptObjectError(s.globalKey(), uErr)
		}
		state.Records = appendDistinct(state.Records, gd.Records, seen)
		for id, c := range gd.Carried {
			state.Carried = mergeCarried(state.Carried, id, c)
		}
		tokenData.Global = etag
		state.GlobalBudget = gd.GlobalBudget
		state.AlertConfig = gd.AlertConfig
		loaded[s.globalKey()] = loadedObject{etag: etag, body: body}
		read.globalETag = etag
		named = gd.ProjectObjects
	}

	// Project objects.
	pfx := s.prefix + projectsPrefix
	readIDs := map[string]bool{}
	for _, key := range keys {
		if !strings.HasPrefix(key, pfx) || !strings.HasSuffix(key, ".json") {
			continue
		}
		body, etag, gErr := s.getObject(key)
		if gErr != nil {
			return storeRead{}, gErr
		}
		if body == nil {
			return storeRead{}, fmt.Errorf("%w: %s was listed, then gone", errStoreMoved, key)
		}
		var pd projectDoc
		if uErr := json.Unmarshal(body, &pd); uErr != nil {
			return storeRead{}, s.corruptObjectError(key, uErr)
		}
		// The object's key names the project, as Save writes it and
		// global.json's project_objects names it. Filing the budget under
		// the ID inside the object made global.json name an object no read
		// found, so every Load backed off and warned, and a Save wrote the
		// budget to a second object (the review's round 4). An object whose
		// budget names another project is refused (misfiledObjectError).
		id := projectIDFromKey(key, pfx)
		if inner := pd.Budget.ProjectID; inner != "" && inner != id {
			return storeRead{}, s.misfiledObjectError(key, id, inner)
		}
		if id != "" {
			state.ProjectBudgets[id] = pd.Budget
			tokenData.Projects[id] = etag
			loaded[key] = loadedObject{etag: etag, body: body}
			readIDs[id] = true
		}
		state.Records = appendDistinct(state.Records, pd.Records, seen)
		if pd.Carried != nil && id != "" {
			state.Carried = mergeCarried(state.Carried, id, *pd.Carried)
		}
	}

	switch {
	case named != nil:
		for _, id := range named {
			if !readIDs[id] {
				read.unlisted = append(read.unlisted, id)
			}
		}
		slices.Sort(read.unlisted)
	case hasGlobal:
		// A global.json from an older version doesn't name its project
		// objects: an object created or deleted since the listing may be a move.
		after, err := s.listKeys()
		if err != nil {
			return storeRead{}, err
		}
		if !slices.Equal(s.storeKeys(keys), s.storeKeys(after)) {
			return storeRead{}, fmt.Errorf("%w: the objects listed changed", errStoreMoved)
		}
	}

	read.state, read.token, read.loaded = state, encodeToken(tokenData), loaded
	return read, nil
}

// Save splits the whole LedgerState into per-object docs and writes each one
// that changed with a conditional PUT (CAS) against the ETag in token. state is
// the complete document: a nil GlobalBudget or AlertConfig is written as unset.
// A 412 or a 409 (isWriteConflict) on any object returns ErrBudgetStoreConflict; objects already written
// in this call stay written, which is safe because the caller re-loads and
// re-applies the same change set (saveMerged), and the re-load reads once
// (reread).
func (s *s3Store) Save(state LedgerState, token Token) error {
	prev := decodeToken(token)

	// Route records to their owning object: a record whose ProjectID has a budget
	// goes in that project's object; everything else goes to global.json.
	projRecords, globalRecords := routeRecords(state.Records, state.ProjectBudgets)

	// Carried totals go with their project's records (#1275).
	var globalCarried map[string]CarriedTotals
	for id, c := range state.Carried {
		if _, ok := state.ProjectBudgets[id]; ok && id != "" {
			continue
		}
		if globalCarried == nil {
			globalCarried = map[string]CarriedTotals{}
		}
		globalCarried[id] = c
	}

	// Write each project object.
	for id, budget := range state.ProjectBudgets {
		doc := projectDoc{Version: StoreVersion, Budget: budget, Records: projRecords[id]}
		if c, ok := state.Carried[id]; ok && id != "" {
			doc.Carried = &c
		}
		if err := s.saveObject(s.projectKey(id), prev.Projects[id], doc); err != nil {
			return err
		}
	}

	gdoc := globalDoc{Version: StoreVersion, Records: globalRecords, Carried: globalCarried, GlobalBudget: state.GlobalBudget, AlertConfig: state.AlertConfig,
		ProjectObjects: projectObjectIDs(state.ProjectBudgets)}
	if err := s.saveObject(s.globalKey(), prev.Global, gdoc); err != nil {
		return err
	}

	// Delete project objects that existed before but are gone now (budget
	// removed). Their records were just routed into global.json above, so the
	// delete comes last; a failure is returned, or the next Load would resurrect
	// the budget.
	for id := range prev.Projects {
		if _, still := state.ProjectBudgets[id]; still {
			continue
		}
		key := s.projectKey(id)
		if _, err := s.client.DeleteObject(s.ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(key),
		}); err != nil && !isNotFound(err) {
			return fmt.Errorf("delete %s: %w", key, err)
		}
	}

	// Best-effort write-through to the local mirror so reads work offline. The
	// authoritative S3 write already succeeded, so a mirror failure is not one.
	if s.mirror != nil {
		_ = s.mirror.Save(state, "")
	}
	return nil
}

// saveObject marshals doc and writes it with a conditional PUT, unless the
// object is byte-for-byte what the last Load read at the same ETag.
func (s *s3Store) saveObject(key, knownETag string, doc any) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", key, err)
	}
	if lo, ok := s.loaded[key]; ok && knownETag != "" && lo.etag == knownETag && bytes.Equal(lo.body, data) {
		return nil
	}
	return s.putConditional(key, data, knownETag)
}

// putConditional writes data to key only if the object is still at knownETag
// (If-Match), or still absent when knownETag is empty (If-None-Match: *). A 412
// PreconditionFailed, or a 409 ConditionalRequestConflict (isWriteConflict),
// is returned wrapping ErrBudgetStoreConflict.
func (s *s3Store) putConditional(key string, data []byte, knownETag string) error {
	in := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(data),
	}
	if knownETag == "" {
		in.IfNoneMatch = aws.String("*") // create-only: fail if it already exists
	} else {
		in.IfMatch = aws.String(knownETag) // update: fail if changed under us
	}
	if _, err := s.client.PutObject(s.ctx, in); err != nil {
		if isWriteConflict(err) {
			return fmt.Errorf("conditional put %s: %w (%w)", key, ErrBudgetStoreConflict, err)
		}
		return fmt.Errorf("conditional put %s: %w", key, err)
	}
	return nil
}

// getObject fetches an object body and ETag. A NoSuchKey / 404 is reported as a
// nil body with an empty ETag (absent), not an error.
func (s *s3Store) getObject(key string) ([]byte, string, error) {
	out, err := s.client.GetObject(s.ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("get %s: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := readBounded(out.Body, objectSize(out.ContentLength), maxStoreDocBytes)
	if isStoreDocTooLarge(err) {
		return nil, "", s.corruptObjectError(key, err)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", key, err)
	}
	return body, aws.ToString(out.ETag), nil
}

// listKeys lists the keys of the objects under the store's prefix.
func (s *s3Store) listKeys() ([]string, error) {
	var keys []string
	var token *string
	for {
		out, err := s3list.ListObjectsV2(s.ctx, s.client, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(s.prefix),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", s.prefix, err)
		}
		for _, obj := range out.Contents {
			keys = append(keys, aws.ToString(obj.Key))
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			break
		}
		token = out.NextContinuationToken
	}
	return keys, nil
}

// --- helpers ---

// routeRecords partitions records: those whose ProjectID has a budget object go
// under that project; everything else (including empty ProjectID) goes global.
func routeRecords(records []CostRecord, budgets map[string]config.ProjectBudget) (perProject map[string][]CostRecord, global []CostRecord) {
	perProject = map[string][]CostRecord{}
	for _, r := range records {
		if _, ok := budgets[r.ProjectID]; ok && r.ProjectID != "" {
			perProject[r.ProjectID] = append(perProject[r.ProjectID], r)
		} else {
			global = append(global, r)
		}
	}
	return perProject, global
}

// appendDistinct appends one object's records to dst, skipping any whose
// identity an earlier object already contributed. A budget set or remove moves a
// project's records between global.json and the project's object in two writes;
// if the second never lands, a record is briefly in both, and it must count once.
// Records repeated within one object are kept as they are.
func appendDistinct(dst, recs []CostRecord, seen map[string]bool) []CostRecord {
	mine := make([]string, 0, len(recs))
	for _, r := range recs {
		k := recordKey(r)
		if seen[k] {
			continue
		}
		dst = append(dst, r)
		mine = append(mine, k)
	}
	for _, k := range mine {
		seen[k] = true
	}
	return dst
}

// mergeCarried files one object's carried totals c for project id into dst,
// allocating it if needed. A budget set or remove moves a project's carried
// totals between global.json and its object in two writes, so until the second
// lands both hold a copy. Carried totals only grow, and each copy is the
// project's totals as of some save, so the copy holding more records is the
// newer one; the two are never added.
func mergeCarried(dst map[string]CarriedTotals, id string, c CarriedTotals) map[string]CarriedTotals {
	if dst == nil {
		dst = map[string]CarriedTotals{}
	}
	if have, ok := dst[id]; !ok || c.Records > have.Records {
		dst[id] = c
	}
	return dst
}

// recordKey is the identity used to dedupe records across concurrent writers.
func recordKey(r CostRecord) string {
	return r.JobID + "\x00" + r.FileName + "\x00" + r.Timestamp.UTC().Format(time.RFC3339Nano)
}

// validateProjectID rejects project IDs that would be unsafe as an S3 object key
// component: path separators and control characters. Normal manifest upload IDs
// (e.g. "20251206-abc123") and typical user labels pass.
func validateProjectID(id string) error {
	if strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("project ID %q must not contain path separators", id)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("project ID %q must not contain control characters", id)
		}
	}
	return nil
}

func projectIDFromKey(key, pfx string) string {
	name := strings.TrimSuffix(strings.TrimPrefix(key, pfx), ".json")
	if id, err := url.PathUnescape(name); err == nil {
		return id
	}
	return name
}

func hasKey(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// isWriteConflict reports whether err is S3 refusing a conditional write
// because another write got there first: 412 PreconditionFailed, the object
// isn't at the ETag the write names (or exists, for If-None-Match: *), or
// 409 ConditionalRequestConflict, another conditional write to the key is
// in progress (#2880 review, round 9), which S3 answers a racing one with.
// Either way the writer reads the object again and retries, as
// pkg/manifest's conditional writes do. Neither is a modeled SDK error type,
// so it is detected by the generic smithy APIError code.
func isWriteConflict(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "PreconditionFailed", "ConditionalRequestConflict":
		return true
	}
	return false
}

// isRequestConflict reports whether err is S3's 409
// ConditionalRequestConflict: another conditional write to the key is in
// progress, so the object may not exist yet (isWriteConflict).
func isRequestConflict(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict"
}

// isNotFound reports whether err is a NoSuchKey (modeled) or a generic 404.
func isNotFound(err error) bool {
	var nsk *s3types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchKey" || apiErr.ErrorCode() == "NotFound")
}
