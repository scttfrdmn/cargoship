package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// syncRunParams carries the inputs for one headless incremental sync cycle (#604).
// It mirrors the inputs `cargoship sync` resolves from flags; the daemon
// (`cargoship ghostship run`) reuses it to drive the same real engine on an
// interval. prefix is already writer-folded (see pipeline.WriterPrefix).
type syncRunParams struct {
	s3Client     *s3.Client
	bucket       string
	prefix       string
	sourcePath   string
	region       string
	writerID     string
	storageClass string
	tagChunks    bool // #1077: opt-in lifecycle tag (ghostship run --tag-chunks / tag_chunks)
	// trustKeys is ghostship run's --trust-manifest-key (#2363): the check of
	// the chain a cycle builds on notes an encrypted version sealed under one.
	trustKeys        []string
	shardCount       int
	shardStrategy    string
	compressionLevel int // 0 = content-aware per-chunk selection
	useChecksum      bool
	trackDeletes     bool
	// #1450: the config's watch_paths[].allow_empty_source and
	// max_delete_percent (0 = manifest.DefaultMaxDeletePercent).
	allowEmptySource bool
	maxDeletePercent int
	// #1632: a single source's opt-ins are flags (--allow-empty-source,
	// --max-delete-percent, and #2416 --trust-manifest-key), so its refusals
	// name those, not the config's keys.
	guardFlagOptIns bool
	// #710: patterns from the signed config's watch_paths[].exclude_patterns. Matched
	// per path segment relative to the source, so a directory pattern excludes its
	// whole subtree.
	excludePatterns []string
	force           bool
	dryRun          bool
	projectID       string        // #629: cost/cap attribution key (ghostship: the writer id)
	costMgr         *cost.Manager // #629: pre-write cap gate, and the record of each cycle; nil = neither
	// hold is the cycle's budget reservation, which runOneSync sets once
	// its gate makes it, for the cycle's records to mark counted (#2880
	// review); nil for none.
	hold *cost.BudgetHold
	// budget is the agent's cost manager, which its cycle loop sets costMgr
	// from, and the context its budget store was loaded under, which each
	// record of the cycle bounds (#2956). nil for a cycle run with no
	// agent's, as a test's is: costMgr's store is as its caller loaded it.
	budget *agentBudget
	// ignoreBudget is --ignore-budget (#2171): costMgr records each cycle,
	// but doesn't gate it, as `sync --ignore-budget` records but checks
	// nothing.
	ignoreBudget bool
	// #990: the signed config's s3_config.kms_key_id and encrypt_manifest. The
	// KMS client also decrypts an encrypted predecessor read from S3.
	enc syncEncryption
	// #1641: the config's watch_paths[].drop_encryption (--drop-encryption for
	// a single source). A cycle with weaker encryption than the dataset it
	// would continue starts a new dataset instead of being refused.
	dropEncryption bool

	// #1359: the config's watch_paths[].follow_root_symlink. The ghostship
	// cycle follows a sourcePath that is a symbolic link only with it, and pins
	// where it points (watchRoot); runOneSync itself never follows one.
	followRootSymlink bool
	// sourceLink is the watch path as configured when the cycle followed it, a
	// symbolic link, to the directory in sourcePath; "" otherwise. Each
	// version records it as source_link, as sync does (#1359).
	sourceLink string
	// pinWarning is what the ghostship cycle's heartbeat says of the watch
	// path's pin, when the cycle couldn't save it: a directory's first pin to
	// itself (#2758 review round 3), "" otherwise.
	pinWarning string

	// chunkFlags are the chunk-only flags set on ghostship run's command line;
	// any packs each cycle into chunks (#1647, syncPipelineParams.chunkFlags).
	chunkFlags []string

	// P1: local manifest cache. A write-only identity cannot GET its own previous
	// manifest, so without this the delta is always computed against nil and every
	// cycle re-uploads the whole source. nil disables the cache entirely.
	manifestCache       *manifestcache.Store
	manifestCacheMaxAge time.Duration // 0 = manifestcache.DefaultMaxAge
	// cacheKeyAsWritten is the source path an agent before v0.52.0 keyed the
	// watch path's manifest cache entry by, when it isn't sourcePath: the
	// path as written, for one given relative (#1939). "" otherwise. #3170:
	// the cycle no longer moves that entry to its own key, but it still
	// looks for it: one there is refused with the format floor's way on
	// (refusedCacheRecords), as it was before the move, since a write-only
	// writer that passed over it would fork a new dataset of the path.
	cacheKeyAsWritten string

	// rootCheck checks that sourcePath is still the directory the ghostship
	// cycle's check of its watch path found (#2206, rootPin.check), just
	// before the scan, after it, and before the upload. nil checks nothing.
	rootCheck func(stage string) error
	// root is sourcePath, opened for the cycle's reads as the ghostship
	// cycle's check of its watch path pinned it (#2273, holdingRoot), for
	// the caller to close; nil, for a cycle with no rootCheck, opens it as
	// the cycle starts.
	root *sourcefs.Root
}

// syncRunResult reports what one sync cycle did, for the caller to log.
type syncRunResult struct {
	NoChanges    bool
	Delta        *manifest.DeltaResult
	Result       *pipeline.Result
	SyncType     string
	PrevUploadID string

	// DeltaSource is "s3", "cache" or "none" — see fleet.SourceStatus.DeltaSource.
	DeltaSource string
	// CacheNote carries a non-fatal manifest-cache problem for the caller to log: an
	// entry that existed but was rejected (corrupt, expired, wrong destination), or a
	// save that failed. Empty when the cache behaved normally, including when it simply
	// had no entry yet.
	CacheNote string
	// CostNote carries a failure to record the cycle's cost against the writer's
	// budget (#991), or the cost of the version it builds on when nothing
	// recorded that (#1934), or a part of the cycle the budget gate couldn't
	// price (#1987 review), for the caller to log. The bytes are in S3 either
	// way.
	CostNote string
	// ParentWarning says, for the heartbeat, that the version this cycle
	// would have built on was gone, so it uploaded a full version, or that
	// it couldn't be confirmed (#1561). Empty otherwise.
	ParentWarning string
	// ParentNote says, for the heartbeat's note, what the cycle couldn't
	// check of the version it built on that needs no action now: that its
	// manifest cache entry, written before v0.52.0, records no chain, which
	// this writer can't read to find, until the entry expires (#2016
	// review). The heartbeat keeps it beside a warning. And what the check
	// of the chain it built on noted (#2363 review): a version accepted on
	// --trust-manifest-key, or one it couldn't prove genuine for its age.
	// Empty otherwise.
	ParentNote string
	// ScanWarning says, for the heartbeat, that this cycle's scan found
	// more than max_delete_percent fewer files than the writer's cycles last
	// found, so the count a full version is checked against stays as it was,
	// or that the record of that count couldn't be used (#1639 review). Empty
	// otherwise.
	ScanWarning string
	// ModeNote says that the cycle's chunk-only flags don't apply to it: it
	// is an incremental of a dataset whose versions are direct objects, and
	// keeps that until the dataset's next full version (#1798 review round
	// 1). Empty otherwise.
	ModeNote string
	// SnapshotNote says that the snapshot of the version a cycle builds on
	// couldn't be saved, when the cycle left nothing to resume (#1906). That
	// matters only to a resume, so the heartbeat doesn't carry it, and the
	// agent logs it: at info for a cycle that completed, and at warn for one
	// that failed and left no state to resume from either (#1965 review N2).
	// A state directory that stays broken was otherwise seen nowhere. It is
	// set on a failed cycle's result too, which is then not nil. Empty
	// otherwise.
	SnapshotNote string
	// ModeWarning says that the cycle's version mixes its dataset's transfer
	// modes: --encrypt-manifest packed an incremental of a dataset whose
	// versions are direct objects into chunks, and from then on `dataset
	// prune` refuses the dataset (#1854), or that its version gives a dataset
	// whose versions have plaintext manifests an encrypted one, which prune
	// refuses too (#1888). The agent logs it at WARN and puts
	// it in the heartbeat. A failed cycle records no version, so it has one
	// only when its manifest may be stored (#1622). Empty otherwise.
	ModeWarning string
	// PendingNote says what the cycle did with the version the last one
	// couldn't confirm it stored (#1952): it builds on it, or stores its
	// changes again. The agent logs it at INFO. Empty otherwise.
	PendingNote string
	// PendingWarning is, for a cycle that failed, the warning of a version
	// the last one couldn't confirm it stored, which this one didn't build
	// on (#1952 review G2). The agent logs it at WARN and puts it in the
	// heartbeat with the failure: the cycle that stores the change next
	// stores a second version of it, if the first is stored. A cycle that
	// succeeds has it in ParentWarning. Empty otherwise.
	PendingWarning string
}

// runOneSync performs exactly one incremental-sync cycle headlessly (no prints, no
// prompts): download the previous manifest (unless forced) → scan → compute delta →
// short-circuit on no-changes/dry-run → resolve the dataset version → build the sync
// pipeline config → run the real pipeline. It is the same sequence `cargoship sync`
// performs, factored for reuse by the ghostship daemon. Unlike the sync command it
// also treats a non-Success pipeline result as an error, so a daemon cycle that
// fails is surfaced rather than silently logged as done.
func runOneSync(ctx context.Context, p syncRunParams) (rres *syncRunResult, rerr error) {
	// #2273: the cycle reads sourcePath through one handle on it: the
	// delta scan and the pipeline both read below it. A directory on its
	// path, or the path itself, swapped for a link after it was opened
	// changes nothing either reads. A ghostship cycle's was opened as its
	// check of its watch path pinned it, to that handle's identity
	// (holdingRoot), and the checks at each stage (#2206) compare the path
	// with it, so a cycle that finds a swap still stops and says so. #2273
	// review: a cycle with a check reads through no other handle, so one
	// given none is refused, rather than open the path again.
	root, closeRoot, err := cycleRoot(p)
	if err != nil {
		return nil, err
	}
	defer closeRoot()
	defer noteCacheReplaced(&p, &rres) // #3170 review, round 4, rule C
	// #2363: the key it stores the version under is the dataset's, for the
	// check of the versions it builds on.
	// #2363 review: and what the check notes, as a version accepted on
	// --trust-manifest-key, is the cycle's ParentNote, which the agent logs
	// and the heartbeat carries. It had no notes writer, so the note went
	// nowhere.
	var chainNotes strings.Builder
	store := syncManifestStore{s3: p.s3Client, kms: p.enc.kmsClient, bucket: p.bucket, prefix: p.prefix,
		parent: parentCheck{writerKeys: writerKeysOf(p.enc.kmsKeyID), seals: p.enc.encryptManifest, trustKeys: p.trustKeys,
			notes: &chainNotes}}
	if !p.guardFlagOptIns {
		store.parent.trustIn = configTrustList // #2430 review: with a config, --trust-manifest-key is refused
	}
	// chain is the version chain read from S3, newest first, for the source
	// roots it records (#1870), and listed every manifest stored under the
	// prefix, which a full version is numbered among (#1870 review round 2).
	// Both are nil unless the cycle read S3. read is the manifest object the
	// version it builds on was read from then, for that version's snapshot
	// (#1978).
	var chain, listed []*manifest.Manifest
	var read manifest.ManifestSource
	prev := resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
		// #691: the newest manifest lists only ITS OWN increment, so diffing against it
		// marks everything stored by earlier versions as New and re-uploads the dataset.
		// Resolve the chain to the effective dataset first — the same view restore and
		// verify already use, and the same lookup `cargoship sync` makes (#992).
		pred, err := resolveSyncPredecessor(ctx, store, p.sourcePath)
		chain, listed, read = pred.chain, pred.listed, pred.read
		return pred.dataset, err
	})
	if prev.err != nil {
		return nil, prev.err
	}
	// #1952: the version the last cycle couldn't confirm it stored, when it
	// recorded one, is looked for before the cycle builds on the cache.
	prev, settle, pendErr := settlePendingVersion(ctx, p, prev)
	if pendErr != nil {
		return nil, pendErr
	}
	markCachedViews(ctx, p, prev) // the #2704 review, 1 and 2
	if settle != (pendingSettle{}) {
		// #1952 review G2: a cycle that fails says what it found of that
		// version too, its warning in the heartbeat with the failure, and a
		// record that stays until a cycle stores a version with its warning
		// goes once one has.
		defer func() {
			if rres == nil && rerr != nil {
				rres = &syncRunResult{}
			}
			rres.PendingNote = settle.note
			switch {
			case rerr != nil:
				rres.PendingWarning = settle.warning
			case settle.held && rres.Result != nil && rres.Result.Success:
				if err := p.manifestCache.RemovePending(cacheKeyFor(p)); err != nil {
					rres.CacheNote = joinWarnings(rres.CacheNote, err.Error())
				}
			}
		}()
	}
	// #1757: an entry refused only for its age is listed against what is
	// stored. When everything it names is, it is refreshed and the cycle
	// chains on as before; otherwise the cycle uploads a full version, as it
	// did at every expiry, and says what that version leaves out.
	var expiry expiredCheck
	if prev.expired != nil {
		var err error
		if prev, expiry, err = revalidateExpired(ctx, p, store, prev); err != nil {
			return nil, err
		}
	}
	// #1641: as `cargoship sync` refuses (#990), a cycle doesn't write the next
	// version of an encrypted dataset with weaker encryption than the version
	// it builds on, read from S3 or from the cache, nor the full version that
	// continues it when the cache entry expired and couldn't be re-validated. A config that dropped
	// encrypt_manifest, or its KMS key, put the changed files' names in a
	// plaintext manifest, or their data under the bucket's default encryption.
	// drop_encryption says it is meant: the cycle starts a new dataset.
	var dropWarning string
	if err := refuseFleetEncryptionDowngrade(p, prev); err != nil {
		if !p.dropEncryption {
			return nil, err
		}
		dropWarning = droppedEncryptionWarning(prev)
		dropped := prev.manifest
		if dropped == nil {
			dropped = prev.identity
		}
		prev = previousManifestResolution{source: deltaSourceNone, note: prev.note, dropped: dropped}
		expiry = expiredCheck{} // a new dataset: it leaves nothing of the old one out
	} else if dropWarning, err = refuseNewDatasetDowngrade(ctx, p, prev); err != nil {
		// #3001: and a cycle that starts a new dataset, with no version to
		// judge, doesn't weaken what its prefix shows is stored there.
		return nil, err
	}
	previousManifest := prev.manifest
	datasetFetch := store.fetcherFor(previousManifest) // for NextVersion below
	syncType := prev.syncType()
	deltaSource := prev.source
	cacheNote := prev.note
	// #1506: the version read from S3 is looked at again just before this
	// cycle's version is written. #1561: so is one from the cache. The writer
	// can't read its manifests, but its role lists its own prefix, so it can
	// see whether the version is still stored; when it isn't, the cycle
	// uploads a full version in the same dataset instead of chaining to it.
	var parent *syncParent
	var emptied []string // #1861: what the entry this cycle saves records as emptied by a balance
	parentWarning := dropWarning
	var parentNote string // #2016 review: what checkCachedParent notes, for the heartbeat
	switch {
	case previousManifest != nil && deltaSource == deltaSourceS3:
		var err error
		if parent, err = snapshotReadParent(ctx, p.s3Client, p.bucket, p.prefix, previousManifest.UploadID, read); err != nil {
			return nil, err
		}
		// #1638: a version an interrupted delete left without its data is
		// refused, every cycle, until it is deleted: the cycle after that
		// builds on the version before it.
		if err := parent.checkData(previousManifest); err != nil {
			return nil, fleetDataLost(p, err)
		}
		// #2196: and one whose dataset reads other uploads' objects that are gone.
		if err := parent.checkChainData(ctx, previousManifest,
			fleetForceSync(p, "to upload every file as a full version of the dataset")); err != nil {
			return nil, err
		}
	case previousManifest != nil && deltaSource == deltaSourceCache:
		cp, err := checkCachedParent(ctx, p, previousManifest, prev.recorded, prev.rewritten)
		if err != nil {
			return nil, err
		}
		parent, parentWarning, emptied, parentNote = cp.parent, cp.warning, cp.emptied, cp.note
		if cp.gone {
			// The cached manifest is the dataset as the deleted version left
			// it: diffed against, it would leave out what only that version
			// stored. It names the dataset and the version, so the full
			// version continues it (manifest.NextFullVersion, #1454).
			prev.identity, prev.own, prev.gone = previousManifest, true, cp.cause
			previousManifest = nil
			syncType = manifest.SyncTypeFull
			deltaSource = deltaSourceNone
		}
	}
	parentNote = joinWarnings(parentNote, noteLines(chainNotes.String())) // #2363 review
	// #1934: a version an earlier cycle stored, but lost the response to its
	// manifest's write, so it recorded nothing. Under the rule of the cycle's
	// own record, below. A failure is the cycle's CostNote, as that one's is.
	var builtOnNote string
	if previousManifest != nil && !p.dryRun && p.costMgr != nil && budgetStoreExists() {
		var note strings.Builder
		recordCycleBuiltOn(ctx, &note, p, store, previousManifest.UploadID, completedCost{projectID: p.projectID,
			storageClass: p.storageClass, region: p.region, location: cost.UploadLocation(p.bucket, p.prefix)})
		// #2986 review, round 2: a manager the record's bound ended is loaded
		// again, as the agent loads it when it starts, before the gate uses it.
		mgr, err := p.budget.reload(ctx, p, &note)
		builtOnNote = noteLines(note.String())
		if err != nil {
			return nil, withNote(err, builtOnNote)
		}
		p.costMgr = mgr
	}
	// #1951 review: a failed cycle returns no result to carry the note on,
	// and the agent logs only its error, so the error carries it. #2880
	// review, round 5: whatever it holds as the cycle returns, so the gate's
	// note, and what naming and marking the cycle's budget hold said, added
	// below, reach a failure too, as one that returns a result with its
	// Errors does; they were registered only when the note was set here.
	defer func() {
		if rerr != nil {
			rerr = withNote(rerr, builtOnNote)
		}
	}()

	// #2206: the watch path was checked before the S3 round trips above.
	// #2273: the scan reads the directory root holds, not the path.
	if err := p.recheckRoot(rootBeforeScan); err != nil {
		return nil, err
	}
	// #716: the delta must see the same tree the uploader will, or excluded files are
	// reported New forever and every cycle writes an empty manifest version.
	tree, err := manifest.ScanLocalTreeAt(root, p.excludePatterns)
	if err != nil {
		return nil, fmt.Errorf("scan local files: %w", err)
	}
	if err := p.recheckRoot(rootAfterScan); err != nil {
		return nil, err
	}
	// #1239: a source whose entries were all skipped (symlinks, FIFOs) backs up
	// nothing. The cycle fails rather than reporting no changes forever.
	if err := tree.NothingToUpload(p.sourcePath); err != nil {
		return nil, fmt.Errorf("scan local files: %w", err)
	}
	localFiles := tree.Files

	// #1864: with the entries the scan skipped, so a file the previous
	// version holds that is now a link or a special file isn't recorded
	// deleted: its copy stands, as upload keeps it (#1818).
	opts := &manifest.SyncOptions{UseChecksum: p.useChecksum, TrackDeletes: p.trackDeletes, SkippedPaths: tree.SkippedPaths}
	// #1870: a version that records this cycle's root, of a chain whose older
	// versions already record another, as an `upload --incremental
	// --prev-manifest` of another directory recorded before v0.52.0 (#1713),
	// is refused by restore and by a prune that compacts the chain, and so
	// is any version built on it. otherRoot (below) looked at the version
	// alone, so the cycle extended the chain, and the heartbeat said nothing.
	// Review round 2: it is judged before the delta and its guard, and the
	// delta is of the files of this cycle's root only (splitByRoot). Those of
	// the other root aren't this cycle's to find: with track_deletes they
	// were deleted in the delta, and the incremental guard refused every
	// cycle of an unchanged source. A chain of two roots whose newest
	// version also records another root than this cycle's (otherRoot) is
	// judged so too.
	var mixed mixedRoots
	var split rootSplit
	diffed := previousManifest
	if previousManifest != nil {
		if mixed = mixedRootsOf(chain, previousManifest); mixed.any() {
			split = splitByRoot(previousManifest)
			diffed = split.own
		}
	}
	delta, err := manifest.ComputeDelta(localFiles, diffed, opts)
	if err != nil {
		return nil, fmt.Errorf("compute delta: %w", err)
	}
	// A cycle with changes uploads a full version of the dataset instead, as a
	// write-only writer does once its cached version is gone. One with no
	// changes writes nothing.
	mixedFull := mixed.any() && delta.HasChanges()
	// #1450: an unmounted share or a missing bind mount leaves the watch path
	// empty. The cycle fails, every interval until it is mounted, rather than
	// record every file deleted (or report no changes for ever).
	guard := manifest.DeletionGuard{AllowEmptySource: p.allowEmptySource, MaxDeletePercent: p.maxDeletePercent}
	if !p.guardFlagOptIns { // the guard's own opt-ins are the flags
		guard.EmptySourceOptIn = "allow_empty_source: true on this watch path in the config"
		guard.MaxDeleteOptIn = "max_delete_percent on this watch path in the config"
	}
	scan := loadWriterScan(p)
	scan.refreshed = prev.refreshed
	var guardErr error
	switch {
	case mixedFull:
		// #1870: an empty source gets here only with allow_empty_source and
		// track_deletes, and a full version of no files records nothing, so
		// the cycle would report no changes while the dataset kept every
		// file, as `cargoship sync` refuses (refuseEmptyOnMixedRoots).
		if guardErr = refuseEmptyOnMixedRoots(p.sourcePath, localFiles, previousManifest, mixed); guardErr != nil {
			break
		}
		// Checked as any full version that continues the dataset is (#1639),
		// against this writer's count of its own source, and not by the
		// incremental guard (review round 2). #1884 review round 3: with no
		// count to check against (no manifest cache, a fresh one, or a record
		// that can't be used), that checked only for an empty source, while
		// `cargoship sync` refused the same source. The cycle holds the
		// dataset, so it is checked as sync checks it too, against the
		// dataset's files of its own root: a scan never holds the other's.
		// #1923: that holds whatever the reason there is no count, so the
		// refusal for a record that can't be used doesn't name its removal,
		// which leaves this check as it is. #1928 review round 2: nor does
		// the refusal against a count, which named the record's removal: the
		// next cycle was then refused against the dataset.
		if scan.ok {
			guardErr = scan.checkFull(guard, p.sourcePath, localFiles, split.own)
			if capErr := (*manifest.DeletionCapError)(nil); errors.As(guardErr, &capErr) {
				capErr.CapOnce = "deleting the record of that count doesn't get past this refusal, since a full " +
					"version in place of a chain of two roots is checked against the dataset without one"
			}
		} else {
			// #1928 review round 3: nor does it get past this one, for which
			// there is no record to delete.
			guardErr = guard.CheckFull(p.sourcePath, localFiles, split.own)
			if capErr := (*manifest.DeletionCapError)(nil); errors.As(guardErr, &capErr) {
				capErr.CapOnce = "a full version in place of a chain of two roots, with no count of this writer's to " +
					"check it against, is checked against the dataset, so there is no record to delete"
			}
		}
		if guardErr != nil {
			guardErr = fmt.Errorf("%w. %s", guardErr, mixedChainFullReason("cycle", previousManifest, mixed))
		}
	case diffed != nil:
		guardErr = guard.Check(p.sourcePath, len(localFiles), diffed, delta)
	case prev.identity != nil:
		// #1639: a full version that continues the dataset, after the cache
		// entry expired or the cached version was deleted, leaves out what
		// the scan doesn't find. It is checked against the anchor of what
		// this writer's cycles found, not against the dataset, which keeps
		// every path it ever saw when the writer doesn't track deletes.
		// #1923: against the dataset when that record can't be used.
		guardErr = scan.checkFull(guard, p.sourcePath, localFiles, prev.identity)
	default:
		guardErr = guard.Check(p.sourcePath, len(localFiles), nil, nil)
	}
	if guardErr != nil {
		return nil, guardErr
	}
	// #1928 review round 3: with no count recorded, a scan the dataset would
	// refuse as a full version records none.
	held := previousManifest
	if mixed.any() {
		held = split.own
	}
	if held == nil {
		held = prev.identity
	}
	scan.hold(guard, p.sourcePath, localFiles, held)
	// #1803 review round 2: a version that records another root than this
	// cycle's, as one an agent before v0.52.0 recorded of "./src" while the
	// agent now backs up "/abs/src", diffs as the same files (#1782), but a
	// version built on it would record a second root, and restore and prune
	// refuse such a chain. A cycle with changes uploads a full version of the
	// dataset instead, as a write-only writer does once its cached version is
	// gone. It is guarded both as the version it replaces was, above, and as
	// that full version is (#1639). One with no changes writes nothing.
	var rootWarning string
	switch {
	case mixedFull:
		rootWarning = mixedChainWarning("cycle", p.dryRun, p.prefix, previousManifest, mixed, localFiles)
	case previousManifest != nil && delta.HasChanges() && otherRoot(previousManifest, p.sourcePath):
		// #1923: a writer with no manifest cache keeps no count, so the full
		// version was checked only for an empty source, and the guard on the
		// version it would have built on counts no deletions without
		// track_deletes. It is checked against the dataset it replaces.
		if err := scan.checkFull(guard, p.sourcePath, localFiles, previousManifest); err != nil {
			return nil, err
		}
		rootWarning = otherRootWarning(p, previousManifest, localFiles)
	}
	if rootWarning != "" {
		parentWarning = joinWarnings(parentWarning, rootWarning)
		prev.identity, prev.own, previousManifest, parent = previousManifest, deltaSource == deltaSourceCache, nil, nil
		syncType, deltaSource = manifest.SyncTypeFull, deltaSourceNone
		if delta, err = manifest.ComputeDelta(localFiles, nil, opts); err != nil {
			return nil, fmt.Errorf("compute delta: %w", err)
		}
	}
	// #1894: a full version of an empty source records nothing.
	if parentWarning, err = emptyFullVersion(p, prev, expiry, rootWarning != "", previousManifest, localFiles,
		parentWarning); err != nil {
		return nil, err
	}
	// #1952 review G3: whether S3 reports SSE-KMS on this cycle's writes.
	var kms kmsReports
	// #2111: what the check at the write can't tell, the heartbeat says.
	var atWrite strings.Builder
	if parent != nil {
		parent.warn, parent.version = &atWrite, fmt.Sprintf("the version this cycle builds on (upload %s)", parent.uploadID)
	}
	writeClient := kms.observe(parent.guard(p.s3Client))
	// #1757 round 2: only a cycle that uploads the full version says what it
	// leaves out, and a dry run says what it would. One with no changes, as
	// an emptied source's with allow_empty_source is, writes nothing.
	if delta.HasChanges() {
		parentWarning = joinWarnings(parentWarning, prev.fullWarning) // #2141
		parentWarning = joinWarnings(parentWarning, expiry.warning(p, localFiles))
		parentWarning = joinWarnings(parentWarning, newDatasetWarning(p, prev.newDataset, prev.unlisted)) // #1939
		parentWarning = joinWarnings(parentWarning, caseVariantWarning(p, prev, listed))                  // #1973
	}
	// #1952: a version the last cycle couldn't confirm it stored, not built
	// on, gets a second version of its changes. Review M5: a cycle with no
	// changes stores none yet, but the heartbeat says it too.
	parentWarning = joinWarnings(parentWarning, settle.warning)
	// #1864: the agent names no skipped entry, so the heartbeat says which
	// paths where the version this cycle builds on holds files are now links
	// or special files, whose copies stand, each once. A full version, above,
	// builds on none.
	parentWarning = joinWarnings(parentWarning, notRegularWarning(tree, delta.NotRegular))
	// #2660: and the temporary files of a stopped restore the scan left out,
	// each by name, each cycle, as sync names them.
	parentWarning = joinWarnings(parentWarning, restoreTempWarning(tree.RestoreTemps))
	// #1639 round 4: the anchor rises before the version is written, so an
	// agent that dies after writing it doesn't lose the rise.
	if !p.dryRun {
		if note := scan.raise(len(localFiles), time.Now()); note != "" && cacheNote != "" {
			cacheNote += "; " + note
		} else if note != "" {
			cacheNote = note
		}
	}

	if !delta.HasChanges() {
		// Deliberately NOT refreshing the cache entry's timestamp here. A no-change cycle
		// proves the local tree still matches the cached manifest; it proves nothing about
		// whether the objects are still in S3, which is exactly what the trust window
		// exists to bound. Letting a quiescent dataset's entry expire forces a periodic
		// re-establish, which is the intended cost: a listing of what it names, and a
		// full version only when that isn't all stored (#1757).
		res := &syncRunResult{NoChanges: true, Delta: delta, SyncType: syncType, PrevUploadID: prevUploadID(previousManifest),
			DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning, ParentNote: parentNote,
			CostNote: builtOnNote}
		if !p.dryRun {
			res.recordScan(scan, guard, p.sourcePath, len(localFiles), previousManifest == nil, len(delta.Deleted), time.Now())
		}
		return res, nil
	}
	if p.dryRun {
		return &syncRunResult{Delta: delta, SyncType: syncType, PrevUploadID: prevUploadID(previousManifest),
			DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning, ParentNote: parentNote}, nil
	}
	// #1888: a version that gives its dataset an encrypted manifest warns, as
	// one that mixes its modes does (#1854): prune refuses the dataset from
	// then on. A full version continues the dataset of prev.identity (#1454).
	encWarning := strings.TrimSpace(strings.TrimPrefix(syncEncryptionNotice(previousManifest, prev.identity,
		p.enc.encryptManifest, len(delta.GetChangedFiles()) == 0 && previousManifest != nil), modeMixWarningPrefix))

	// #1018: only deletions. Record them as a version of their own; the pipeline
	// can't, because an empty include list uploads everything.
	if len(delta.GetChangedFiles()) == 0 && previousManifest != nil {
		datasetID, versionOrdinal := manifest.NextVersion(ctx, previousManifest, datasetFetch)
		m, stamp, err := writeDeletionOnlyVersion(ctx, writeClient, deletionOnlyVersion{
			bucket: p.bucket, prefix: p.prefix, region: p.region, sourcePath: p.sourcePath, sourceLink: p.sourceLink, writerID: p.writerID,
			previousUploadID: previousManifest.UploadID, deleted: delta.Deleted,
			datasetID: datasetID, versionOrdinal: versionOrdinal, enc: p.enc,
			foldsCase: previousManifest.SourceFoldsCase, // #2297 review
		})
		if err != nil {
			if refused := refusedCycleVersion(ctx, p, "", time.Time{}, []error{err}); refused != nil {
				return nil, refused
			}
			if !errors.As(err, new(*pipeline.ManifestUnconfirmedError)) {
				return nil, err
			}
		}
		res := &syncRunResult{Delta: delta, Result: &pipeline.Result{Success: err == nil, UploadID: m.UploadID},
			SyncType: syncType, PrevUploadID: previousManifest.UploadID, DeltaSource: deltaSource, CacheNote: cacheNote,
			ParentWarning: joinWarnings(parentWarning, noteLines(atWrite.String())), ParentNote: parentNote,
			ModeWarning: encWarning, CostNote: builtOnNote}
		if err != nil {
			// #1933: its manifest may be stored (#1622), so it returns the
			// result a pipeline cycle's does then: the version failed, with
			// what the cycle says of it, its ModeWarning too (#1888), uncached.
			// The next cycle is the rerun. #1952: one that can't read its
			// manifests looks for it first.
			var u *pipeline.ManifestUnconfirmedError
			if errors.As(err, &u) {
				err = withNote(err, recordPending(p, deltaSource, m, u, &kms))
			}
			res.Result.Errors = []error{err}
			return res, err
		}
		cacheEffective(ctx, p, res, m, previousManifest, stamp, emptied, kms.reported(), listed)
		res.recordScan(scan, guard, p.sourcePath, len(localFiles), previousManifest == nil, len(delta.Deleted), time.Now())
		return res, nil
	}

	includeFiles := make([]string, 0, len(delta.GetChangedFiles()))
	for _, f := range delta.GetChangedFiles() {
		includeFiles = append(includeFiles, f.Path)
	}

	previousUploadID := prevUploadID(previousManifest)
	datasetID, versionOrdinal := manifest.NextVersion(ctx, previousManifest, datasetFetch)
	// #1454: a full re-upload after the cache expired stays in the dataset. A
	// write-only writer can't list the dataset, so the entry, the effective
	// manifest of its last version, is all it has to number this one by.
	// #1870 review round 2: a cycle that read its manifests numbers it after
	// every version of the dataset stored, as `sync --force` does (#1454), so
	// a full version in place of one of another root, or of a chain of two,
	// isn't numbered as a version of a fork already is.
	// #1890 review round 3: it records the version it replaced, so a prune
	// knows which line of the dataset it continues. Round 4: only when that
	// is known to be this writer's line: its own last version, as its
	// manifest cache names it, or, when the cycle read its versions from S3,
	// the dataset's only head among every manifest listed (as for `sync
	// --force`), since in a fork it may be another writer's tip. A cycle of a
	// chain with legacy chunks lists none, so it records none, and the full
	// version continues nothing.
	// #3053: it records the time a read counts that version from, as
	// not_before, when it is later than its own: a read counts it from
	// there only while that version is stored. A cycle that didn't list its
	// manifests takes it from its cache entry. An entry written before
	// v0.57.0 records none, so the note says it records a lower bound.
	var replaces string
	var notBefore time.Time
	if id, ord, ok := manifest.NextFullVersion(ctx, prev.identity, listed); previousManifest == nil && ok {
		datasetID, versionOrdinal = id, ord
		if prev.own || listed != nil && manifest.OnlyHead(ctx, prev.identity, listed) {
			var note string
			notBefore, note = replacedTime(ctx, prev.identity, datasetID, listed, prev.recorded)
			replaces, parentNote = prev.identity.UploadID, joinWarnings(parentNote, note)
		}
	}

	pp := ghostshipPipelineParams(p, includeFiles, syncType, previousUploadID, delta.Deleted, datasetID, versionOrdinal)
	pp.replaces, pp.notBefore = replaces, notBefore
	pp.parentMode = parentTransferMode(previousManifest) // #1798 review round 1: kept
	// #1897: the state names the writer, the cycle's project, so a `cargoship
	// resume` of an interrupted cycle gates and records under it. Only when a
	// budget store exists, as the cycle records its cost (below): an agent
	// with no budget doesn't start one, and a resume records under a project
	// its state names whether a store exists or not.
	if budgetStoreExists() {
		pp.projectID = p.projectID
	}
	// The run said what the chunk-only flags do before any cycle; a cycle on a
	// direct dataset says how its version differs (#1798 review rounds 1, 2):
	// a note that its chunk-only flags wait for a full version, or a warning
	// that --encrypt-manifest mixes the dataset (#1854).
	modeNote, modeWarning := "", encWarning
	if pp.parentMode == resume.TransferModeDirect {
		switch line, mixes := syncModeNotice(p.chunkFlags, pp.parentMode, p.enc.encryptManifest, fleetChunkFlagsWay(p, deltaSource)); {
		case mixes:
			modeWarning = strings.TrimSpace(strings.TrimPrefix(line, modeMixWarningPrefix))
		default:
			modeNote = strings.TrimSpace(strings.TrimPrefix(line, "📦 "))
		}
	}
	pc := newSyncPipelineConfig(pp)
	pc.S3Client = writeClient // #1506
	pc.MagikaConfig = magikaConfigFromViper()
	// #1766: the files a cycle may leave out are a share of the source's,
	// not of its changes', so a busy share with a small delta stays amber.
	pc.SourceFiles = int64(len(localFiles))

	// #2880: the gate's reservation of what it lets through, if it made one.
	var budgetHold *cost.BudgetHold
	// #629: pre-write cap gate — refuse a cycle that would exceed this writer's
	// configured volume quota / cost budget, before any bytes move. #1294: the
	// changed files are one object each when the pipeline stores them directly.
	// #2171: --ignore-budget skips it, and still records the cycle below.
	if p.costMgr != nil && !p.ignoreBudget {
		var deltaBytes int64
		for _, f := range delta.GetChangedFiles() {
			deltaBytes += f.Size
		}
		load := budgetLoad{sizeGB: float64(deltaBytes) / (1024 * 1024 * 1024),
			objects: gateObjects(ctx, pc, p.sourcePath, len(includeFiles))}
		load.small = smallFiles(load.objects, delta.GetChangedFiles())                      // #2198
		load.members = gateMembers(load.objects, pc, p.sourcePath, delta.GetChangedFiles()) // #1970
		load.series = cycleSeries(p)                                                        // #2880 review
		load.location = cost.UploadLocation(p.bucket, p.prefix)                             // #3018
		// #1987 review: a load the gate couldn't price is the cycle's
		// CostNote, for the agent to log, or its refusal's.
		var gateNote strings.Builder
		// #2987: its read of the store bounded, and ended by the agent's
		// signal (agentBudget.gateContext).
		hold, gateErr := enforceBudgetCaps(p.budget.gateContext(ctx), &gateNote, p.costMgr, p.projectID,
			cargoconfig.StorageClass(p.storageClass), p.region, load)
		if gateErr != nil {
			// #2483 review, nit 3: a refused full version says why the
			// cycle needed one, as the heartbeat of a stored one does.
			return nil, withNote(gateErr, joinWarnings(noteText(gateNote.String()), prev.fullCause()))
		}
		builtOnNote = joinWarnings(builtOnNote, noteText(gateNote.String()))
		// #2880: ended as the cycle returns: released after its record, or
		// left for a resume (endBudgetHold). What that says is its failure's,
		// or, for a cycle that succeeded, its CostNote. #2880 review, round
		// 5: a failure, with a result or without, is all the agent logs of
		// a failed cycle (recordCycleFailure), so it went unseen in the
		// CostNote of a cycle whose pipeline returned its failure in Errors.
		budgetHold, p.hold = hold, hold
		// #2991: a signal to the agent bounds the hold's end, as a command's
		// does; ctx, the agent's, outlives the cycle, so the cycle undoes it.
		unbound := boundBudgetHolds(ctx, hold)
		defer func() {
			defer unbound()
			var note strings.Builder
			endBudgetHold(&note, hold)
			switch n := noteText(note.String()); {
			case n == "":
			case rerr != nil:
				rerr = withNote(rerr, n)
			case rres != nil:
				rres.CostNote = joinWarnings(rres.CostNote, n)
			}
		}()
	}

	// #2206: the pipeline scans sourcePath again. #2273: through root.
	if err := p.recheckRoot(rootBeforeUpload); err != nil {
		return nil, err
	}
	pc.SourceRoot = root
	pipe, err := pipeline.NewPipeline(pc)
	if err != nil {
		return nil, fmt.Errorf("create pipeline: %w", err)
	}
	// #3155 review, round 3: the lock of the cycle's upload's runs (#3137)
	// is held past a refused version's handling (refusedCycleVersion), and
	// released as the cycle returns, so an agent's later cycles hold none of
	// it.
	defer func() { _ = pipe.Close() }()
	// #1773: as `cargoship sync` saves it, so a `cargoship resume` of an
	// interrupted cycle compares the version it builds on with how the cycle
	// found it. #1848: a snapshot that couldn't be saved matters only to that
	// resume, so it is named with the failure of a cycle that left a state to
	// resume from, which the heartbeat's last_error carries. A cycle that
	// completed leaves none, so the agent only logs it (#1906). One that
	// couldn't be removed is named either way.
	var snapNote strings.Builder
	dropSnapshot := saveParentSnapshot(&snapNote, pc.UploadID, parent, resume.CycleGhostship)
	saveNote := noteText(snapNote.String())
	snapNote.Reset()
	// #2880 review: the reservation names the upload, so a resume replaces
	// it; once the run stored data, it stays until the cycle's record
	// counts it. The writer's later cycles of this watch path keep it
	// counted (round 3): what it stored stays in S3, an upload of its own.
	builtOnNote = joinWarnings(builtOnNote, noteOf(func(w io.Writer) { nameBudgetHold(w, budgetHold, pc.UploadID) }))
	result, runErr := pipe.Run(ctx, p.sourcePath)
	builtOnNote = joinWarnings(builtOnNote, noteOf(func(w io.Writer) { // #2880 review: by what the run stored
		ranBudgetHold(w, budgetHold, result, cost.UploadLocation(p.bucket, p.prefix))
	}))
	// #1965 review I1: a cycle that completed left nothing to resume, even
	// when it could neither delete its state nor mark it completed (#1438),
	// as when Windows AV holds the file, or it is immutable.
	resumable := (runErr != nil || !result.Success) && resumableState(pc.UploadID)
	dropSnapshot()
	snapshotNote := noteText(snapNote.String())
	if resumable {
		snapshotNote = joinWarnings(saveNote, snapshotNote)
	}
	var res *syncRunResult
	if runErr == nil {
		res = &syncRunResult{Delta: delta, Result: result, SyncType: syncType, PrevUploadID: previousUploadID,
			DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning, ParentNote: parentNote,
			ModeNote: modeNote, ModeWarning: modeWarning, CostNote: builtOnNote}
		// #1854: a failed cycle records no version, so it mixes nothing,
		// unless its manifest may be stored (#1622). The next cycle may then
		// build on that chunked version and say nothing, so the warning
		// stands, and the agent logs it with the failure.
		if !result.Success && pendingManifest(result) == nil {
			res.ModeWarning = ""
		}
	}
	// #1906: every failure returns here, so none drops the note.
	if err := cycleFailure(ctx, p, result, runErr); err != nil {
		// #1952: a cycle that can't read its manifests looks for one that may
		// be stored first. #3182: one a signal stopped the write of, too.
		if u := pendingManifest(result); u != nil {
			err = withNote(err, mayLandNotes(p, deltaSource, pipe.GetManifest(), u, &kms, result.UploadID))
		}
		if !resumable && saveNote != "" {
			// #1965 review N2: nothing resumes this cycle either, and the
			// note went nowhere, so a state directory that stays broken,
			// which makes every interrupted cycle upload again what it
			// stored, showed nowhere. The agent logs it at warn.
			if res == nil {
				res = &syncRunResult{}
			}
			res.SnapshotNote = unsavedSnapshot(saveNote) + "; the cycle failed, and left no local resume state either"
		}
		return res, withNote(err, snapshotNote)
	}
	res.ParentWarning = joinWarnings(joinWarnings(res.ParentWarning, snapshotNote), noteLines(atWrite.String()))
	if !resumable && saveNote != "" {
		res.SnapshotNote = unsavedSnapshot(saveNote) + "; the cycle completed, so it left nothing to resume"
	}

	// #991: record what this cycle stored against the writer, so its quota
	// fills. The gate above used to be the only budget call, so a per-writer
	// quota never filled. Only into an existing budget store: an agent with no
	// budget doesn't start writing one. Its accrual entry records where the
	// cycle is stored (#1472).
	if p.costMgr != nil && budgetStoreExists() {
		// #2198: with its objects under 128 KB, where the run knows each
		// one's size. #3011: from when the cycle began storing.
		usage := []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(p.storageClass), SizeBytes: result.TotalBytes,
			StoredBytes: result.StoredBytes(), Objects: result.StoredObjects(), Small: result.SmallObjects(),
			Location: cost.UploadLocation(p.bucket, p.prefix), StoredFrom: storedFrom(p.hold, result.Started)}}
		if err := recordCycleCost(ctx, p, result.UploadID, usage); err != nil { // #2956: bounded
			res.CostNote = joinWarnings(res.CostNote, err.Error())
			// #2880 review, round 3: a completed cycle no record counts.
			var note strings.Builder
			unrecordedBudgetHold(&note, p.hold, cost.UploadLocation(p.bucket, p.prefix))
			res.CostNote = joinWarnings(res.CostNote, noteText(note.String()))
			if p.hold == nil {
				// #2956: what the cycle's left reservation's note says
				// when it has one (endBudgetHold), the log says here.
				res.CostNote = joinWarnings(res.CostNote, fmt.Sprintf("no budget reservation counts upload %s either: %s", // #3013
					result.UploadID, cost.AdoptText(p.projectID, cost.UploadLocation(p.bucket, p.prefix), result.UploadID, "")))
			}
		} else {
			p.hold.Recorded() // #2880 review: the reservation may go
		}
	}

	// Record what this cycle stored so the next one has a previous manifest even without
	// read access. Best-effort: a cache failure costs a future full re-upload, so it must
	// not fail a cycle whose bytes are already safely in S3.
	if p.manifestCache != nil {
		if m := pipe.GetManifest(); m != nil {
			cacheEffective(ctx, p, res, m, previousManifest, result.ManifestStamp, emptied, kms.reported(), listed)
		} else {
			res.CacheNote = "pipeline reported success but exposed no manifest to cache"
		}
	}
	res.recordScan(scan, guard, p.sourcePath, len(localFiles), previousManifest == nil, len(delta.Deleted), time.Now())
	return res, nil
}

// recordCycleCost records usage, what upload id of p's cycle stored,
// against p's writer and the global ceiling with p.costMgr, as
// recordCompletedCost records a sync's (#2956). It is bounded by
// costRecordBound from when it starts, the agent's budget store with it
// (agentBudget.record), signal or none; its live prices are asked under
// ctx, the cycle's, which the agent's signal cancels, and its budget alerts
// are sent under a context the signal doesn't end (costRecordContexts). The
// record ran on the cycle's context, and saved under the command's, which
// nothing times out, so a store that took its save and never answered held
// the agent past the signal, and its alerts went under the context the
// signal cancels. It returns the record's error, which says when the bound
// ended it. A record that failed once its bound ended it bounds the final
// writes of p's hold, its unrecorded mark and its leave, by its own end
// (#3028), as completedCost.outOfTime does an upload's: they share
// costEndBound from it, where a store that stopped answering held each for
// its own 30 s.
func recordCycleCost(ctx context.Context, p syncRunParams, id string, usage []cost.ClassUsage) error {
	store, price, done := costRecordContexts(ctx)
	defer done()
	end := p.budget.record()
	err := p.costMgr.RecordCompletedUploadPriced(store, price, id, usage, p.region, id, p.projectID, nil)
	expired := end()
	if err != nil && (expired || store.Err() != nil) {
		endBudgetHoldBy(p.hold, time.Now())
	}
	if expired && err != nil {
		err = fmt.Errorf("%w (the budget store didn't answer within %v, the bound of a cycle's cost record)", err, costRecordBound)
	}
	return err
}

// recordCycleBuiltOn is recordBuiltOn for p's cycle, of version id, whose
// manifest store reads (#1934). Its calls of the budget store, the ledger's
// read again and the record, are each bounded as a cycle's record is
// (agentBudget.record, #2956), and the read of the version's manifest isn't
// (#2986 review, round 2, 1): it is the dataset's, not the budget store's.
// One bound for all three ended the context the agent's manager was loaded
// under when a large manifest was slow to read, the store answering, which
// failed the record and refused the cycle, and each cycle after it, as each
// read the manifest again to record the version.
func recordCycleBuiltOn(ctx context.Context, warn io.Writer, p syncRunParams, store syncManifestStore, id string,
	c completedCost) {
	end := p.budget.record() // the ledger's read again
	defer func() { end() }()
	recordFoundCompleted(ctx, warn, p.costMgr, id, func() (*manifest.Manifest, error) {
		end()
		m, _, err := store.readVersion(ctx, id, false)
		end = p.budget.record() // the record
		return m, err
	}, c)
}

// writerScan is a writer's LastScan record as a cycle found it (#1639
// review): how many files its cycles found, and the anchor the full version
// it uploads when its expired manifest cache entry can't be re-validated, or
// when the version it cached was deleted, is checked against.
type writerScan struct {
	store *manifestcache.Store // nil without a manifest cache, so no record
	key   manifestcache.Key
	last  manifestcache.LastScan
	ok    bool   // last is recorded
	note  string // the record is there but can't be used
	// unusable is set when the record is there but can't be used (#1923).
	unusable bool
	// reset is set when there is no record, but one was written here
	// (manifestcache.Store.LastScanWritten): an operator removed it, the
	// way past a refusal for files that are really gone (#1928 review
	// round 2).
	reset bool
	// refreshed is set when the cycle refreshed an expired manifest cache
	// entry (#1757): it vouches for the dataset as a full version does.
	refreshed bool
	// held is set when the cycle records no count (hold, #1928 review round
	// 3): the dataset's refusal of the scan as a full version.
	held *manifest.DeletionCapError
	// scanned is how many files the held cycle's scan found.
	scanned int
}

// loadWriterScan reads p's LastScan record. One that can't be used is no
// count, with a note for the heartbeat, never a count of 0; a full version
// is checked against the dataset while it is there (#1923). One the format
// floor refuses doesn't get here: the cycle refused it first
// (refusedCacheRecords, #3166), and UpdateLastScan never writes over one.
func loadWriterScan(p syncRunParams) writerScan {
	if p.manifestCache == nil {
		return writerScan{}
	}
	ws := writerScan{store: p.manifestCache, key: cacheKeyFor(p)}
	last, ok, err := p.manifestCache.LoadLastScan(ws.key)
	if err != nil {
		ws.note = fmt.Sprintf("the record of how many files this writer's cycles found can't be used, so a full "+
			"version is checked against the dataset, not against a count, until a cycle that goes ahead, with a scan "+
			"the dataset would take as a full version, records a new one: %v", err)
		ws.unusable = true
		return ws
	}
	ws.last, ws.ok = last, ok
	ws.reset = !ok && p.manifestCache.LastScanWritten(ws.key)
	return ws
}

// checkFull guards local, the scan of root, as a full version that takes the
// place of dataset, the dataset as of its newest version, and continues it
// (#1639): against the record's anchor, not against dataset, which keeps
// every path a writer that doesn't track deletes ever saw.
//
// #1923: a full version with no count to check against was checked only for
// an empty source, so a source that lost most of its files got a full
// version of what was left. Without a manifest cache, no count is ever kept,
// and a record that can't be used wasn't the operator's choice: those are
// checked against dataset, as `cargoship sync --force` checks a full
// version, and the refusal for an unusable record names its removal.
//
// #1928 review round 2: with a manifest cache and no record, the operator
// removed it, the way past a real loss a refusal against the count names,
// which is checked for an empty source only. Or no record was ever written
// here: on the first cycle of any kind after an upgrade from a release
// before v0.52.0, after the cache volume was recreated, or for a watch path
// whose spelling, and so its cache key, changed (#1717). That was taken for
// a reset too, and #1923's repro went through on a cache. The record's lock
// file tells them apart (manifestcache.Store.LastScanWritten): a record
// never written here is checked against dataset, as with no manifest cache.
// Its refusal says to raise the cap for one cycle, since there is no record
// to delete.
func (ws writerScan) checkFull(g manifest.DeletionGuard, root string, local []manifest.FileInfo,
	dataset *manifest.Manifest) error {
	var capErr *manifest.DeletionCapError
	switch {
	case ws.ok:
		return g.CheckScan(root, len(local), ws.last.Anchor, ws.last.AnchorAt, ws.store.LastScanPath(ws.key))
	case ws.unusable:
		// #1928 review round 4 (N3): deleting the record is a reset only
		// where a record was marked written. Otherwise the writer then reads
		// as never recorded, and the next cycle is refused again.
		err := g.CheckFull(root, local, dataset)
		if errors.As(err, &capErr) {
			if ws.store.LastScanWritten(ws.key) {
				capErr.UnusableRecord = ws.store.LastScanPath(ws.key)
			} else {
				capErr.CapOnce = unusableUnmarked
			}
		}
		return err
	case ws.reset:
		return g.Check(root, len(local), nil, nil)
	}
	err := g.CheckFull(root, local, dataset)
	if errors.As(err, &capErr) {
		capErr.CapOnce = noCountRecorded
		if ws.store == nil {
			capErr.CapOnce = "a writer with no manifest cache records no count of the files its cycles found, so there " +
				"is no record to delete"
		}
	}
	return err
}

// hold keeps the cycle from recording a count (#1928 review round 3) when
// none is recorded here, or the one there can't be used, and its scan of
// root, as a full version in place of dataset, the dataset the cycle holds,
// would be refused. Every cycle that went ahead recorded its count, a cycle
// with no changes included, and without track_deletes a partly mounted
// source whose remaining files are unchanged is one: its small count was
// recorded, and the next full version was checked against that, not the
// dataset, and went through. A writer with no manifest cache keeps no count,
// so it was refused, and a cache made the check weaker. The writer stays
// with no count, and its first full version is checked against the dataset.
// A record the operator removed, a reset, records what the cycle finds.
func (ws *writerScan) hold(g manifest.DeletionGuard, root string, local []manifest.FileInfo, dataset *manifest.Manifest) {
	if ws.store == nil || ws.ok || ws.reset || dataset == nil || len(local) == 0 {
		return
	}
	var capErr *manifest.DeletionCapError
	if errors.As(g.CheckFull(root, local, dataset), &capErr) {
		ws.held, ws.scanned = capErr, len(local)
	}
}

// heldCountWarning is the heartbeat warning of a cycle that recorded no count
// (writerScan.hold, #1928 review round 3), so that a missing mount shows
// before a full version is needed. It repeats each cycle until the files are
// back.
func (ws writerScan) heldCountWarning() string {
	e := ws.held
	found := fmt.Sprintf("%d files", ws.scanned)
	if ws.scanned == 1 {
		found = "1 file"
	}
	// #1928 review round 4 (N3): as the note beside it says, with a record
	// that can't be used.
	none := "This writer has recorded no count of the files its cycles found here, so none is recorded from this scan"
	if ws.unusable {
		none = "This writer's record of how many files its cycles found here can't be used, and this scan's count " +
			"doesn't replace it"
	}
	return fmt.Sprintf("the scan of %s found %s, and %d of the %d files of the dataset as of upload %s aren't among "+
		"them (%d%%, over the %d%% cap). %s: the next full version is checked against the dataset, and refused until "+
		"the files are back. Check that %s is fully mounted (in a container, that every bind mount's source exists), "+
		"whether new exclude_patterns leave the files out, and, without track_deletes, whether the dataset still "+
		"holds files deleted from the source long ago. If they are really gone, raise the cap with %s for one cycle, "+
		"and put it back once the full version is written",
		e.Root, found, e.Deleted, e.PreviousFiles, e.PreviousUploadID, e.Percent(), e.MaxPercent, none, e.Root, e.OptIn)
}

// noCountRecorded is why a refusal against the dataset of a writer with a
// manifest cache, but no record of its count, names no record to delete
// (#1928 review round 2).
const noCountRecorded = "this writer has recorded no count of the files its cycles found here, as on the first " +
	"cycle after an upgrade from a release before v0.52.0, after the cache volume was recreated, or once the watch " +
	"path's spelling changed, so there is no record to delete"

// unusableUnmarked is why a refusal against the dataset of a writer whose
// record of its count can't be used, and was never marked written, doesn't
// name the record's removal (#1928 review round 4, N3): with it deleted, the
// writer reads as never recorded, and is checked against the dataset again.
const unusableUnmarked = "this writer's record of how many files its cycles found here can't be used, and no record " +
	"was marked written here, so deleting it leaves no count to check against either"

// raise records, before the cycle writes its version, that its scan of root
// found scanned files, when that is more than the record's anchor (#1639
// round 4). The record otherwise moves only once the version is written, so
// an agent that died in between lost the rise, and once the source lost
// what it gained, the full version at expiry dropped it. Raising the anchor
// early can only refuse a full version, never let one through. An empty
// scan never moves the record, nor does a cycle that records no count
// (hold). It returns a cache note when the record can't be written.
func (ws writerScan) raise(scanned int, now time.Time) string {
	if ws.store == nil || scanned == 0 || ws.held != nil {
		return ""
	}
	err := ws.store.UpdateLastScan(ws.key, func(cur manifestcache.LastScan, ok bool) (manifestcache.LastScan, bool) {
		switch {
		case !ok:
			return manifestcache.LastScan{Files: scanned, At: now, Anchor: scanned, AnchorAt: now}, true
		case scanned > cur.Anchor:
			cur.Anchor, cur.AnchorAt = scanned, now
			return cur, true
		}
		return cur, false
	})
	if err != nil {
		return lastScanNote("record the count of files this cycle found before writing its version", err)
	}
	return ""
}

// lastScanNote is the cache note for err, UpdateLastScan's error when a cycle
// records its count: what failed, or, when the count was saved and only its
// mark wasn't written, that (#1928 review round 4).
func lastScanNote(what string, err error) string {
	if errors.Is(err, manifestcache.ErrLastScanNotMarked) {
		return "the count of files this cycle found is saved, but not marked written, so a removal of the record " +
			"would read as one never written here: " + err.Error()
	}
	return what + ": " + err.Error()
}

// cycleRoot returns the handle a cycle of p reads its watch path through,
// and what closes it at the cycle's end: p.root, which its caller closes, or
// one opened on p.sourcePath here. A cycle with a check of its watch path
// and no handle is refused (#2273 review).
func cycleRoot(p syncRunParams) (*sourcefs.Root, func(), error) {
	if p.root != nil {
		return p.root, func() {}, nil
	}
	if p.rootCheck != nil {
		return nil, nil, fmt.Errorf("refusing to run the cycle of %s: it checks the directory against the one its "+
			"check of the watch path found, but holds none open to read it through (#2273)", p.sourcePath)
	}
	root := sourcefs.Open(p.sourcePath)
	return root, func() { _ = root.Close() }, nil
}

// noteCacheReplaced joins into the ParentWarning of *res, a cycle of *p's
// result, each record of the watch path's manifest cache that a sound
// replacement wrote over, or removed, in the cycle: this release's own
// older form of the record, or a damaged one (#3170 review, round 4, rule
// C). Each is said once, in the cycle's heartbeat, whether the cycle failed
// or not. runOneSync defers it.
func noteCacheReplaced(p *syncRunParams, res **syncRunResult) {
	if p.manifestCache == nil {
		return
	}
	notes := p.manifestCache.TakeReplaced(cacheKeyFor(*p))
	if len(notes) == 0 {
		return
	}
	if *res == nil {
		*res = &syncRunResult{}
	}
	(*res).ParentWarning = joinWarnings((*res).ParentWarning, strings.Join(notes, "; "))
}

// clearRewrites clears the record of the versions k's writer found
// rewritten, after a full version (#1758 round 4). sound is that the store
// confirmed the full version: then ClearRewrites removes this release's own
// older form of the record, and a damaged one, too, and notes it (#3170
// review, round 4, rule C); otherwise SaveRewrites of none keeps them.
func clearRewrites(c *manifestcache.Store, k manifestcache.Key, sound bool) error {
	if sound {
		return c.ClearRewrites(k)
	}
	return c.SaveRewrites(k, nil)
}

// recordScan records scanned, the count of a cycle of root that went ahead at
// now, in the writer's LastScan (#1639 review). full is a full version: one
// with no previous manifest. deleted is how many deletions the version
// records, which the guard accepted.
//
// The record is anchored. A full version, or a cycle with no usable record,
// sets the anchor, the count the next full version is checked against, to
// the count it found. So does a cycle that refreshed an expired manifest
// cache entry (#1757), which vouches for the dataset in place of that full
// version, when its count is within the cap of the anchor: one further below
// it, as a half-mounted share's, would let the full version a later cycle
// needs drop what the anchor guards. Any other cycle raises the anchor to a
// count above it, lowers it by the deletions it records (round 4: those files are out of the
// dataset, so a full version without them leaves nothing out), and moves the
// record only when its count is within the cap of the anchor. A bigger drop
// from the anchor, such as a half-mounted share that a cycle recording no
// deletions doesn't refuse, keeps the record. A cycle that diffs against the
// manifest cache then warns, on every cycle until the files are back,
// however small each step to the drop was; a writer that reads its
// manifests never uploads the full version the anchor guards, so it doesn't
// (round 4). An empty scan, which goes ahead only with allow_empty_source,
// never moves the record.
//
// The record is written from the record on disk, under its lock, not from
// the one the cycle loaded, so a rise another cycle recorded since, as a
// second agent sharing the cache dir would, is kept (round 4). A record that
// can't be saved is a cache note: the next full version is checked against
// the one before it.
func (res *syncRunResult) recordScan(ws writerScan, g manifest.DeletionGuard, root string, scanned int, full bool,
	deleted int, now time.Time) {
	if ws.store == nil {
		return
	}
	res.ScanWarning = ws.note
	if scanned == 0 {
		return
	}
	if ws.held != nil { // #1928 review round 3: no count, and no lock either
		res.ScanWarning = joinWarnings(ws.note, ws.heldCountWarning())
		return
	}
	raised := scanned // what the anchor was when this cycle raised it
	if ws.ok && ws.last.Anchor > raised {
		raised = ws.last.Anchor
	}
	var drop *manifest.DeletionCapError
	err := ws.store.UpdateLastScan(ws.key, func(cur manifestcache.LastScan, ok bool) (manifestcache.LastScan, bool) {
		if !ok {
			return manifestcache.LastScan{Files: scanned, At: now, Anchor: scanned, AnchorAt: now}, true
		}
		next := cur
		switch {
		case cur.Anchor > raised:
			// Another cycle raised it since this one loaded it: it stands.
		case full:
			next.Anchor, next.AnchorAt = scanned, now
		case ws.refreshed && g.WithinCap(scanned, cur.Anchor):
			next.Anchor, next.AnchorAt = scanned, now
		default:
			next.Anchor -= min(deleted, next.Anchor)
			if scanned >= next.Anchor {
				next.Anchor, next.AnchorAt = scanned, now
			}
		}
		if g.WithinCap(scanned, next.Anchor) {
			next.Files, next.At = scanned, now
		} else {
			drop = g.ScanDrop(root, scanned, next.Anchor, next.AnchorAt, ws.store.LastScanPath(ws.key))
			next.Files = min(next.Files, next.Anchor)
		}
		return next, next != cur
	})
	if drop != nil && res.DeltaSource == deltaSourceCache {
		res.ScanWarning = scanDropWarning(drop)
	}
	if err != nil {
		note := lastScanNote("save the count of files this cycle found", err)
		if res.CacheNote != "" {
			note = res.CacheNote + "; " + note
		}
		res.CacheNote = note
	}
}

// scanDropWarning is the heartbeat warning for e, a cycle's scan more than
// the cap below the anchor of the writer's record (#1639 review).
func scanDropWarning(e *manifest.DeletionCapError) string {
	scanned := e.PreviousFiles - e.Deleted
	found := fmt.Sprintf("%d files", scanned)
	if scanned == 1 {
		found = "1 file"
	}
	return fmt.Sprintf("the scan of %s found %s, %d fewer than the %d this writer's cycles found at %s (%d%%, over the "+
		"%d%% cap). The full version this writer uploads when its expired manifest cache entry can't be re-validated, "+
		"or when the version it cached is deleted, is checked against %d, so it is refused until the files are back, and this warning repeats "+
		"each cycle until then. Check that %s is fully mounted (in a container, that every bind mount's source exists), "+
		"and whether new exclude_patterns leave the files out. If they are really gone, %s. Or raise the cap with %s",
		e.Root, found, e.Deleted, e.PreviousFiles, e.LastScanAt.UTC().Format(time.RFC3339), e.Percent(),
		e.MaxPercent, e.PreviousFiles, e.Root, e.LastScanReset(), e.OptIn)
}

// cacheEffective saves the dataset as of version m to the manifest cache, when
// one is configured, and notes a failure on res.
//
// #691: cache the EFFECTIVE dataset, not this cycle's increment. Merging the new
// manifest over the previous effective one is the same newest-wins operation
// MergeChain performs, done here with what is already in memory so a write-only
// agent never needs a read it does not have. #2728 review round 6: as a view a
// later merge builds on (MergeView), which holds the entries with no S3Key the
// rule for a rename only in case counts.
//
// stamp is m's manifest object as S3 reported it when this cycle stored it,
// which the entry records so that the next expiry can see in a listing that
// it was replaced (#1830); nil when the write didn't say.
//
// #1861: the entry of a version built on another records the time S3 lists
// stamp's object at, its manifest's (manifestListed), which the next cycle
// takes a balance chunk stored at or after for a balance since the entry
// (emptiedByBalance). It costs a listing of the one key. A full version reads
// no other version's root, so it needs none. emptied are the versions the
// cycle judged emptied by a balance, or that the entry before recorded so
// (cachedParentCheck.emptied); the entry records those the dataset as of m
// still reads files from.
//
// #3053: listed, every manifest the cycle listed, when it listed them, gives
// the time a read counts m from, which the entry records (Entry.EffectiveAt):
// an entry before it may record none (the #3089 review, round 1). A listing
// the cycle has is complete: it read every manifest it listed, or it would
// have none (findSyncVersions), so the time it counts is the time a read
// counts, earlier than the entry before's when that is stale (round 4).
func cacheEffective(ctx context.Context, p syncRunParams, res *syncRunResult, m, previous *manifest.Manifest,
	stamp *manifest.ObjectStamp, emptied []string, kms bool, listed []*manifest.Manifest) {
	if p.manifestCache == nil {
		return
	}
	effective := m
	if previous != nil {
		effective = manifest.MergeView([]*manifest.Manifest{m, previous}) // #2728 review round 6
	}
	opts := []manifestcache.SaveOption{manifestcache.WithKMS(kms)} // #1952 review G3
	if listed != nil {
		// complete: the #3089 review, round 5. A read by date counts over
		// the versions ListAllManifests* lists (selectAsOf takes only
		// members, through EffectiveTimes: readCountedTime), as this listing does
		// (findSyncVersions), and it fails on any listed version it can't
		// read. A version held rooted, behind a full version, isn't listed
		// (no lister walks rootedUploadsPrefix), so a read doesn't count it
		// either, save through the not_before of the listed full version
		// that replaced it, which EffectiveTimes counts here too. A chain the
		// cycle reads that holds one has no listing (#2141, the legacy path).
		// Round 7: over the members of m's dataset, as a read of it counts.
		all := append(slices.Clone(listed), m)
		opts = append(opts, manifestcache.WithEffectiveAt(readCountedTime(ctx, all, m.UploadID,
			readDatasetOf(ctx, m, inMemoryFetch(all))), true))
	}
	if stamp != nil {
		opts = append(opts, manifestcache.WithStamp(*stamp))
		if previous != nil {
			opts = append(opts, manifestcache.WithListed(manifestListed(ctx, p.s3Client, p.bucket, stamp.Key)))
		}
	}
	if len(emptied) > 0 {
		reads := readUploads(effective, p.prefix)
		opts = append(opts, manifestcache.WithEmptied(slices.DeleteFunc(slices.Clone(emptied),
			func(id string) bool { return !reads[id] })))
	}
	if sErr := p.manifestCache.Save(cacheKeyFor(p), effective, versionpkg.Version, opts...); sErr != nil {
		res.CacheNote = joinWarnings(res.CacheNote, sErr.Error()) // #1939: after the cycle's own notes, not over them
		// #3170 review, round 3, item 4: an entry kept as it is, one a
		// later release wrote or one that can't be read, is the
		// heartbeat's, with its file and the way on: while it is there, a
		// write-only writer uploads a full version every cycle.
		if errors.Is(sErr, keep.ErrKept) {
			res.ParentWarning = joinWarnings(res.ParentWarning, sErr.Error())
		}
	}
	// #1758 round 4: a full version builds on no earlier one, so the
	// versions this writer found rewritten are out of its chain. A record
	// left behind would fail a later cycle on a version it no longer needs.
	// #1758 round 5: one that can't be cleared, as a directory at its path
	// can't, is the heartbeat's to say, not the log's alone: when it can't be
	// read either, every cycle uploads a full version until it is removed.
	// #3170 review, round 4, rule C: a full version S3's stamp confirms
	// stored holds the record's place, so this release's own older form of
	// it, and a damaged one, is removed too (ClearRewrites), and noted.
	if previous == nil {
		k := cacheKeyFor(p)
		if err := clearRewrites(p.manifestCache, k, stamp != nil); err != nil {
			res.ParentWarning = joinWarnings(res.ParentWarning, rewritesNotCleared(p.manifestCache.RewritesPath(k),
				"this full version", err))
		}
	}
}

// rewritesNotCleared is the warning of the record of the versions a writer
// found rewritten, at path, that SaveRewrites couldn't clear, with err,
// after a full version, after (#1758 round 5). #3170 review, round 3: one a
// read refuses is kept, and err names it with the way on, which the
// warning doesn't give again.
func rewritesNotCleared(path, after string, err error) string {
	if errors.Is(err, keep.ErrKept) {
		return fmt.Sprintf("the record of the versions this writer found rewritten couldn't be cleared after %s: %v",
			after, err)
	}
	return fmt.Sprintf("the record of the versions this writer found rewritten, %s, couldn't be cleared after %s (%v). "+
		"Remove it: while it is there and can't be read, each cycle uploads every file again as a full version", path,
		after, err)
}

// cachedParentCheck is what a cycle found about the version its manifest
// cache entry describes, the one it builds on (#1561).
type cachedParentCheck struct {
	// parent is its stored state, checked again before the new version's
	// manifest is written (syncParent.guard). nil when it is gone or couldn't
	// be listed.
	parent *syncParent
	// gone is set when it is no longer stored: a delete removed it, or
	// removed its data and was interrupted before its manifest (#1638).
	gone bool
	// cause is why, when gone is set, as a clause: what warning says of it
	// before it says the cycle uploads a full version (#1929 review).
	cause string
	// warning is for the heartbeat when it is gone, couldn't be listed, or
	// was rewritten since it was cached (#1751).
	warning string
	// note is for the heartbeat's note: what the cycle couldn't check that
	// needs no action now (checkEntryChain).
	note string
	// rewritten is set when parent was rewritten since it was cached, and
	// is built on as stored (lostCachedParent).
	rewritten bool
	// emptied are the versions the dataset as cached reads files from that
	// hold nothing under their roots, which this cycle or one before took
	// for emptied by a balance, not deleted (#1861, emptiedByBalance), for
	// the entry the cycle saves.
	emptied []string
}

// checkCachedParent lists the upload cached, the manifest cache's entry for
// this source, names: the version a write-only writer builds on (#1561). The
// writer can't read its manifests, so it doesn't see a `cargoship delete` of
// that version, and its next cycle diffed against the cache and chained to
// it, a version that doesn't restore. Its role lists its own prefix, so the
// cycle looks. A listing S3 denies (a role without s3:ListBucket on the
// prefix) leaves the cycle on the cache, as before, with a warning; any other
// failure to list fails the cycle, as a failure to read S3 does.
//
// #1629: a version still listed must also still be stored as this writer
// wrote it (manifest.CheckWrittenManifest): a plaintext manifest in place of
// the encrypted one it wrote, or one not under a KMS key beside KMS data, is
// refused, as a restore refuses it.
//
// found are the versions the cycle found rewritten when it re-validated its
// expired entry (#1757 round 2, rewrittenOrLost), for checkRewrites to
// record; nil otherwise. rec is what the entry records besides cached: its
// S3 time and the versions it judged emptied by a balance are #1861's
// (emptiedByBalance).
func checkCachedParent(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	found []*syncParent) (cachedParentCheck, error) {
	// #2139 review of 7f3f385a, L2: an entry is the writer's merged dataset,
	// which records the writer's own prefix, so it is never held rooted. One
	// that were, with objects under the rooted root, gets a full version, as
	// before #2132: the check of its data below (#1638) found them missing
	// under the prefix. #2141, option (c): so does one whose rooted root the
	// role can't list, which was refused, as a version built on it might not
	// restore either.
	if err := refuseRootedChain(ctx, p.s3Client, p.bucket, p.prefix, []*manifest.Manifest{cached}, cached,
		syncBuildsOn); err != nil {
		rooted := (*rootedChainError)(nil)
		if !errors.As(err, &rooted) {
			return cachedParentCheck{}, err
		}
		if !rooted.storesFull() { // #2483 review, I2: refused, for the next cycle to list it again
			return cachedParentCheck{}, rootedCycleError(p, err, "wait for the next cycle, which lists it again, or "+
				removeCacheEntry(p))
		}
		might := "wouldn't"
		if rooted.listErr != nil {
			might = "might not"
		}
		// #2779: written so it can't act on the terminal.
		cause := terminalSafe(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, %s, so a "+
			"version built on it %s restore the files they hold (#2141)", cached.UploadID,
			heldRootedClause(p.bucket, cached.Bucket, cached.Prefix, cached.UploadID, rooted.root, rooted.listErr), might))
		return cachedParentCheck{gone: true, cause: cause, warning: cause + ". This cycle uploads every file " +
			"again as a full version of the dataset instead of chaining to it" + fullVersionOnce + rootedVersionsKept}, nil
	}
	parent, err := snapshotSyncParent(ctx, p.s3Client, p.bucket, p.prefix, cached.UploadID)
	var changed *parentChangedError
	switch {
	case err == nil:
		// #1629: the cache records the version as this writer wrote it, not
		// how a manifest of it was read, so the cycle checks that it is still
		// stored that way: a restore reads what is stored.
		stored := make([]string, 0, len(parent.objects))
		for k := range parent.objects {
			stored = append(stored, k)
		}
		if cerr := manifest.CheckWrittenManifest(ctx, p.s3Client, p.bucket, cached, stored); cerr != nil {
			if errors.Is(cerr, manifest.ErrManifestDowngrade) {
				cerr = parentRefusedError(p, cerr, removeCacheEntry(p)) // #1784: the cycles stay on the entry
			}
			return cachedParentCheck{}, cerr
		}
		// #2075 (#2073 review, I5): on a store whose listings give no ETags,
		// the check at the write (syncParent.verify) HEADs the version's
		// manifest again, against the ETag a HEAD gives now, or compares
		// its size where no HEAD gives one. One request, on such a store
		// only; checkRewrites uses the same.
		if herr := parent.headManifests(ctx); herr != nil {
			return cachedParentCheck{}, fmt.Errorf("check upload %s, the version this cycle builds on: %w",
				cached.UploadID, herr)
		}
		// #1643: a version built on one whose objects it reads that was
		// deleted, as `delete --allow-dependents` deletes one, is gone as far
		// as the dataset goes. This is checked before the version's own data,
		// so that what the cycle finds there can't skip it. A listing S3
		// denies leaves it unchecked, with a warning, as a denied listing of
		// the version itself does: it is never read as a delete. #2012: so
		// is a version its chain runs through, which a restore reads the
		// manifest of though the dataset reads no file from it.
		var warning, chainNote string
		records := rewriteRecords(p)
		gone, links, err := goneUploads(ctx, p.s3Client, p.bucket, p.prefix, cached, rec, records)
		// #1861: or emptied by a balance since the entry.
		emptied, emptiedNote := rec.Emptied, ""
		if err == nil {
			var bErr error
			if gone, emptied, emptiedNote, bErr = emptiedByBalance(ctx, p, cached, rec, parent, gone); bErr != nil {
				return cachedParentCheck{}, fmt.Errorf("check the versions upload %s builds on: %w", cached.UploadID, bErr)
			}
		}
		switch {
		case isAccessDenied(err):
			warning = fmt.Sprintf("can't confirm that the versions upload %s, the version this cycle builds on, reads "+
				"files from are still in s3://%s/%s: listing its uploads/ was denied (%v). A delete of one of them isn't "+
				"seen, and the next version would chain to it and not restore. Give this writer's role the policy "+
				"`cargoship ghostship iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its "+
				"own prefix", cached.UploadID, p.bucket, p.prefix, err)
		case err != nil:
			return cachedParentCheck{}, fmt.Errorf("check the versions upload %s builds on: %w", cached.UploadID, err)
		case len(gone) > 0:
			// #2492: a version held rooted, under /p/uploads/<id>/, or
			// /p//uploads/<id>/ (#2545), isn't deleted: it gets #2141's full
			// version, and says so.
			rooted, rest, strays, at, denied, rerr := splitRooted(ctx, p, gone)
			if rerr != nil {
				return cachedParentCheck{}, fmt.Errorf("check the versions upload %s builds on: %w", cached.UploadID, rerr)
			}
			if len(rest) == 0 {
				return *fullVersionForRooted(p, cached.UploadID, at, rooted, false), nil
			}
			// The #2526 review, N2: held rooted, it would restore.
			restores := "doesn't restore"
			if denied != nil {
				restores = "may not restore"
			}
			cause := fmt.Sprintf("upload %s, the version this source's manifest cache builds on, reads files from %s, "+
				"which %s no longer in s3://%s/%s (deleted, as `cargoship delete --allow-dependents` deletes a version "+
				"others build on), so the dataset as cached %s", cached.UploadID, uploadList(rest), isAre(len(rest)),
				p.bucket, p.prefix, restores)
			if denied != nil {
				cause += fmt.Sprintf(". Or %s %s %s", uploadList(rest), isAre(len(rest)), rootedUnlisted(p, rest, denied))
			}
			if len(strays) > 0 {
				cause += rootedStrays(p, at, strays)
			}
			kept := ""
			if len(rooted) > 0 {
				cause += ". It also reads files from " + heldRootedAncestors(p, at, rooted, false)
				kept = rootedAncestorsKept(p, rooted)
			}
			return cachedParentCheck{gone: true, cause: cause, warning: cause + ". This cycle uploads every file " +
				"again as a full version of the dataset instead of chaining to it" + kept}, nil
		}
		// #2016 review, item 5: after #1643's check, so a listing of the
		// chain S3 denies doesn't hide a version it found deleted.
		if err == nil {
			full, chainWarning, note, cerr := checkEntryChain(ctx, p, cached, rec, links)
			if cerr != nil {
				return cachedParentCheck{}, cerr
			}
			if full != nil {
				return *full, nil
			}
			warning, chainNote = joinWarnings(warning, chainWarning), note
			// #1984: and records which of the versions it reads a prune left
			// without a manifest, for the next cycle's emptiedByBalance.
			pruneNote, rErr := recordPruned(ctx, p, cached, rec, emptied)
			if rErr != nil {
				return cachedParentCheck{}, fmt.Errorf("check the versions upload %s builds on: %w", cached.UploadID, rErr)
			}
			warning = joinWarnings(warning, pruneNote)
		}
		// #1638: a version an interrupted delete left without its data is
		// gone as far as the dataset goes. The writer can't read the version
		// before it to build on, as a sync that reads its manifests does once
		// the version is deleted, so it starts a full version, as for one
		// deleted outright.
		cp := cachedParentCheck{parent: parent, warning: warning}
		var lost *parentDataLostError
		if errors.As(parent.checkData(cached), &lost) {
			if cp = lostCachedParent(parent, cached, lost); cp.gone {
				return cp, nil
			}
			// A rewritten parent keeps #1643's warning of a listing S3
			// denied beside its own.
			if warning != "" {
				cp.warning = warning + "; " + cp.warning
			}
		}
		// #2233: and the data of the versions before it that the dataset
		// reads, as #2196 judges a chain read from S3.
		if err == nil {
			full, more, cerr := checkCachedChainData(ctx, p, cached, parent, records, emptied, found)
			switch {
			case isAccessDenied(cerr):
				cp.warning = joinWarnings(cp.warning, cachedChainDataDenied(p, cached.UploadID, cerr))
			case cerr != nil:
				return cachedParentCheck{}, fmt.Errorf("check the versions upload %s builds on: %w", cached.UploadID, cerr)
			case full != nil:
				return *full, nil
			}
			found = append(slices.Clone(found), more...)
		}
		// #2078: the compaction the chain was cut at is held to what this
		// writer recorded of it at every cycle, not only at an expiry.
		var cut *syncParent
		if err == nil {
			full, cutWarning, listed, cerr := checkCutCompaction(ctx, p, cached, rec, records, cp, found)
			if cerr != nil {
				return cachedParentCheck{}, cerr
			}
			if full != nil {
				return *full, nil
			}
			cp.warning, cut = joinWarnings(cp.warning, cutWarning), listed
		}
		cp, err = checkRewrites(ctx, p, cached, cp, found, cut)
		cp.emptied = emptied
		if !cp.gone {
			cp.warning = joinWarnings(cp.warning, emptiedNote) // #1976 review M1, item 2
			cp.note = chainNote
		}
		return cp, err
	case errors.As(err, &changed):
		cause := fmt.Sprintf("upload %s, the version this source's manifest cache builds on, is no longer in "+
			"s3://%s/%s (it was deleted)", cached.UploadID, p.bucket, p.prefix)
		return cachedParentCheck{gone: true, cause: cause, warning: cause + ", so this cycle uploads every file " +
			"again as a full version of the dataset instead of chaining to it"}, nil
	case isAccessDenied(err):
		return cachedParentCheck{warning: fmt.Sprintf("can't confirm that upload %s, the version this cycle builds on, "+
			"is still in s3://%s/%s: listing it was denied (%v). A delete of it isn't seen, and the next version would "+
			"chain to it and not restore. Give this writer's role the policy `cargoship ghostship iam-policy --write-only` "+
			"prints, as `ghostship init --mint` does, which lists its own prefix", cached.UploadID, p.bucket, p.prefix, err),
			emptied: rec.Emptied}, nil // #1861: unchecked, so kept
	}
	return cachedParentCheck{}, err
}

// checkRewrites holds a cycle that builds on cp.parent to what earlier
// cycles listed of the versions they found rewritten and built on (#1758
// round 4). The writer can't read a rewritten version's stored manifest, so
// that listing is all it knows of the version's data. An object of it that
// is gone, of the parent or of a version the dataset chains through, is lost
// data, as #1638's is, and the cycle uploads a full version. So is a record
// that can't be used: it can't vouch for the versions it named. When the
// parent is itself a rewrite, what the cycle listed of it is recorded for
// the cycles after, in place of what an earlier cycle listed, except in a
// dry run. A full version clears the record (cacheEffective).
//
// #1758 round 5: a version is checked, and kept, only while cached, the
// dataset as the cache records it, reads an object under its roots. Once
// newer versions replaced its files, its data is no longer the dataset's,
// and a routine `dataset prune` removes it: it is dropped from the record
// without a word, which also bounds the record, and the listing each entry
// costs. A version the dataset still reads whose manifest is gone, as a
// prune that compacts the version after it removes it, keeping the objects
// the kept versions read, isn't lost data either, in general: an object of
// it that holds only files the dataset no longer reads is the prune's to
// remove, and the writer can't tell which those are.
//
// #1801: it can tell there are none while the dataset reads as many files
// from under the version as when it was recorded as the version a cycle
// built on (Rewrite.Files): the dataset as of a version reads every file
// the version stores, so each object listed then held one, and it reads no
// new ones from under an older version's root, so it still reads every one
// of them. Each object is then checked as before, and one that is gone is
// lost, as a removal outside CargoShip loses it. Otherwise whether its data
// is gone is #1643's call (goneUploads), which checkCachedParent made before
// this, and its entry is dropped, since there is nothing left to check it
// against. Of a version recorded only when an expired entry was
// re-validated, some files may be replaced already, and a balance chunk may
// hold only those, so it records no count, unless it was recorded with one
// before and is stored as it was then.
//
// #1847 review round 2: a balance of a version the dataset reads, as the
// version the prune compacted, moves files it chooses, the pruned version's
// among them, into chunks under its own root, and deletes the chunks it
// vacated. So an object of the pruned version that is gone is lost only when
// no balance has run since the record (balancedSince). When one has, the
// version is dropped from the record, with no warning, and left to #1643.
// Each recorded version keeps an S3 time for this (Rewrite.Listed).
//
// #1757 round 2: found are the versions the cycle found rewritten when it
// re-validated its expired entry (rewrittenOrLost). The dataset reads files
// from them as stored, so each is recorded as the parent is when it is a
// rewrite, in place of what an earlier cycle listed, and named in the
// warning. #1859: each record lists the version's final manifests as listed,
// so a later expiry sees one written over them (manifestReplacedSince).
//
// cut is the listing checkCutCompaction made of a recorded version this
// lists, the compaction the chain was cut at, which is used instead of
// listing it again (#2083 review, L-b), or nil.
func checkRewrites(ctx context.Context, p syncRunParams, cached *manifest.Manifest, cp cachedParentCheck,
	found []*syncParent, cut *syncParent) (cachedParentCheck, error) {
	k := cacheKeyFor(p)
	rewrites, err := p.manifestCache.LoadRewrites(k)
	if err != nil {
		return unusableRewrites(p, err)
	}
	// listed is each version this cycle found rewritten, as it listed it:
	// the parent, when it is one, and those re-validation found. The parent
	// is among those when re-validation found its data rewritten too.
	listed := make(map[string]*syncParent, len(found)+1)
	for _, v := range found {
		listed[v.uploadID] = v
	}
	if cp.rewritten {
		listed[cp.parent.uploadID] = cp.parent // as this check listed it
	}
	reads := readUploads(cached, p.prefix)
	files := readFiles(cached, p.prefix)
	// roots are the versions this cycle listed, for balancedSince.
	roots := map[string]*syncParent{cp.parent.uploadID: cp.parent}
	maps.Copy(roots, listed)
	recorded := make(map[string]manifestcache.Rewrite, len(rewrites))
	keep := make([]manifestcache.Rewrite, 0, len(rewrites)+len(listed))
	for _, r := range rewrites {
		recorded[r.UploadID] = r
		if !reads[r.UploadID] {
			continue // out of the dataset
		}
		stored := cp.parent.objects
		var pruned bool
		if v, ok := listed[r.UploadID]; ok {
			stored = v.objects
		} else if r.UploadID != cp.parent.uploadID {
			var objects map[string]string
			var modified map[string]time.Time
			if cut != nil && cut.uploadID == r.UploadID {
				objects, modified = cut.objects, cut.modified
			} else if objects, modified, err = uploadRootListing(ctx, p.s3Client, p.bucket, p.prefix,
				r.UploadID); err != nil {
				return cachedParentCheck{}, fmt.Errorf("check upload %s, which this writer found rewritten and the "+
					"dataset chains through: %w", r.UploadID, err)
			}
			// #1801: its manifest is gone, as a prune that compacts the
			// version after it removes it. While the dataset reads as many
			// files from under it as when it was recorded, each object
			// listed then still holds one, so the prune kept it. Otherwise
			// goneUploads judged its data.
			if pruned = !hasFinalManifest(objects); pruned && (r.Files == 0 || files[r.UploadID] != r.Files) {
				continue
			}
			stored = objects
			roots[r.UploadID] = &syncParent{bucket: p.bucket, prefix: p.prefix, uploadID: r.UploadID, objects: objects,
				modified: modified}
		}
		if gone := missingObjects(stored, r.Objects); len(gone) > 0 {
			if pruned {
				// #1847 review round 2: or a balance since the record moved
				// it, as one of the version the prune compacted does.
				since, err := balancedSince(ctx, p, cached, reads, r, rewrites, roots)
				if err != nil {
					return cachedParentCheck{}, fmt.Errorf("check upload %s, which this writer found rewritten and "+
						"the dataset chains through: %w", r.UploadID, err)
				}
				if since {
					continue // goneUploads judged its data
				}
				return cachedParentCheck{gone: true, warning: prunedRewriteLostWarning(p, r, gone),
					cause: rewriteLostCause(r, gone)}, nil
			}
			return cachedParentCheck{gone: true, warning: rewriteLostWarning(p, r, gone, r.UploadID != cp.parent.uploadID),
				cause: rewriteLostCause(r, gone)}, nil
		}
		if listed[r.UploadID] != nil {
			continue // listed again below
		}
		keep = append(keep, r)
	}
	for _, v := range found {
		var lost *parentDataLostError
		if listed[v.uploadID] == v && errors.As(v.checkData(cached), &lost) {
			cp.warning = joinWarnings(cp.warning, lost.rewrittenWarning(v.unnamedData(cached), datasetReadsFrom))
		}
	}
	// #2005 review F1: a record vouches for the manifests it was first
	// made with, which each later record of the version keeps. They were
	// recorded again as listed, every cycle, so a cycle after a manifest
	// was put back over the balance's recorded that one, and the next
	// expiry refreshed over it (recordManifests).
	vouched := make(map[string]bool, len(found))
	for _, v := range found {
		vouched[v.uploadID] = true
	}
	named := recordedNamed(cached, p.prefix, recorded)
	for _, id := range slices.Sorted(maps.Keys(listed)) {
		v := listed[id]
		// #2070: of a manifest the listing gave no ETag for, a HEAD's is
		// recorded, and compared with the one recorded.
		if err := v.headManifests(ctx); err != nil {
			return cachedParentCheck{}, fmt.Errorf("check upload %s, which this writer found rewritten: %w", id, err)
		}
		before, ok := recorded[id]
		r := newRewrite(v)
		if replaced := recordManifests(&r, v, before, ok, vouched[id], named); replaced != "" {
			cause := replacedRewriteCause(before, replaced)
			warning := replacedRewriteWarning(cause)
			if v.matchRecorded(replaced, before) == untoldManifest {
				cause = untoldRewriteCause(v, before, replaced)
				warning = untoldRewriteWarning(cause)
			}
			return cachedParentCheck{gone: true, cause: cause, warning: warning}, nil
		}
		// #1801: the dataset as of the parent reads every file the parent
		// stores, so each of its objects holds one. A version under it keeps
		// the count recorded while it was the parent, as long as it is stored
		// as it was then: a balance since, whose vacated chunks weren't
		// deleted, may have stored chunks of replaced files only.
		if id == cp.parent.uploadID {
			r.Files = files[id]
		} else if ok && slices.Equal(before.Objects, r.Objects) {
			r.Files = before.Files
		}
		keep = append(keep, r)
	}
	if p.dryRun || (len(listed) == 0 && len(keep) == len(rewrites)) {
		return cp, nil
	}
	if err := p.manifestCache.SaveRewrites(k, keep); err != nil {
		if len(listed) > 0 {
			it := "it"
			if len(listed) > 1 {
				it = "them"
			}
			cp.warning += fmt.Sprintf(". What this cycle listed of %s wasn't recorded (%v), so a cycle after this "+
				"one doesn't see a loss of %s", it, err, it)
		} else {
			cp.warning = joinWarnings(cp.warning, fmt.Sprintf("the record of the versions this writer found "+
				"rewritten couldn't drop the ones the dataset no longer reads (%v); they are dropped again next cycle", err))
		}
	}
	return cp, nil
}

// newRewrite is the record of v, a version a cycle found rewritten since the
// writer cached it, as that cycle listed it (#1751): its data objects, its
// newest S3 time, and its final manifests with their sizes (#1859, #2005
// review F2). Files is the caller's (#1801).
func newRewrite(v *syncParent) manifestcache.Rewrite {
	return manifestcache.Rewrite{UploadID: v.uploadID, At: time.Now(), Objects: v.dataObjects(), Listed: v.newest(),
		Manifests: v.finalManifests(), ManifestSizes: v.finalManifestSizes()}
}

// recordManifests sets the final manifests, with their sizes, r, a record of
// v, a version this cycle listed as rewritten, lists, given before, the
// record of it an earlier cycle saved, when recorded (#2005 review F1). A
// record vouches for the manifests it was first made with, which a later
// one keeps: a manifest listed now that isn't one of them is one written
// over them, unless a `dataset prune` compacted the version (compactionOf)
// or a balance ran since (manifestReplacedSince's rule), and replaced is
// then that manifest's key, and the version isn't built on. One of a second
// balance is kept from the record too, so it is taken for written over on
// the cycle after, once its chunks are recorded: one full version, a cost.
//
// A version first recorded now is recorded with its manifests as listed. A
// record that lists none, as a v0.52.0 build before #1859 saves it, is
// judged by the entry's stamp at its expiry (#1859's condition 1), so it
// gets them only from a cycle whose expiry vouched for the version by that
// stamp (vouched, revalidateExpired's found): from any other cycle, a
// manifest put back since would pass for the one first seen.
//
// #2005 review round 3: a compaction of the version is recorded as listed,
// the new first sight. Its backup is of the size of the manifest recorded
// before it, and stays: kept as the record, that manifest let the backup
// vouch for any manifest put at its key after, as compactionOf judges one.
// Recorded so, one put over the compaction isn't one recorded, and the
// backup isn't of the size of the one that is. r.Compacted says the
// manifests are a compaction's, for an expiry, which the backup no longer
// tells (expiredListing.throughCompaction); kept manifests keep it.
//
// #2070: a manifest is the one recorded only by ETag, the listing's or a
// HEAD's (syncParent.matchRecorded): on a store whose listings give none,
// one written over it, of another size, was taken for it, as "" is "". One
// of the size recorded, that a HEAD can't give the ETag of, can't be told
// from it, and is taken for written over: a full version, a cost, on the
// first cycle that checks the record, the one that made it at an expiry
// (recordFirstSight) or the one after.
func recordManifests(r *manifestcache.Rewrite, v *syncParent, before manifestcache.Rewrite, recorded, vouched bool,
	named map[string]bool) (replaced string) {
	r.Manifests, r.ManifestSizes, r.Compacted = before.Manifests, before.ManifestSizes, before.Compacted
	switch {
	case !recorded, len(before.Manifests) == 0 && vouched:
		r.Manifests, r.ManifestSizes, r.Compacted = v.finalManifests(), v.finalManifestSizes(), false
		return ""
	case len(before.Manifests) == 0:
		r.Manifests, r.ManifestSizes, r.Compacted = nil, nil, false
		return ""
	}
	switch k := v.unrecordedManifest(before); {
	case k == "":
	case v.compactionOf(before):
		r.Manifests, r.ManifestSizes, r.Compacted = v.finalManifests(), v.finalManifestSizes(), true
	case v.manifestReplacedSince(before, named):
		r.Manifests, r.ManifestSizes, r.Compacted = nil, nil, false
		return k
	}
	return ""
}

// recordedNamed returns the data objects entry, a manifest cache entry's
// dataset, names under prefix, and those records list (#1859): a balance
// chunk among them isn't one stored since.
func recordedNamed(entry *manifest.Manifest, prefix string, records map[string]manifestcache.Rewrite) map[string]bool {
	named := namedObjects(entry, prefix)
	for _, r := range records {
		for _, k := range r.Objects {
			named[k] = true
		}
	}
	return named
}

// replacedRewriteCause says that r's version, which this writer found
// rewritten and built on, has a manifest at key that isn't one r lists
// (recordManifests), for cachedParentCheck.cause.
func replacedRewriteCause(r manifestcache.Rewrite, key string) string {
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, has "+
		"a manifest that isn't one this writer recorded of it then: %s, and no `cargoship balance --execute` or "+
		"`dataset prune` since stored anything beside it that would explain it, so it may have been written over, "+
		"or replaced by a copy of another version's manifest", r.UploadID, r.At.UTC().Format(time.RFC3339), key)
}

// replacedRewriteWarning is the heartbeat warning of a cycle that uploads a
// full version because of cause, replacedRewriteCause's (#2005 review F1).
func replacedRewriteWarning(cause string) string {
	return cause + ". This writer can't read its manifests to check, so this cycle uploads every file again as a " +
		"full version of the dataset instead of chaining to it. A second `cargoship balance --execute` of the " +
		"version that kept every chunk this writer recorded leaves that too, on the cycle after the balance, and " +
		"then the full version is a cost, not a loss"
}

// untoldRewriteCause says that the manifest at key of v, the version r
// records, which this writer found rewritten and built on, can't be told
// from the one r lists (#2070): one of them has no ETag, and their sizes
// don't tell them apart. For cachedParentCheck.cause.
func untoldRewriteCause(v *syncParent, r manifestcache.Rewrite, key string) string {
	size := "it is of the size recorded"
	if _, sized := r.ManifestSizes[key]; !sized {
		size = "the record holds no size of it"
	}
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, has a "+
		"manifest at %s that this writer can't tell from the one it recorded of it then: %s, and %s, so a manifest "+
		"written over it, or a copy of another version's, of that size wouldn't show", r.UploadID,
		r.At.UTC().Format(time.RFC3339), key, untoldWhy(v.headless[key], r.Manifests[key]), size)
}

// untoldWhy says why a manifest can't be told from the one a record lists
// by ETag (#2070): the store's listing gave none of it, and head says why a
// HEAD after it gave none either (syncParent.headless,
// expiredListing.headless), or the record holds none, rec, as one made from
// such a listing, by this writer with no HEAD or by a build before #2070,
// does.
func untoldWhy(head, rec string) string {
	if head != "" {
		return "the store's listing gives no ETag of it, and " + head
	}
	if strings.Trim(rec, `"`) == "" {
		return "this writer's record of it holds no ETag: the store's listing gave none when it was recorded"
	}
	return "the store's listing gives no ETag of it"
}

// etaglessAdvice is what a warning of a manifest a store's listing gave no
// ETag of says to do (#2070).
const etaglessAdvice = "S3 lists an ETag for every object: an endpoint in front of it that drops them, as a proxy " +
	"or an S3-compatible store may, has to pass them on, or this writer's role has to be let HEAD its manifest " +
	"objects, as the policy `cargoship ghostship iam-policy --write-only` prints lets it"

// untoldRewriteWarning is the heartbeat warning of a cycle that uploads a
// full version because of cause, untoldRewriteCause's (#2070).
func untoldRewriteWarning(cause string) string {
	return cause + ". This writer can't read its manifests to check, so this cycle uploads every file again as a " +
		"full version of the dataset instead of chaining to it. " + etaglessAdvice
}

// readUploads returns the uploads under prefix whose roots, current and
// pre-#1012, hold an object cached, the dataset as a manifest cache entry
// records it, reads.
func readUploads(cached *manifest.Manifest, prefix string) map[string]bool {
	lps := manifest.UploadsPrefixes(prefix)
	ids := make(map[string]bool)
	for _, k := range manifest.OwnObjectKeys(cached, prefix) {
		for _, lp := range lps {
			if id, _, ok := manifest.UploadIDFromKey(lp, k); ok {
				ids[id] = true
				break
			}
		}
	}
	return ids
}

// readFiles returns, by upload under prefix, how many stored files cached,
// the dataset as a manifest cache entry records it, reads from objects under
// that upload's roots, current and pre-#1012 (#1801).
func readFiles(cached *manifest.Manifest, prefix string) map[string]int {
	lps := manifest.UploadsPrefixes(prefix)
	at := manifest.NewObjectKeys(cached, prefix)
	n := make(map[string]int)
	for i := range cached.Files {
		f := &cached.Files[i]
		if f.S3Key == "" {
			continue // never stored (#902)
		}
		k := at.Key(f.S3Key)
		for _, lp := range lps {
			if id, _, ok := manifest.UploadIDFromKey(lp, k); ok {
				n[id]++
				break
			}
		}
	}
	return n
}

// joinWarnings is a and b, for one heartbeat warning, with "; " between
// them when both are set.
func joinWarnings(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

// noteText is a warning line as a heartbeat carries it: without its
// "⚠️  " and its newline.
func noteText(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(line, "⚠️  "))
}

// noteOf is the note of what write writes, a warning line, as noteText
// makes it.
func noteOf(write func(io.Writer)) string {
	var b strings.Builder
	write(&b)
	return noteText(b.String())
}

// noteLines is each of lines, warning lines, as noteText makes it, joined
// as joinWarnings joins them (#2111).
func noteLines(lines string) string {
	var notes string
	for _, l := range strings.Split(lines, "\n") {
		notes = joinWarnings(notes, noteText(l))
	}
	return notes
}

// unsavedSnapshot is note, saveParentSnapshot's of a snapshot it couldn't
// save, without what a resume of the cycle doesn't see, for a cycle that
// left nothing to resume (#1906).
func unsavedSnapshot(note string) string {
	unsaved, _, _ := strings.Cut(note, ", so a resume of ")
	return unsaved
}

// withNote is err followed by note, or err for none (#1848). errors.Is and
// errors.As see err.
func withNote(err error, note string) error {
	if note == "" {
		return err
	}
	return fmt.Errorf("%w; %s", err, note)
}

// cycleFailure is the failure of a cycle whose pipeline returned result and
// runErr, or nil when it succeeded. runOneSync returns each with the note of
// a snapshot the cycle couldn't save (#1906): a return of its own dropped it.
func cycleFailure(ctx context.Context, p syncRunParams, result *pipeline.Result, runErr error) error {
	// #2314: the agent's SIGINT or SIGTERM cancelled the cycle's context.
	if result != nil && result.Interrupted && ctx.Err() != nil && unconfirmedManifest(result) == nil &&
		(runErr == nil || errors.Is(runErr, context.Canceled)) {
		return &cycleInterruptedError{uploadID: result.UploadID, cause: context.Cause(ctx), manifest: manifestMayLandAt(result)}
	}
	switch {
	case runErr != nil:
		return fmt.Errorf("sync run: %w", runErr)
	case result.Success:
		return nil
	}
	// Do NOT cache a partial upload. Its manifest would list files as stored that
	// never landed, and the next delta would skip them forever — the one failure mode
	// of this feature that loses data rather than wasting bandwidth.
	if refused := refusedCycleVersion(ctx, p, result.UploadID, result.Started, result.Errors); refused != nil {
		return refused // #1506
	}
	// #1622: with the first error's text, since the pipeline doesn't print
	// an unconfirmed manifest's; the agent logs it and puts it in the
	// heartbeat. The next cycle is the rerun.
	if len(result.Errors) > 0 {
		return fmt.Errorf("sync completed with %d error(s): %v", len(result.Errors), result.Errors[0])
	}
	return fmt.Errorf("sync completed with %d error(s)", len(result.Errors))
}

// cycleInterruptedError is a ghostship cycle whose context was cancelled
// mid-run, as the agent's SIGINT or SIGTERM cancels it (#2314). The cycle
// keeps what it stored and its local resume state, as an interrupted sync
// does. The pipeline's line used to say to "run the same command with
// --resume", which ghostship run doesn't take; this says what the agent does
// with it. It unwraps to the cancellation.
//
// #3182: manifest is the s3:// URL of the final manifest whose write the
// signal stopped, which S3 may yet store (manifestMayLandAt), "" otherwise.
// Such a cycle said its next cycle backs the changes up again, and listed
// the upload for `cargoship delete`, which then removes what the manifest
// names. Its next cycle builds on the version if the manifest is stored, as
// after a write it can't confirm (#1622): runOneSync records it for a writer
// that can't read its manifests (recordPending).
type cycleInterruptedError struct {
	uploadID string
	cause    error // context.Cause of the cycle's context
	manifest string
}

// Error says what the cycle kept, and what the agent does next.
func (e *cycleInterruptedError) Error() string {
	if e.manifest != "" {
		return fmt.Sprintf("cycle upload %s interrupted (%v) as it wrote its final manifest, which S3 may yet store at "+
			"%s. Nothing was deleted: what it stored and its local resume state are kept. The agent doesn't resume "+
			"it: if S3 stores the manifest, the next cycle builds on that version, and if it doesn't, the next cycle "+
			"stores the changes again. If no manifest of it is ever stored, the upload is listed among the agent's "+
			"unfinished uploads once a cycle completes %s or more after this one",
			e.uploadID, e.cause, e.manifest, waitOf(retireQuietPeriod))
	}
	return fmt.Sprintf("cycle upload %s interrupted (%v): what it stored and its local resume state are kept. The agent "+
		"doesn't resume it: its next cycle backs up the changes again as a new upload, and once a cycle completes it "+
		"retires this upload's state and lists the upload among its unfinished uploads, for `cargoship delete`",
		e.uploadID, e.cause)
}

// Unwrap returns the cause, and context.Canceled.
func (e *cycleInterruptedError) Unwrap() []error { return []error{e.cause, context.Canceled} }

// refusedShown is how many of a refused cycle's objects its failure names.
const refusedShown = 20

// cycleSeries is the series a ghostship cycle's budget reservation is of
// (budgetLoad.series, #2880 review): this writer's cycles of this watch path
// into this destination, each of which uploads again the change set a
// failed one stored, since no version records it. It is a digest, so the
// shared store names no path.
func cycleSeries(p syncRunParams) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"ghostship", p.writerID, p.bucket, p.prefix, p.sourcePath}, "\x00")))
	return "ghostship:" + hex.EncodeToString(sum[:12])
}

// refusedCycleVersion is refusedVersion for a ghostship cycle (#2039). A
// fleet writer's role is delete-free by design (fleet.WriterIAMPolicy), so
// the DeleteObjects refusedVersion sends was refused: what the cycle stored
// stayed, billed, and nothing recorded it in the budget ledger, which erred
// low, though the gate enforces on it (#1987). As a cycle's resume deletes
// nothing (#2004), neither does this. It lists the cycle's own uploads/<id>/,
// which the role may, records what is there in the ledger, as the cycle
// records what it stores, and its failure, the one line the agent logs and
// the heartbeat carries, names those objects: by count and bytes, and the
// first refusedShown keys, saying a role with s3:DeleteObject can delete
// them. A listing that fails is said instead. It returns nil for a failure
// that isn't the parent check's refusal.
//
// #2055: and it marks the cycle's resume state refused (markRefused), so a
// resume refuses it before it writes anything. Without a snapshot of the
// version the cycle builds on, a resume couldn't see that version change,
// completed the upload on it as it is now, and recorded it whole, beside what
// this records.
//
// #2880 review, round 4: the cycle's budget hold is marked refused
// (BudgetHold.Refused), as any refused run's is.
//
// #3011: started is when the cycle's pipeline started (zero for none), from
// which, or from its gate's time when earlier, the record books what the
// cycle left (storedFrom).
func refusedCycleVersion(ctx context.Context, p syncRunParams, uploadID string, started time.Time, errs []error) error {
	changed := refusedChange(errs)
	if changed == nil {
		return nil
	}
	p.hold.Refused(cost.UploadLocation(p.bucket, p.prefix))
	if uploadID == "" {
		return fmt.Errorf("sync failed: %w", changed)
	}
	root := "s3://" + p.bucket + "/" + manifest.UploadKey(p.prefix, uploadID, "")
	left, err := uploadRootHeld(ctx, p.s3Client, p.bucket, p.prefix, uploadID)
	if err != nil {
		return fmt.Errorf("sync failed: %w. This writer's role can't delete, by design, what this cycle stored under "+
			"%s, and it couldn't be listed (%v): any object there stays billed, and the budget doesn't count it%s",
			changed, root, err, markRefused(uploadID, changed, false))
	}
	if len(left) == 0 {
		p.hold.Cleared() // #2880 review: nothing it stored is left
		return fmt.Errorf("sync failed: %w%s", changed, markRefused(uploadID, changed, false))
	}
	counts, counted := "", false
	if p.costMgr != nil && budgetStoreExists() {
		counts, counted = ", and the budget counts "+pronoun(len(left)), true
		// #3011: from when the cycle began storing: its gate's time, or its
		// pipeline's start (started), with no hold (#3011 review, round 2).
		usage := storedFromUsage(heldUsage(left, p.storageClass, cost.UploadLocation(p.bucket, p.prefix)), storedFrom(p.hold, started))
		if rerr := recordCycleCost(ctx, p, uploadID, usage); rerr != nil { // #2956: bounded
			counts = fmt.Sprintf(", and the budget doesn't count %s: cost tracking failed: %v", pronoun(len(left)), rerr)
			counted = false
		} else {
			p.hold.RecordedListed() // #2880 review: what is left is counted, so the reservation may go (round 8: unless a write may land after)
		}
	}
	return fmt.Errorf("sync failed: %w. %s%s", changed, heldLeft(p.bucket, root, "this cycle", left, counts),
		markRefused(uploadID, changed, counted))
}

// markRefused marks upload uploadID's local resume state refused, the check
// of the version it builds on having refused its version (changed, #2055),
// and returns what the failure adds when it can't: "" once marked, or when
// the upload has no state, as when the cycle saved none. counted is whether
// the budget counts what the upload stored, which a resume completing it
// would count again.
//
// #2060 review round 1: the mark holds what the check found, so a resume's
// refusal gives that reason (refusedStateError): a check that couldn't run,
// on a 503 or a timeout, found no change. Such a resume, with a snapshot or
// without, finds none either, and completes the upload, so the clause for a
// mark that can't be saved says so.
func markRefused(uploadID string, changed *parentChangedError, counted bool) string {
	checkErr := ""
	if changed.err != nil {
		checkErr = changed.err.Error()
	}
	err := resume.MarkRefused(uploadID, changed.uploadID, changed.what, checkErr)
	if err == nil || errors.Is(err, resume.ErrStateNotFound) {
		return ""
	}
	twice := ""
	if counted {
		twice = ", and the budget would count what it stored twice"
	}
	completes := fmt.Sprintf("with no snapshot of upload %s, it would complete the upload on that version as it is now",
		changed.uploadID)
	if changed.err != nil {
		completes = fmt.Sprintf("nothing showed that upload %s changed, so it would complete the upload", changed.uploadID)
	}
	return fmt.Sprintf(". Upload %s's local resume state couldn't be marked refused (%v), so `cargoship resume %s` "+
		"isn't refused before it writes anything: %s%s", uploadID, err, shellArg(uploadID), completes, twice)
}

// refusedCycleResume is refusedIncremental for a resume of a ghostship
// cycle, whose check refused the version (refused), as refusedCycleVersion
// is for the cycle itself (#2050 review round 1). A fleet writer's role
// can't delete (fleet.WriterIAMPolicy), and a cycle's resume deletes nothing
// (#2004), but the refusal deleted what the upload stored, with a
// DeleteObjects the role refused, and left it unnamed and uncounted. It lists
// the upload's own uploads/<id>/ now, records what is there with record,
// which reports whether it did, nil when no budget records it, and names
// it. The upload's local resume state is kept, as for a refusal before the
// resume writes anything (keptResume): nothing deleted what it names, and
// the agent retires it as a failed cycle's (#1907), with the upload listed
// as unfinished. #2055: it is marked refused (markRefused), with what the
// check found (changed), as the cycle's is, so a later resume refuses it
// before it writes anything. #3155 review, round 3: what it leaves is
// deleted, with a role that may, as the reservation its budget hold leaves
// says, the delete's dry run first (refusedDeleteWay).
func refusedCycleResume(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string,
	changed *parentChangedError, refused error, record func([]rootObject) bool) error {
	root := "s3://" + bucket + "/" + manifest.UploadKey(prefix, uploadID, "")
	kept := fmt.Sprintf("Upload %s's local resume state is kept; once what it stored is deleted, "+
		"`cargoship resume clean %s` removes it", uploadID, shellArg(uploadID))
	left, err := uploadRootHeld(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		return fmt.Errorf("%w. This writer's role can't delete, by design, what this upload stored under %s, and it "+
			"couldn't be listed (%v): any object there stays billed, and the budget doesn't count it. With a role that "+
			"may list and delete it, %s. %s%s", refused, root, err, refusedDeleteWay(bucket, prefix, uploadID), kept,
			markRefused(uploadID, changed, false))
	}
	if len(left) == 0 {
		nothingLeft(record) // #2880 review: nothing it stored is left
		return fmt.Errorf("%w. Nothing was deleted. %s%s", refused, kept, markRefused(uploadID, changed, false))
	}
	counts, counted := "", false
	if record != nil {
		counts, counted = ", and the budget counts "+pronoun(len(left)), true
		if !record(left) {
			counts = fmt.Sprintf(", and the budget doesn't count %s, as the warning above says", pronoun(len(left)))
			counted = false
		}
	}
	return fmt.Errorf("%w. %s. With such a role, %s. %s%s", refused, heldLeft(bucket, root, "this upload", left, counts),
		refusedDeleteWay(bucket, prefix, uploadID), kept, markRefused(uploadID, changed, counted))
}

// heldLeft is what a refused version's failure says of left, the objects
// under root, its own uploads/<id>/, which a fleet writer's role can't
// delete (#2039): what who stored there, by count and bytes, that it stays
// billed, what the budget makes of it (counts), and the first refusedShown
// keys, which a role with s3:DeleteObject can delete.
func heldLeft(bucket, root, who string, left []rootObject, counts string) string {
	keys := make([]string, 0, min(len(left), refusedShown))
	for _, o := range left[:min(len(left), refusedShown)] {
		keys = append(keys, "s3://"+bucket+"/"+o.key)
	}
	more := ""
	if n := len(left) - refusedShown; n > 0 {
		more = fmt.Sprintf(", and %d more", n)
	}
	stay := "They stay"
	if len(left) == 1 {
		stay = "It stays"
	}
	return fmt.Sprintf("This writer's role can't delete, by design, the %d %s (%s) %s stored under %s, which no "+
		"manifest names. %s billed%s; a role with s3:DeleteObject can delete %s: %s%s", len(left),
		plural(len(left), "object", "objects"), humanize.IBytes(uint64(heldBytes(left))), who, root, stay, counts,
		pronoun(len(left)), strings.Join(keys, ", "), more)
}

// pronoun is "it" for one object, "them" for any other count.
func pronoun(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// resumableState reports whether uploadID has a local resume state that a
// resume takes up: one that can be read and isn't marked completed (#1906).
// A completed cycle whose state couldn't be deleted is marked completed
// instead (#1438), and nothing resumes it.
func resumableState(uploadID string) bool {
	st, err := resume.LoadState(uploadID)
	return err == nil && st != nil && !st.IsComplete()
}

// missingObjects returns the keys, sorted, that stored doesn't hold.
func missingObjects(stored map[string]string, keys []string) []string {
	var gone []string
	for _, k := range keys {
		if _, ok := stored[k]; !ok {
			gone = append(gone, k)
		}
	}
	return gone
}

// rewriteLostCause is what rewriteLostWarning and prunedRewriteLostWarning
// say of r's version before why it was lost, for cachedParentCheck.cause.
func rewriteLostCause(r manifestcache.Rewrite, gone []string) string {
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, is "+
		"missing %d of the %d data objects it listed under its uploads/%s/ then (%s among them)", r.UploadID,
		r.At.UTC().Format(time.RFC3339), len(gone), len(r.Objects), r.UploadID, gone[0])
}

// rewriteLostWarning is the heartbeat warning of a cycle that uploads a full
// version because objects gone were listed under r's version, which this
// writer found rewritten and built on (checkRewrites). #1802: when r's
// version is an ancestor, not the version the cycle built on (ancestor),
// versions build on it, and a delete of it is refused, naming them, so the
// warning says what to do about them, and gives --allow-dependents only with
// what it does. It says to delete them the furthest down the chain first,
// not in the refusal's order, which is by upload ID (#1802 review round 2).
func rewriteLostWarning(p syncRunParams, r manifestcache.Rewrite, gone []string, ancestor bool) string {
	lost := &parentDataLostError{bucket: p.bucket, prefix: p.prefix, uploadID: r.UploadID}
	then := sentence(lost.ifInterrupted())
	if ancestor {
		then = fmt.Sprintf("If a delete of upload %[1]s was interrupted, `cargoship delete %[2]s` refuses while "+
			"versions build on upload %[1]s, and names them. They chain through its objects that are gone, so they "+
			"may not fully restore now, and this cycle's full version doesn't build on them. Check them (`cargoship "+
			"verify --deep`, or restore one), then delete those you don't need, the furthest down the chain first "+
			"(a delete refuses one another version builds on, and names it), and upload %[1]s last. Pass "+
			"--allow-dependents only once you accept that it makes each upload its refusal names unrestorable",
			r.UploadID, shellArg(lost.url()))
	}
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, is "+
		"missing %d of the %d data objects it listed under its uploads/%s/ then (%s among them). %s So does a "+
		"second `cargoship balance --execute` of it. The dataset in s3://%s/%s chains through it, and this writer "+
		"can't read its stored manifest to check, so this cycle uploads every file again as a full version of the "+
		"dataset instead of chaining to it. %s", r.UploadID, r.At.UTC().Format(time.RFC3339), len(gone),
		len(r.Objects), r.UploadID, gone[0], lostDataCauses, p.bucket, p.prefix, then)
}

// prunedRewriteLostWarning is rewriteLostWarning for r's version when its
// manifest is gone, as a `dataset prune` that compacts the version after it
// removes it, and the dataset still reads as many files from under it as
// when r was recorded (#1801), and no balance has run since (balancedSince,
// #1847 review round 2). No delete was interrupted there, since a delete
// removes the manifest last.
func prunedRewriteLostWarning(p syncRunParams, r manifestcache.Rewrite, gone []string) string {
	files := fmt.Sprintf("%d files", r.Files)
	if r.Files == 1 {
		files = "1 file"
	}
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, is "+
		"missing %d of the %d data objects it listed under its uploads/%s/ then (%s among them), and its manifest is "+
		"gone, as a `cargoship dataset prune` that compacts the version after it removes it. Each of those objects "+
		"held one of the %s the dataset read from under it then, and the dataset in s3://%s/%s still reads all of "+
		"them. A prune keeps every object that holds a file the dataset reads, and no version the dataset reads holds "+
		"a chunk a `cargoship balance --execute` stored since then that this writer hasn't recorded, as a balance "+
		"that moved them would, so these were lost: removed outside CargoShip, or expired by a lifecycle rule, "+
		"unless a `cargoship balance --execute` moved their files and this writer recorded its new chunks before "+
		"the objects were deleted. A cycle that ran while the balance was underway records them so, as does one "+
		"that ran before a vacated chunk the balance left in place was removed by hand, and then nothing was lost. "+
		"This writer can't read its manifests to check further, so this cycle uploads every file again as a full "+
		"version of the dataset instead of chaining to it", r.UploadID, r.At.UTC().Format(time.RFC3339), len(gone), len(r.Objects), r.UploadID,
		gone[0], files, p.bucket, p.prefix)
}

// balancedSince reports whether a `cargoship balance --execute` may have run
// since r's version was recorded (#1847 review round 2): whether a root the
// dataset reads, cached's own or one of reads (readUploads), holds a balance
// chunk that cached doesn't name, that no record of recorded lists, and that
// S3 listed as written at r.Listed or after (syncParent.balancedSince). A
// balance of a version that reads the pruned version's objects, as the
// version the prune compacted does, can move them into chunks under its own
// root and delete them, while the dataset still reads as many files from
// under the pruned version. A record without an S3 time, from a build before
// it kept one, counts every such chunk. Each root roots doesn't hold is
// listed.
//
// #1847 review round 3: a chunk a record lists, r's or another version's,
// was stored when that version was recorded, so it doesn't say a balance
// moved r's objects since. A balance of another version before the prune
// stores one a second or more after r's time, and that version is recorded
// with it; taken for a balance since, it hid a later loss of r's objects.
// A cycle that runs between a balance's write of its chunks and its delete
// of the ones it vacated records the new ones, so when the delete then
// removes one of r's, that is taken for a loss: a full version, the safe
// way to be wrong.
func balancedSince(ctx context.Context, p syncRunParams, cached *manifest.Manifest, reads map[string]bool,
	r manifestcache.Rewrite, recorded []manifestcache.Rewrite, roots map[string]*syncParent) (bool, error) {
	named := namedObjects(cached, p.prefix)
	for _, rr := range recorded {
		for _, k := range rr.Objects {
			named[k] = true
		}
	}
	ids := maps.Clone(reads)
	ids[cached.UploadID] = true
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		v := roots[id]
		if v == nil || v.modified == nil {
			objects, modified, err := uploadRootListing(ctx, p.s3Client, p.bucket, p.prefix, id)
			if err != nil {
				return false, err
			}
			v = &syncParent{bucket: p.bucket, prefix: p.prefix, uploadID: id, objects: objects, modified: modified}
		}
		if v.balancedSince(named, r.Listed) {
			return true, nil
		}
	}
	return false, nil
}

// emptiedByBalance splits gone, the versions the dataset as cached reads
// files from that hold nothing under their roots now (goneUploads), into
// those deleted, as `cargoship delete --allow-dependents` deletes one, and
// emptied: those rec, the cache entry, records as emptied by a balance, and
// those a balance since the entry may have emptied (#1861). A balance of a
// version that reads a pruned version's objects, as the version the prune
// compacted does, moves them into chunks under its own root and deletes
// them, so a pruned version whose every object it moved holds nothing, as a
// deleted one does, while the dataset restores. Its proof is a balance chunk
// stored since the entry that the entry doesn't name, under a root of the
// dataset, that its version's manifest follows (balanceProofSince). The
// chunks a rewrites record lists aren't counted out: the record's are listed
// as stored, and one stored since the entry is a balance since the entry,
// whichever version's record lists it.
//
// The entry records each version judged emptied (cacheEffective), so that it
// isn't judged again once the balance is older than the entry, or under a
// root the dataset no longer reads, and taken for a delete then. The cycle
// that judges one says so in its heartbeat, with the chunk it took for the
// proof (#1976 review M1): the judgment stands until a full version, or
// until the entry expires, and any balance since the entry stands the check
// down for every version gone, so a delete after one, before the next cycle,
// isn't seen otherwise. An entry without an S3 time, from a build before it
// kept one, keeps #1643's rule: as the judgment is kept, a balance it can't
// place in time would stand the check down for good.
//
// #1984: and only a version the entry records pruned (recordPruned) is
// taken for emptied. A balance never removes a manifest, so a version whose
// manifest a cycle since the entry's last record of it still listed was
// deleted, whatever balance ran since: a finished balance, or the chunk of
// an interrupted one a compaction whose check isn't recorded has its
// manifest after (#1976 review rounds 3 and 4), stood the check down for a
// `delete --allow-dependents` of it. Each version gone must be recorded so,
// or the cycle uploads a full version. It names as deleted only those that
// aren't when a balance since the entry may have emptied the others. An
// entry that records none, as one a build before this saves doesn't, takes
// every one for deleted.
func emptiedByBalance(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	parent *syncParent, gone []string) (deleted, emptied []string, note string, err error) {
	emptied = rec.Emptied
	for _, id := range gone {
		if !slices.Contains(rec.Emptied, id) {
			deleted = append(deleted, id)
		}
	}
	var unpruned []string
	for _, id := range deleted {
		if !slices.Contains(rec.Pruned, id) {
			unpruned = append(unpruned, id)
		}
	}
	if len(deleted) == 0 || rec.Listed.IsZero() || len(unpruned) == len(deleted) {
		return deleted, emptied, "", nil
	}
	proof, err := balanceProofSince(ctx, p, cached, rec, parent)
	switch {
	case err != nil || proof == "":
		return deleted, emptied, "", err
	case len(unpruned) > 0: // the cycle says which were deleted, not those the balance emptied
		return unpruned, emptied, "", nil
	}
	return nil, judgedEmptied(emptied, deleted), emptiedWarning(p, deleted, proof), nil
}

// balanceProofSince returns the first, by key, of the balance chunks that
// prove a balance since rec's entry (syncParent.balanceProof, since
// rec.Listed) under a root of cached, the dataset as the entry records it:
// one it reads files from, its own, or one of the chain rec records (#1976
// review L1), as a version a prune compacted, whose own files the dataset no
// longer reads, can hold the chunks a balance of it moved. It returns "" when
// none of those roots holds the backup a `dataset prune` keeps of a manifest
// it compacts (#1976 review M1): only a delete or a prune removes a version's
// manifest, and a prune that removed some keeps the backup, so without one
// the root is a delete's. Each root but the parent's is listed.
func balanceProofSince(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	parent *syncParent) (string, error) {
	named := namedObjects(cached, p.prefix)
	ids := readUploads(cached, p.prefix)
	ids[cached.UploadID] = true
	for _, id := range rec.Chain {
		ids[id] = true
	}
	compacted, proof := false, ""
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		v := parent
		if id != parent.uploadID || parent.modified == nil {
			objects, modified, err := uploadRootListing(ctx, p.s3Client, p.bucket, p.prefix, id)
			if err != nil {
				return "", err
			}
			v = &syncParent{bucket: p.bucket, prefix: p.prefix, uploadID: id, objects: objects, modified: modified}
		}
		compacted = compacted || v.holdsCompactionBackup()
		if k := v.balanceProof(named, rec.Listed); k != "" && (proof == "" || k < proof) {
			proof = k
		}
	}
	if !compacted {
		return "", nil
	}
	return proof, nil
}

// emptiedWarning is what the heartbeat says of ids, the versions a cycle
// judged emptied by the balance that stored proof (#1976 review M1, item 2):
// the writer can't tell such a balance from a delete since the entry, so the
// judgment is said once, where an operator who deleted one sees it. #2027:
// if one was, the way it names to a full version is removing the entry. It
// named a `cargoship sync --force`, whose full version restored, but which
// doesn't touch the agent's manifest cache, so the writer's cycles still
// built on the entry, through the deleted version.
func emptiedWarning(p syncRunParams, ids []string, proof string) string {
	what := fmt.Sprintf("%s, a version the dataset this source's manifest cache builds on reads files from, has "+
		"nothing left under its uploads/%s/", uploadList(ids), ids[0])
	it, was := "it", "it was"
	if len(ids) > 1 {
		what = fmt.Sprintf("%s, versions the dataset this source's manifest cache builds on reads files from, have "+
			"nothing left under their uploads/<id>/", uploadList(ids))
		it, was = "them", "they were"
	}
	return fmt.Sprintf("%s in s3://%s/%s, not even a manifest, as a `cargoship delete --allow-dependents` would leave "+
		"%s. But S3 lists s3://%s/%s, a chunk a `cargoship balance --execute` stored since this writer cached the dataset, "+
		"with its version's manifest written after it, and a `dataset prune` compacted the dataset, which leaves the "+
		"chunks of a version whose manifest it removes for a balance to move. So this cycle takes %s for emptied by "+
		"that balance, not deleted, and builds on the dataset as before, and it says so until a cycle with a change "+
		"records that. If %s deleted, the dataset as cached doesn't restore: check it with `cargoship verify "+
		"--deep`, run where its manifests can be read, and if it doesn't restore, %s", what, p.bucket, p.prefix, it,
		p.bucket, proof, it, was, removeCacheEntryFor(p, "make this writer's cycles build on one"))
}

// judgedEmptied is prev, the versions an entry records as judged emptied by
// a balance, with ids, judged so by this cycle (#1976 review N1). prev isn't
// changed.
func judgedEmptied(prev, ids []string) []string {
	return append(slices.Clone(prev), ids...)
}

// manifestListed returns the time S3 lists key, a manifest a cycle just
// stored, as written at (#1861): S3's clock, which a balance's chunks are
// listed by. It is zero when the listing fails or doesn't hold key, which
// leaves the next cycle on #1643's rule (emptiedByBalance).
func manifestListed(ctx context.Context, client s3ListObjectsAPI, bucket, key string) time.Time {
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(key),
		MaxKeys: aws.Int32(1)})
	if err != nil || len(out.Contents) == 0 || aws.ToString(out.Contents[0].Key) != key {
		return time.Time{}
	}
	return aws.ToTime(out.Contents[0].LastModified)
}

// goneUploads returns, sorted, the uploads other than cached's own that hold
// objects cached, the dataset as a manifest cache entry records it, reads, but
// that no longer hold any object under prefix (#1643): a version under the
// cached one, deleted with `delete --allow-dependents`. A write-only writer
// can't read its manifests, so it doesn't see that; it can list its own
// prefix, and a listing with a "/" delimiter of each of its uploads/ roots,
// current and pre-#1012, names every upload that still holds objects: two
// requests, and one more for each further 1000 uploads. A version whose files
// a later one all replaced holds none that cached reads, so its delete isn't
// seen in gone. It is in unchained (#2012): rec, the cache entry, records the
// versions cached's dataset chains through, and a restore reads the manifest
// of each (unchainedVersions). Nor is a delete of one interrupted before its
// manifest, whose root still holds that (#1643 review); a delete of a version
// others build on starts only with --allow-dependents, which says they break.
//
// err is the failure of the listing of the roots. One of the listings the
// chain takes is links.err, so a denial of it leaves gone standing (#2016
// review, item 5). records are what the writer recorded of the versions it
// found rewritten (rewriteRecords), for the chain's (#2051).
func goneUploads(ctx context.Context, client s3ListHeadAPI, bucket, prefix string, cached *manifest.Manifest,
	rec manifestcache.Recorded, records map[string]manifestcache.Rewrite) (gone []string, links chainLinks, err error) {
	lps := manifest.UploadsPrefixes(prefix)
	present := make(map[string]bool)
	for _, lp := range lps {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(lp), Delimiter: aws.String("/")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, chainLinks{}, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, cp := range page.CommonPrefixes {
				present[strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), lp), "/")] = true
			}
		}
	}
	reads := readUploads(cached, prefix)
	for id := range reads {
		if id != cached.UploadID && !present[id] {
			gone = append(gone, id)
		}
	}
	sort.Strings(gone)
	return gone, unchainedVersions(ctx, client, bucket, prefix, cached, rec, records, present, reads), nil
}

// s3ListHeadAPI is what the chain check calls: it lists the roots of the
// chain's versions, and HEADs a manifest a listing gave no ETag of (#2070).
type s3ListHeadAPI interface {
	s3ListObjectsAPI
	objectHeader
}

// chainLinks is what unchainedVersions found of the chain a cache entry
// records (#2012).
type chainLinks struct {
	// unchained are the versions of it a restore reads that are gone,
	// sorted.
	unchained []string
	// cut is the chain as a `dataset prune` that compacted a version of it
	// left it, up to that version, for the entry to record in place of the
	// one it records (#2016 review, item 1); nil when none was found.
	cut []string
	// compacted is that version, and stamp its manifest object as listed,
	// the compaction's, for the entry to record as its stamp (#2078).
	compacted string
	stamp     manifest.ObjectStamp
	// err is the failure of a listing of a version's roots.
	err error
	// untold is the version a record marks compacted (Rewrite.Compacted)
	// that would have explained unchained, but whose manifest at
	// untoldKey can't be told from the one recorded (#2070), and untoldWhy
	// says why; "" when there is none.
	untold, untoldKey, untoldWhy string
}

// unchainedVersions returns, sorted, the versions of rec.Chain, the chain the
// cache entry records of cached's dataset, newest first, whose manifest a
// restore of cached reads but that are gone (#2012): a version a later one
// all replaced, deleted with `delete --allow-dependents`. A write-only
// writer can't read the manifests to see that. present are the uploads that
// hold any object, by goneUploads' listing, and reads those cached reads
// files from, which goneUploads judges.
//
// A `dataset prune` that compacts a version removes the manifests of the
// versions before it, and those it reads nothing of entirely. That is no
// delete: the compacted version builds on nothing. A version the chain
// records that holds no object is taken for a delete only when no version
// newer than it was compacted, as the expired entry's check judges one
// (expiredListing.throughCompaction): from the version after it toward the
// newest, each one's manifests are listed, to the first that has one, and
// between them every version is one with no manifest, which a restore needs
// too. Only those are named. The listing is of what each root holds directly,
// with a "/" delimiter, so a request a root, however many chunks the version
// holds. A cycle whose chain is whole lists nothing more. Once a delete has
// removed a version of it, each cycle does, until a full version starts the
// chain again. Once a prune has, the chain up to the version it compacted is
// returned as cut, for the entry to record, so the cycles after list nothing
// more (#2016 review, item 1). An entry that records no chain, as one written
// before v0.52.0 doesn't, is checkCachedParent's (readEntryChain).
//
// #2051: a compaction is judged by records too, what the writer recorded of
// the versions it found rewritten, as the expiry check judges it (#2005
// review F2). A `cargoship balance --execute` of a version, recorded by a
// cycle within the entry's age, leaves the entry's stamp of its manifest
// from before the balance. The backup a prune's compaction of it leaves is
// then the balance's manifest, which only the record lists, so by the
// stamps alone the chain check saw no compaction, took the versions the
// prune removed for deleted, and uploaded a full version. A version a record
// marks compacted (Rewrite.Compacted) explains the versions before it only
// while each final manifest listed of it is one the record lists, by ETag
// (#2054 review): checkRewrites holds only the parent's manifest to its
// record, and the expiry's, so the mark of a version below the parent would
// vouch for a manifest stored over the compaction since, its backup kept,
// as prune's failed undo or a put-back of the backup leaves it, which builds
// on the versions the prune removed. The check fails closed on it.
//
// #2070: by ETag, the listing's or a HEAD's (expiredListing.headRecorded).
// On a store whose listings give no ETags, the manifests listed were each
// "", which matched a record made of such a listing, and a record made
// while the listings gave ETags held none of them: the compaction was found
// gone, and a full version uploaded. Of a manifest a HEAD can't give the
// ETag of either, the size tells another from the one recorded, and one of
// the size recorded can't be told from it, so the check fails closed, and
// says why (chainLinks.untold).
//
// #2078: the cut carries the compacted version's manifest as listed, the
// compaction, for the entry to record as its stamp. The cut was recorded with
// the entry's stamp of it, from before the prune: the manifest the prune
// backed up, which a put-back of the backup is, so an expiry took the
// put-back for the manifest stamped, and refreshed a dataset that didn't
// restore. On a store whose listings give no ETags, the stamp holds the ETag
// a HEAD gives, where the role may make one (headStamped): with the
// listing's "", every expiry after a cut couldn't tell the manifest from
// the one stamped, and uploaded a full version (#2079, #2073 review I4).
func unchainedVersions(ctx context.Context, client s3ListHeadAPI, bucket, prefix string, cached *manifest.Manifest,
	rec manifestcache.Recorded, records map[string]manifestcache.Rewrite, present, reads map[string]bool) chainLinks {
	chain := rec.Chain
	if len(chain) < 2 || chain[0] != cached.UploadID {
		return chainLinks{}
	}
	newest := slices.IndexFunc(chain[1:], func(id string) bool { return !present[id] && !reads[id] })
	if newest < 0 {
		return chainLinks{}
	}
	newest++
	l := newChainListing()
	unchained := []string{chain[newest]}
	for i := newest - 1; i >= 0; i-- {
		if err := listVersionManifests(ctx, client, bucket, prefix, chain[i], l); err != nil {
			return chainLinks{err: err}
		}
		if l.manifests[chain[i]] || i == 0 {
			break
		}
		unchained = append(unchained, chain[i])
	}
	if err := l.headRecorded(ctx, client, bucket, records); err != nil {
		return chainLinks{err: err}
	}
	// judged is set when the version's manifest is the compaction, of the
	// manifest stamped or recorded. A version a record marks compacted is
	// returned unjudged, whatever its manifest is: the expiry check holds it
	// to the record, and so does this, before the mark explains the versions
	// before it (#2054 review).
	through, compacted, judged := l.throughCompaction(chain, rec.Stamps, records)
	var links chainLinks
	if compacted != "" {
		switch held := l.heldToRecord(compacted, records[compacted]); {
		case judged, held == sameManifest:
			if err := l.headStamped(ctx, client, bucket, []string{compacted}, rec.Stamps); err != nil {
				return chainLinks{err: err}
			}
			return chainLinks{cut: through, compacted: compacted, stamp: l.stamps([]string{compacted}, rec.Stamps)[compacted]}
		case held == untoldManifest:
			links.untold = compacted
			links.untoldKey, links.untoldWhy = l.untoldKey(compacted, records[compacted])
		}
	}
	sort.Strings(unchained)
	links.unchained = unchained
	return links
}

// newChainListing returns an empty listing for listVersionManifests to fill.
// A HEAD of one of its manifests that shows it rewritten since the listing
// is refused (headSinceListing, #2083 review L1).
func newChainListing() *expiredListing {
	return &expiredListing{manifests: make(map[string]bool), compacted: make(map[string]bool),
		objects: make(map[string]manifest.ObjectStamp), finals: make(map[string][]string)}
}

// readChain is the chain of a cache entry's version as readEntryChain read
// it from S3.
type readChain struct {
	// chain is the versions a restore reads, newest first, and stamps the
	// object each one's manifest was read from, as listed, when the chain
	// was read whole.
	chain  []string
	stamps map[string]manifest.ObjectStamp
	// gone is the version whose manifest isn't stored, which ended the
	// read; "" when none did.
	gone string
	// unread is the read S3 or KMS refused, when the chain couldn't be read.
	unread error
}

// readEntryChain reads the chain of cached, the version a cache entry that
// records no chain describes, as a restore reads it, for the cycle to check
// and record (#2016 review, item 2): cached's manifest, then each version's
// previous one (manifest.ResolveChain), as walkExpiredChain reads an
// expired entry's. A version `dataset prune` compacted builds on nothing, so
// it ends the chain. A manifest that isn't stored is gone, as is one whose
// read S3 refuses and that a listing of its version's roots doesn't find: a
// read tries each name a manifest may have, and S3 refuses a role one it may
// not read, as the pre-#1012 location of a write-only one's, whether or not
// it is there (revalidateExpired). A read refused of a manifest that is
// stored, as a write-only role's of any is, or KMS's of an encrypted one, is
// unread. Of a chain read whole, each version's roots are listed, two
// requests a version, once, for the stamps the entry records of it (#1830).
// Any other failure is returned.
func readEntryChain(ctx context.Context, p syncRunParams, cached *manifest.Manifest) (readChain, error) {
	store := syncManifestStore{s3: p.s3Client, kms: p.enc.kmsClient, bucket: p.bucket, prefix: p.prefix}
	srcs := make(map[string]manifest.ManifestSource)
	fetch := store.sourcedFetcher(cached, srcs)
	var c readChain
	var last string
	read := func(ctx context.Context, id string) (*manifest.Manifest, error) {
		last = id
		m, err := fetch(ctx, id)
		if err == nil && m != nil {
			c.chain = append(c.chain, id)
		}
		return m, err
	}
	head, err := read(ctx, cached.UploadID)
	if err == nil {
		_, err = manifest.ResolveChain(ctx, head, read)
	}
	l := newChainListing()
	switch {
	case err == nil:
	case last == cached.UploadID && isAccessDenied(err):
		return readChain{unread: err}, nil
	case last != cached.UploadID && manifest.IsNotFound(err):
		return readChain{gone: last}, nil
	case last != cached.UploadID && isAccessDenied(err):
		if lerr := listVersionManifests(ctx, p.s3Client, p.bucket, p.prefix, last, l); lerr != nil {
			return readChain{}, lerr
		}
		if !l.manifests[last] {
			return readChain{gone: last}, nil
		}
		return readChain{unread: err}, nil
	default:
		return readChain{}, err
	}
	readFrom := make(map[string]manifest.ObjectStamp, len(c.chain))
	for _, id := range c.chain {
		switch err := listVersionManifests(ctx, p.s3Client, p.bucket, p.prefix, id, l); {
		case isAccessDenied(err):
			return c, nil // the chain, with no stamps: a role that reads its manifests uses none
		case err != nil:
			return readChain{}, err
		}
		readFrom[id] = manifest.ObjectStamp{Key: srcs[id].Key}
	}
	c.stamps = l.stamps(c.chain, readFrom)
	return c, nil
}

// fullVersionInstead is the check of a cycle that uploads a full version of
// the dataset because of cause, a clause, instead of building on the cache.
func fullVersionInstead(cause string) *cachedParentCheck {
	return &cachedParentCheck{gone: true, cause: cause, warning: cause + ". This cycle uploads every file again as " +
		"a full version of the dataset instead of chaining to it"}
}

// checkEntryChain judges the chain of cached's dataset, the versions a
// restore of it reads (#2012): as the cache entry records it, in rec, by
// links, what goneUploads found of it, or, when the entry records none, as
// readEntryChain reads it from S3 (#2016 review, item 2). It returns the
// check of a cycle that uploads a full version instead, when a version of
// the chain is gone, or a warning for the heartbeat, or a note, or none. A
// listing of the chain S3 denies warns, as a denied listing of the roots
// does; any other failure is returned.
//
// A writer that can't read its manifests can't find the chain of an entry
// that records none, which every entry written before v0.52.0 is, so that
// is a note, not a warning (#2012 issuecomment-7508452904): a warning on
// every cycle of every such writer, until its entry expires, would teach
// its operators to ignore the heartbeat's warnings. The note gives the
// date, after which the cycle uploads a full version, which records a
// chain, and the way to a full version before then, should a version the
// chain runs through be deleted: removing the entry (removeCacheEntryFor),
// since this writer's cycles don't build on a `cargoship sync --force`
// (#2016 review, round 3). The entry records the refusal (ChainUnread), so
// the cycles after don't ask again for the same version, a refused read of
// each name the manifest may have (#2016 review, N2).
//
// It records the chain the entry is to record, keeping the time it was
// cached (manifestcache.Store.RecordChain), except in a dry run: the chain
// as a `dataset prune` left it once it compacted a version of it (links.cut,
// #2016 review, item 1), or the chain read from S3. A failure to record it
// warns: the next cycle finds it again. #2078: a cut records the compacted
// version's stamp as listed, the compaction's, and the version as the one
// the chain ends at compacted (manifestcache.CompactedAt), which each cycle
// after holds to that stamp (checkCutCompaction).
func checkEntryChain(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	links chainLinks) (full *cachedParentCheck, warning, note string, err error) {
	record, stamps := links.cut, rec.Stamps
	var opts []manifestcache.ChainOption
	if links.compacted != "" {
		stamps = maps.Clone(stamps)
		if stamps == nil {
			stamps = make(map[string]manifest.ObjectStamp, 1)
		}
		if links.stamp.Key != "" {
			stamps[links.compacted] = links.stamp
		}
		opts = append(opts, manifestcache.CompactedAt(links.compacted))
	}
	switch {
	case isAccessDenied(links.err):
		return nil, fmt.Sprintf("can't confirm that the versions upload %s, the version this cycle builds on, chains "+
			"through are still in s3://%s/%s: listing the uploads/<id>/ of one was denied (%v). A delete of one isn't "+
			"seen, and the next version would chain to it and not restore. Give this writer's role the policy "+
			"`cargoship ghostship iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its "+
			"own prefix", cached.UploadID, p.bucket, p.prefix, links.err), "", nil
	case links.err != nil:
		return nil, "", "", fmt.Errorf("check the versions upload %s chains through: %w", cached.UploadID, links.err)
	case len(links.unchained) > 0:
		// #2016 review, item 4: a `cargoship balance --execute` this
		// writer didn't record, then a prune, leaves the same listing.
		cause := fmt.Sprintf("upload %s, the version this source's manifest cache builds on, chains through %s, "+
			"which %s no longer in s3://%s/%s, and no compaction this writer can tell from a listing explains it (a "+
			"`cargoship delete --allow-dependents` of a version others build on leaves this, as does a `dataset "+
			"prune` after a `cargoship balance --execute` this writer didn't record), so the dataset as cached may "+
			"not restore", cached.UploadID, uploadList(links.unchained), isAre(len(links.unchained)), p.bucket, p.prefix)
		if links.untold == "" {
			return fullVersionInstead(cause), "", "", nil
		}
		// #2070
		full := fullVersionInstead(cause + fmt.Sprintf(". Upload %s, which this writer recorded as compacted by a "+
			"`dataset prune`, would explain it, but this writer can't tell its manifest at %s from one written over "+
			"the compaction: %s, and its size doesn't tell them apart", links.untold, links.untoldKey, links.untoldWhy))
		full.warning += ". " + etaglessAdvice
		return full, "", "", nil
	case len(rec.Chain) == 0 && rec.ChainUnread != "":
		// The entry's version, whose chain a read was refused: not again.
		return nil, "", chainlessNote(p, cached, rec.ChainUnread), nil
	case len(rec.Chain) == 0 || rec.Chain[0] != cached.UploadID:
		c, err := readEntryChain(ctx, p, cached)
		switch {
		case err != nil:
			return nil, "", "", fmt.Errorf("read the versions upload %s chains through: %w", cached.UploadID, err)
		case c.gone != "":
			return fullVersionInstead(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, "+
				"chains through upload %s, whose manifest is no longer in s3://%s/%s (deleted, as `cargoship delete "+
				"--allow-dependents` deletes a version others build on), so the dataset as cached doesn't restore",
				cached.UploadID, c.gone, p.bucket, p.prefix)), "", "", nil
		case c.unread != nil:
			note := chainlessNote(p, cached, c.unread.Error())
			if p.dryRun {
				return nil, "", note, nil
			}
			if err := p.manifestCache.RecordChainUnread(cacheKeyFor(p), cached.UploadID, c.unread.Error()); err != nil {
				return nil, fmt.Sprintf("couldn't record in this source's manifest cache entry that the chain upload %s "+
					"runs through can't be read (%v), so the next cycle asks again", cached.UploadID, err), note, nil
			}
			return nil, "", note, nil
		}
		record, stamps = c.chain, c.stamps
	}
	if len(record) == 0 || p.dryRun {
		return nil, "", "", nil
	}
	if err := p.manifestCache.RecordChain(cacheKeyFor(p), cached.UploadID, record, stamps, opts...); err != nil {
		return nil, fmt.Sprintf("the chain of versions upload %s, the version this cycle builds on, runs through "+
			"couldn't be recorded in this source's manifest cache entry (%v), so the next cycle finds it again",
			cached.UploadID, err), "", nil
	}
	return nil, "", "", nil
}

// checkCutCompaction holds the version the chain of cached's dataset ends
// at, when the cache entry records it as one a `dataset prune` compacted
// (Recorded.Compacted), to the entry's stamp of its manifest, the compaction's
// as the cycle that cut the chain there listed it (#2078). The chain ends
// there because the compaction builds on nothing, and once it is cut there
// the chain check (unchainedVersions) lists nothing of it. A manifest written
// over the compaction since, as a put-back of the backup the prune keeps
// beside it (prune's failed undo leaves one) is, builds on the versions the
// prune removed, which the chain no longer names: the cycles built on a
// dataset that didn't restore ("fetch ancestor … NoSuchKey"), with no
// warning, until an expiry, and the expiry, given the stamp a cut recorded
// before #2078, the manifest the prune backed up, took a put-back of the
// backup for the manifest stamped, and refreshed. It returns the check of a
// cycle that uploads a full version instead, or a warning when S3 denies the
// listing.
//
// #2083 review, M1: a version with no final manifest listed is left to the
// checks before this one, goneUploads' and the chain check's, as before
// #2078. A later prune that compacts a newer version leaves that, the
// compacted one's backup kept, and the dataset restores from the newer
// compaction: it was a full version, and a warning that the manifest had been
// written over, after every routine prune. The entry still records the
// version compacted, so a manifest stored at its key after is held to the
// stamp, until a cut or an expiry records the newer compaction.
//
// #2083 review, L-a: the stamp, whatever record of the version as rewritten
// is held. A record made before the prune lists the manifest the prune
// backed up, so it would vouch for a put-back of the backup. Of the parent,
// cached's own version, the cycle's listing of it (parent) is used, unless it
// was found rewritten (rewritten): checkRewrites then holds it to its record,
// and judges a `cargoship balance --execute` that rewrote it, which the stamp
// doesn't tell from a manifest written over. Of a version below it, the
// listing the cycle made of it is used, when re-validation found it
// rewritten (found); or else, when checkRewrites lists it, as a version
// recorded rewritten that the dataset reads, that listing, made here and
// returned (listed) for checkRewrites to use, so the cycle lists it once
// (#2083 review, L-b); or else a listing of the root its stamp's key is
// under, one request a cycle. An entry that doesn't record the version
// compacted, as one written before #2078 or saved again by a build before it
// doesn't, is checked as before.
//
// #2083 review, I2: the stamp holds only while no other final manifest of
// the version is listed at a key a read tries before the stamp's (readFirst),
// as the encrypted names are: a read resolves the version by that one. The
// record's rule held every manifest listed to it, which the stamp alone
// dropped. Of a version listed by the stamp's root alone, a manifest under
// its other root isn't seen.
//
// #2079: on a store whose listings give no ETags, the manifest is compared
// with the stamp by the ETag a HEAD of the snapshot gave (manifestETag), of
// the parent and of a version re-validation found rewritten, and, where
// there is none, by size alone (matchManifest): one that can't be told from
// the stamp is held to it. The cut records the ETag a HEAD gives where the
// role may make one (unchainedVersions), and the listing's is "", so taking
// one that can't be told for another made the cycle after every cut a full
// version on such a store. A manifest of the compaction's size written over
// it isn't seen there, as for the write (syncParent.sizeHeadless).
func checkCutCompaction(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	records map[string]manifestcache.Rewrite, cp cachedParentCheck, found []*syncParent) (full *cachedParentCheck,
	warning string, listed *syncParent, err error) {
	id, n := rec.Compacted, len(rec.Chain)
	st, stamped := rec.Stamps[id]
	if id == "" || !stamped || n == 0 || rec.Chain[0] != cached.UploadID || rec.Chain[n-1] != id {
		return nil, "", nil, nil
	}
	failed := func(err error) (*cachedParentCheck, string, *syncParent, error) {
		if isAccessDenied(err) {
			return nil, fmt.Sprintf("can't confirm that upload %s, the version the chain of upload %s, the version "+
				"this cycle builds on, ends at, as a `dataset prune` compacted it, still holds the compaction: listing "+
				"its uploads/%s/ was denied (%v). A manifest written over the compaction isn't seen, and the next "+
				"version would chain to it and not restore. Give this writer's role the policy `cargoship ghostship "+
				"iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its own prefix", id,
				cached.UploadID, id, err), nil, nil
		}
		return nil, "", nil, fmt.Errorf("check upload %s, the version the chain of upload %s ends at: %w", id,
			cached.UploadID, err)
	}
	_, recorded := records[id]
	var objects map[string]string
	var sizes map[string]int64
	var v *syncParent // the version as a snapshot lists it, whose HEADs give the ETags it listed none for
	if i := slices.IndexFunc(found, func(f *syncParent) bool { return f.uploadID == id }); i >= 0 {
		v = found[i]
	}
	switch {
	case id == cached.UploadID:
		if cp.rewritten {
			return nil, "", nil, nil
		}
		v = cp.parent
	case v != nil:
	case recorded && readUploads(cached, p.prefix)[id]:
		o, m, s, err := uploadRootListingSized(ctx, p.s3Client, p.bucket, p.prefix, id)
		if err != nil {
			return failed(err)
		}
		listed = &syncParent{bucket: p.bucket, prefix: p.prefix, uploadID: id, objects: o, modified: m, sizes: s}
		v = listed
	default:
		roots := uploadRoots(p.prefix, id)
		if root := st.Key[:strings.LastIndex(st.Key, "/")+1]; slices.Contains(roots, root) {
			roots = []string{root}
		}
		l := newChainListing()
		for _, root := range roots {
			if err := listRootManifests(ctx, p.s3Client, p.bucket, root, id, l); err != nil {
				return failed(err)
			}
		}
		objects, sizes = make(map[string]string, len(l.objects)), make(map[string]int64, len(l.objects))
		for k, o := range l.objects {
			objects[k], sizes[k] = o.ETag, o.Size
		}
	}
	etag := objects[st.Key]
	if v != nil {
		objects, sizes, etag = v.objects, v.sizes, v.manifestETag(st.Key)
	}
	_, at := objects[st.Key]
	size, sized := sizes[st.Key]
	switch {
	case !hasFinalManifest(objects):
		return nil, "", listed, nil
	case at && matchManifest(etag, size, sized, st.ETag, st.Size, true) != otherManifest &&
		readFirst(p.prefix, id, st.Key, objects) == "":
		return nil, "", listed, nil
	}
	what := fmt.Sprintf("upload %s, the version the chain of upload %s, the version this source's manifest cache "+
		"builds on, ends at", id, cached.UploadID)
	if id == cached.UploadID {
		what = fmt.Sprintf("upload %s, the version this source's manifest cache builds on", id)
	}
	return fullVersionInstead(fmt.Sprintf("%s, as a `dataset prune` compacted it, no longer holds the manifest this "+
		"writer recorded of the compaction: in s3://%s/%s, the manifest at its key is another object, by size or "+
		"ETag, or another manifest of the version is stored at a key a restore reads before it, or in its place. A "+
		"put-back of the %s backup the prune keeps beside the compaction leaves the first, and builds on the "+
		"versions the prune removed, so the dataset as cached may not restore", what, p.bucket, p.prefix,
		preCompactBackupSuffix)), "", nil, nil
}

// readFirst returns the first key objects, listed under upload id, holds a
// final manifest at that a read of the version tries before key, the one its
// stamp records, in manifest.ManifestReadOrder, the encrypted names first; ""
// when there is none, or when a read doesn't try key (#2083 review, I2). A read
// resolves the version by that manifest, not the one stamped (#1967), so the
// stamp holds only while there is none. A key under a root objects wasn't
// listed from isn't seen.
func readFirst(prefix, id, key string, objects map[string]string) string {
	order := manifest.ManifestReadOrder(prefix, id)
	for _, k := range order[:max(slices.Index(order, key), 0)] {
		if _, ok := objects[k]; ok {
			return k
		}
	}
	return ""
}

// chainlessNote is checkEntryChain's note for a writer that can't read its
// manifests, unread says why, whose cache entry, for cached, records no
// chain. It gives the date the entry expires, by the time it was cached,
// or, when that can't be read, its age limit, and the way to a full version
// before then, which starts a new dataset, should a version the chain runs
// through be deleted (#2016 review, round 3). It named a `cargoship sync
// --force`, which this writer's cycles don't build on.
func chainlessNote(p syncRunParams, cached *manifest.Manifest, unread string) string {
	maxAge := p.manifestCacheMaxAge
	if maxAge <= 0 {
		maxAge = manifestcache.DefaultMaxAge
	}
	expires := fmt.Sprintf("%d days after it was cached", int(maxAge.Hours()/24))
	if at, err := p.manifestCache.CachedAt(cacheKeyFor(p)); err == nil {
		expires = "on " + at.Add(maxAge).UTC().Format("2006-01-02")
	}
	return fmt.Sprintf("this source's manifest cache entry, as of upload %s, was written before v0.52.0 and records "+
		"no chain of the versions its dataset runs through, and this writer can't read their manifests to find it "+
		"(%s). So a delete of a version the chain runs through but the dataset reads no file from, as `cargoship "+
		"delete --allow-dependents` deletes one, isn't seen, and a version built on the entry records no chain "+
		"either. The entry expires %s, and the cycle after that uploads a full version in the same dataset, which "+
		"records a chain. Nothing needs doing before then unless a version the chain runs through is deleted. If "+
		"one is, %s", cached.UploadID, unread, expires, removeCacheEntryFor(p, "make this writer's cycles build on one"))
}

// listVersionManifests notes in l what upload id's roots, current and
// pre-#1012, hold directly: its final manifests, and the backup a `dataset
// prune` keeps of one it compacts, as listExpired notes them (#2012).
func listVersionManifests(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, id string, l *expiredListing) error {
	for _, root := range uploadRoots(prefix, id) {
		if err := listRootManifests(ctx, client, bucket, root, id, l); err != nil {
			return err
		}
	}
	return nil
}

// listRootManifests is listVersionManifests of root, one of upload id's
// roots, alone.
func listRootManifests(ctx context.Context, client s3ListObjectsAPI, bucket, root, id string, l *expiredListing) error {
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(root), Delimiter: aws.String("/")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		for _, o := range page.Contents {
			l.note(id, strings.TrimPrefix(aws.ToString(o.Key), root), o)
		}
	}
	return nil
}

// note records o, an object listed under a root of upload id as name, in l:
// a final manifest, with the time the listing gave it as last modified, so a
// HEAD after can be checked against it (headSinceListing), or the backup a
// `dataset prune` keeps of one it compacts. Any other object is left out.
func (l *expiredListing) note(id, name string, o types.Object) {
	k := aws.ToString(o.Key)
	stamp := manifest.ObjectStamp{Key: k, Size: aws.ToInt64(o.Size), ETag: aws.ToString(o.ETag)}
	if isFinalManifestName(name) {
		l.manifests[id] = true
		l.objects[k] = stamp
		l.finals[id] = append(l.finals[id], k)
		if o.LastModified != nil {
			if l.modified == nil {
				l.modified = make(map[string]time.Time)
			}
			l.modified[k] = *o.LastModified
		}
	} else if base, bak := strings.CutSuffix(name, preCompactBackupSuffix); bak && isFinalManifestName(base) {
		l.compacted[id] = true
		l.objects[k] = stamp
	}
}

// expiredCheck is what a cycle found when it couldn't re-validate its
// expired manifest cache entry (#1757), for the warning of the full version
// it uploads instead. The zero value is an entry re-validated, or none.
type expiredCheck struct {
	entry   *manifest.Manifest // the expired entry; nil when there is nothing to say
	named   int                // how many data objects it names
	missing []string           // those listed nowhere, and not rewritten, sorted
	gone    []string           // versions a restore of it reads whose manifest is gone, sorted
	denied  error              // the listing S3 denied
	// unread is the read S3 or KMS denied of the manifests of an entry that
	// records no chain, which can't then be judged (#1757 round 2).
	unread error
	// replaced are the versions a restore of it reads whose manifest isn't
	// the object the entry records, by key, size and ETag, sorted (#1830).
	replaced []string
	// unstamped are those whose manifest object it records none of, sorted.
	unstamped []string
	// unjudged are the versions whose missing data objects can't be judged a
	// balance's rewrite, because their manifest is gone too, sorted (#1830).
	unjudged []string
	// untold are the versions found rewritten whose manifest can't be told
	// from the one their record lists, for want of an ETag, sorted (#2070),
	// and those whose manifest can't be told from the one the entry stamps
	// of it (#2075).
	untold []string
}

// revalidateExpired checks prev.expired, the manifest cache entry Load
// refused only for its age, against what is stored (#1757). The entry
// expires because the cache can't see a version's objects deleted, expired
// by a lifecycle rule or lost, and the full version every expiry uploaded
// instead left out every file deleted locally since the one before, which a
// writer without track_deletes is configured to keep: once `dataset prune`
// removed the older versions, the backup no longer held them.
//
// The entry is refreshed (except in a dry run), and the cycle diffs against
// it from the cache, as before it expired, when both of these hold:
//
//   - Every data object it names is listed, at its key or one of its
//     alternates, by one flat listing of the writer's uploads/ roots, current
//     and pre-#1012 (listExpired). Keys are matched, not sizes. A version
//     whose objects are gone because `cargoship balance --execute` rewrote it
//     counts as stored, judged as checkCachedParent judges the parent (round
//     2, rewrittenOrLost), and is recorded (checkRewrites).
//   - The chain a restore of its version reads is stored (round 2). When the
//     manifests can be read, it is walked as a restore walks it
//     (walkExpiredChain), so a version a prune compacted ends it, and the
//     versions it pruned aren't needed. When they can't, the chain the entry
//     records is judged from the listing, up to its first compacted version
//     (expiredListing.throughCompaction), and each version's manifest must be
//     listed as the object the entry records of it, by key, size and ETag
//     (#1830), unless a compaction rewrote it, or a balance whose chunks
//     stand in for data the entry names did, and no manifest was written
//     over the one recorded of it since (#1859). The manifests of a version a
//     record marks compacted are held to that record (#2077 review M1). A
//     manifest that isn't the one recorded beside every data object the
//     entry names is replaced, whatever balance chunks are beside it. An
//     entry that records no chain can't be judged, nor can one with no
//     record of a manifest it can't read, and gets a full version. On a
//     store whose listings give no ETags, the ETag of each manifest is a
//     HEAD's, where the role may make one (headStamped, #2075), and one that
//     can't be told from the one recorded, of its size with no ETag, gets a
//     full version that says so.
//
// Otherwise, or when S3 denies the listing, the cycle uploads the full
// version it always did, and expiredCheck.warning says why and what that
// version leaves out. Any other failure to list or read fails the cycle, as
// a failure to list the parent does, and so does a HEAD that shows a manifest
// rewritten since the listing (headSinceListing, #2083 review L1).
func revalidateExpired(ctx context.Context, p syncRunParams, store syncManifestStore,
	prev previousManifestResolution) (previousManifestResolution, expiredCheck, error) {
	entry := prev.expired
	fail := func(err error) (previousManifestResolution, expiredCheck, error) {
		return prev, expiredCheck{}, fmt.Errorf("check the expired manifest cache entry for upload %s against s3://%s/%s: %w",
			entry.UploadID, p.bucket, p.prefix, err)
	}
	chk := expiredCheck{entry: entry}
	walk, err := walkExpiredChain(ctx, store, entry)
	if err != nil {
		return fail(err)
	}
	chain := walk.chain
	if walk.denied != nil {
		chain = append(append(slices.Clone(prev.expiredChain), walk.chain...), walk.deniedAt)
	}
	listed, err := listExpired(ctx, p.s3Client, p.bucket, p.prefix, entry, chain)
	switch {
	case isAccessDenied(err):
		chk.denied = err
		return prev, chk, nil
	case err != nil:
		return fail(err)
	}
	records := rewriteRecords(p)
	var compacted string
	var judged bool // compacted is a compaction of the manifest stamped or recorded
	switch {
	case walk.denied == nil:
	case !listed.manifests[walk.deniedAt]:
		// The read refused was of a manifest that isn't stored. A read tries
		// each name a manifest may have, and S3 refuses a role one it may
		// not read, as the pre-#1012 "//" location of a write-only one's,
		// whether or not it is there. A restore needs it, so the walk ends
		// there.
		chain, walk.gone = walk.chain, walk.deniedAt
	case len(prev.expiredChain) == 0:
		chk.unread = walk.denied
		return prev, chk, nil
	default:
		if err := listed.headRecorded(ctx, p.s3Client, p.bucket, records); err != nil { // #2070
			return fail(err)
		}
		if err := listed.headStamped(ctx, p.s3Client, p.bucket, prev.expiredChain, prev.expiredStamps); err != nil { // #2075
			return fail(err)
		}
		chain, compacted, judged = listed.throughCompaction(prev.expiredChain, prev.expiredStamps, records)
	}
	chk.named = listed.named
	chk.gone = listed.goneManifests(chain)
	if walk.gone != "" && !slices.Contains(chk.gone, walk.gone) {
		chk.gone = append(chk.gone, walk.gone)
		sort.Strings(chk.gone)
	}
	var found []*syncParent
	if chk.missing, chk.unjudged, found, err = rewrittenOrLost(ctx, p, entry, listed.missing,
		recordedObjects(records)); err != nil {
		return fail(err)
	}
	if walk.denied != nil {
		// #1830: what the walk didn't read is judged from the listing, so a
		// manifest replaced in place must show. One a compaction rewrote is as
		// it stands now, and so is one a balance rewrote: rewrittenOrLost
		// found the balance's chunks in place of data the entry names.
		rewrote := map[string]bool{compacted: true}
		for _, id := range walk.chain {
			rewrote[id] = true
		}
		// #1859: but those chunks stand in for that data at every expiry
		// after, so a manifest written over the balance's went unchecked.
		// One that isn't the manifest the record of the version lists, with
		// no balance since, is replaced: the stamps may still be those of the
		// manifest before the balance, as when a cycle within the entry's age
		// recorded the version, and that manifest may be what was put back.
		named := recordedNamed(entry, p.prefix, records)
		var since []string
		for _, v := range found {
			switch r, ok := records[v.uploadID]; {
			case !ok:
				// Found rewritten by this cycle: rewrittenOrLost judged the
				// balance, and checkRewrites records it, with its manifests.
				rewrote[v.uploadID] = true
			case len(r.Manifests) == 0:
				// #1859: a record that lists no manifest, as a v0.52.0 build
				// before #1859 writes it, can't say which manifest is the
				// balance's, so the version's manifest is checked against
				// the entry's stamp of it, as any other version's is: a
				// refresh when it is the one stamped, a full version
				// otherwise, never taken as it stands.
			default:
				// #2005 review F2: but not the version a `dataset prune`
				// compacted, whose manifest is the compaction's
				// (throughCompaction), not the one recorded. Round 3: one a
				// record says is compacted is held to it (judged isn't set).
				rewrote[v.uploadID] = true
				if (v.uploadID != compacted || !judged) && slices.Contains(chain, v.uploadID) &&
					v.manifestReplacedSince(r, named) {
					// #2070: or can't be told from the one recorded.
					if v.matchRecorded(v.unrecordedManifest(r), r) == untoldManifest {
						chk.untold = append(chk.untold, v.uploadID)
					} else {
						since = append(since, v.uploadID)
					}
				}
			}
		}
		// #2077 review M1: a version a record marks compacted cuts the chain
		// (throughCompaction) only while each final manifest listed of it is
		// one the record lists (heldToRecord), as the chain check holds it
		// (unchainedVersions, #2054 review). compacted is in rewrote, so
		// unrecorded doesn't judge it, and the loop above only when found
		// lists it: a manifest stored over the compaction, its backup kept,
		// which builds on the versions the prune removed, passed. The chain
		// check judged it only from the expired entry's chain, which the
		// cycle's record no longer is (#2074). #2070: one that can't be told
		// from the record, for want of an ETag, is untold, as the loop above
		// has a version found rewritten.
		if compacted != "" && !judged && !slices.Contains(since, compacted) && !slices.Contains(chk.untold, compacted) {
			switch listed.heldToRecord(compacted, records[compacted]) {
			case otherManifest:
				since = append(since, compacted)
			case untoldManifest:
				chk.untold = append(chk.untold, compacted)
			}
		}
		// #1859: a manifest that isn't the one recorded, beside every data
		// object the entry names, is replaced, whatever chunk-rebalance-*
		// chunks are beside it. A balance that moves files out of chunks it
		// keeps, or whose delete of a vacated chunk failed, leaves that, but
		// so does one interrupted before its manifest write, whose chunks
		// stay, once that manifest is written over: a listing doesn't tell
		// them apart. The full version is then a cost, not a loss (#1997
		// tracks a mark a listing would tell them apart by). #1843 review
		// round 2 took them all for a balance.
		var untold []string
		chk.replaced, chk.unstamped, untold = listed.unrecorded(chain, prev.expiredStamps, rewrote)
		chk.replaced = append(chk.replaced, since...)
		chk.untold = append(chk.untold, untold...) // #2075
		sort.Strings(chk.replaced)
		sort.Strings(chk.untold)
	}
	if len(chk.missing) > 0 || len(chk.gone) > 0 || len(chk.replaced) > 0 || len(chk.unstamped) > 0 ||
		len(chk.untold) > 0 {
		return prev, chk, nil
	}
	note := fmt.Sprintf("the manifest cache entry for upload %s had expired; every data object it names, and the "+
		"manifest of each version a restore of it reads, is still in s3://%s/%s", entry.UploadID, p.bucket, p.prefix)
	if p.dryRun {
		note += ", so a cycle that isn't a dry run refreshes it"
	} else {
		note += ", so it was refreshed"
	}
	if compacted != "" {
		note += fmt.Sprintf(". This writer can't read those manifests (%v), so the chain the entry records was judged "+
			"from the listing, up to upload %s, whose root holds the %s backup `dataset prune` leaves of a version it "+
			"compacts: a restore reads none of the versions before it", walk.denied, compacted, preCompactBackupSuffix)
	}
	stamps := listed.stamps(chain, prev.expiredStamps)
	// #2074: the cycle's chain check (checkCachedParent) judges the chain
	// this re-validation judged, with the stamps the refresh records, not
	// the expired entry's. Given those, the first expiry after a `dataset
	// prune` compacted a version and removed one below it found that one
	// gone, cut the chain at the compaction, and recorded the cut
	// (RecordChain) with the compacted version's stamp from before the
	// prune, over the compaction's, which the refresh had just recorded. The
	// next expiry then judged the compaction again from its backup alone
	// (rewrittenByCompaction), and took any manifest written over it since,
	// of any size but the backup's, for it. A dry run's check judges what a
	// cycle that isn't one would.
	//
	// #2078: and records a version compacted as the one the chain ends at
	// compacted (manifestcache.CompactedAt), which each cycle holds to the
	// stamp the refresh records of it, the compaction's (checkCutCompaction).
	var opts []manifestcache.ChainOption
	if compacted != "" {
		opts = append(opts, manifestcache.CompactedAt(compacted))
	}
	recorded := prev.recorded
	recorded.Chain, recorded.Stamps, recorded.ChainUnread = slices.Clone(chain), stamps, ""
	recorded.Compacted = manifestcache.CompactedOf(chain, compacted, recorded.Compacted)
	if !p.dryRun {
		// #2005 review F3: a version found rewritten is recorded before the
		// refresh, as listed now, so a writer stopped between the refresh
		// and the cycle's record of it (checkRewrites) doesn't keep a
		// refreshed entry with no record: the next cycle would record the
		// version as listed then, which may be a manifest written over it.
		if err := recordFirstSight(p, entry, found, compacted); err != nil {
			note += fmt.Sprintf("; the versions it found rewritten couldn't be recorded (%v), so it wasn't saved "+
				"refreshed, and the next cycle lists it again", err)
		} else if err := p.manifestCache.Refresh(cacheKeyFor(p), entry.UploadID, chain, stamps, opts...); err != nil {
			note += fmt.Sprintf("; it couldn't be saved refreshed (%v), so the next cycle lists it again", err)
		}
	}
	return previousManifestResolution{manifest: entry, source: deltaSourceCache, note: note, refreshed: true,
		rewritten: found, recorded: recorded}, expiredCheck{}, nil
}

// recordFirstSight saves a record of each of found, the versions an expiry
// of entry found rewritten, that the writer's record of rewritten versions
// doesn't list yet, as listed now (newRewrite), before the expiry refreshes
// entry (#2005 review F3). The cycle's check of the cached parent records
// them again after (checkRewrites), keeping these manifests. One the record
// lists already is left to that check, which holds it to what that record
// lists. A record that can't be read is left alone: that check refuses it.
// One the format floor refuses doesn't get here: the cycle refused it first
// (refusedCacheRecords, #3166).
//
// #2005 review round 3: except compacted, the version whose compaction the
// expiry judged (expiredListing.throughCompaction), when its manifest isn't
// one the record lists: the compaction's manifests, as listed now, are
// recorded as the new first sight, as checkRewrites records a compaction it
// judges (recordManifests), so a writer stopped before that check doesn't
// keep a record the compaction's backup vouches for any manifest against.
func recordFirstSight(p syncRunParams, entry *manifest.Manifest, found []*syncParent, compacted string) error {
	if p.manifestCache == nil || len(found) == 0 {
		return nil
	}
	k := cacheKeyFor(p)
	rewrites, err := p.manifestCache.LoadRewrites(k)
	if err != nil {
		return nil
	}
	changed := false
	files := readFiles(entry, p.prefix)
	for _, v := range found {
		switch i := slices.IndexFunc(rewrites, func(r manifestcache.Rewrite) bool { return r.UploadID == v.uploadID }); {
		case i < 0:
			r := newRewrite(v)
			if v.uploadID == entry.UploadID {
				r.Files = files[v.uploadID] // #1801, as checkRewrites records it
			}
			rewrites, changed = append(rewrites, r), true
		case v.uploadID == compacted && len(rewrites[i].Manifests) > 0 && v.unrecordedManifest(rewrites[i]) != "":
			rewrites[i].Manifests, rewrites[i].ManifestSizes = v.finalManifests(), v.finalManifestSizes()
			rewrites[i].Compacted, changed = true, true
		}
	}
	if !changed {
		return nil
	}
	return p.manifestCache.SaveRewrites(k, rewrites)
}

// expiredWalk is the chain of an expired entry's version as a restore
// resolves it (walkExpiredChain).
type expiredWalk struct {
	chain []string // the versions read, newest first
	// gone is the version whose manifest isn't stored, which ended the walk;
	// "" when none did.
	gone string
	// denied is a read S3 or KMS refused, of deniedAt's manifest: the chain
	// is then judged from the listing instead, unless that manifest isn't
	// stored at all.
	denied   error
	deniedAt string
}

// walkExpiredChain reads the chain of entry's version as a restore reads it
// (#1757 round 2): the version's stored manifest, then each version's
// previous one (manifest.ResolveChain). A version `dataset prune` compacted
// builds on nothing, so it ends the walk, and the versions it pruned, whose
// manifests the prune removed, aren't needed. A manifest that isn't stored
// ends it too, as gone. A read S3 or KMS refuses, as a write-only role's of
// an encrypted manifest is, is denied, at the version it was of. Any other
// failure is returned: a
// chain that doesn't resolve, as one linked into another dataset doesn't,
// fails the cycle, as it fails a read of the chain from S3.
func walkExpiredChain(ctx context.Context, s syncManifestStore, entry *manifest.Manifest) (expiredWalk, error) {
	var w expiredWalk
	var last string
	fetch := s.sourcedFetcher(entry, make(map[string]manifest.ManifestSource))
	read := func(ctx context.Context, id string) (*manifest.Manifest, error) {
		last = id
		m, err := fetch(ctx, id)
		if err == nil && m != nil {
			w.chain = append(w.chain, id)
		}
		return m, err
	}
	head, err := read(ctx, entry.UploadID)
	if err == nil {
		_, err = manifest.ResolveChain(ctx, head, read)
	}
	switch {
	case err == nil:
		return w, nil
	case manifest.IsNotFound(err):
		w.gone = last
		return w, nil
	case isAccessDenied(err):
		w.denied, w.deniedAt = err, last
		return w, nil
	}
	return expiredWalk{}, err
}

// expiredListing is what listExpired found of an expired entry.
type expiredListing struct {
	named   int      // how many data objects the entry names
	missing []string // those stored at none of the keys a read finds them at, sorted
	// manifests are the versions of the chain listed with a final manifest,
	// and compacted those whose root also holds a compaction's backup of it.
	manifests, compacted map[string]bool
	// objects are the final manifests of the chain's versions, and the
	// backups of them, as listed, by key (#1830); finals are the keys of
	// each version's final manifests, sorted.
	objects map[string]manifest.ObjectStamp
	finals  map[string][]string
	// heads are the ETags a HEAD after the listing gave of the final
	// manifests of the versions records list that it gave none for, by key,
	// and headless says, by key, why one of those has none (headRecorded,
	// #2070).
	heads, headless map[string]string
	// modified is the time the listing gave each final manifest as last
	// modified, by key. A HEAD after the listing that shows the manifest
	// rewritten since, by that time or by size, is refused
	// (headSinceListing, #2083 review L1): of the chain check's listing
	// (newChainListing), the HEAD of a compacted manifest is the ETag of the
	// stamp a cut records (#2078), and of an expiry's (listExpired), the
	// HEAD of a version's manifest judges the compaction and is the ETag the
	// refresh records (headStamped, #2075).
	modified map[string]time.Time
}

// listExpired lists every object under the writer's uploads/ roots, with no
// delimiter: one request per 1,000 objects (#1757). It finds how many data
// objects entry names, those it names that are stored at none of the keys a
// read of entry finds them at, and which versions of chain have a final
// manifest, and a compaction's backup of it. An object whose key, or an
// alternate, is outside those roots isn't counted missing: it may be stored
// where the listing doesn't look. Only the keys entry names and the chain's
// manifests are kept, so memory is bounded by the entry, not by the listing.
func listExpired(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, entry *manifest.Manifest,
	chain []string) (*expiredListing, error) {
	lps := manifest.UploadsPrefixes(prefix)
	under := func(k string) bool {
		for _, lp := range lps {
			if strings.HasPrefix(k, lp) {
				return true
			}
		}
		return false
	}
	at := manifest.NewObjectKeys(entry, prefix)
	keys := manifest.OwnObjectKeys(entry, prefix)
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
		for _, alt := range at.Alternates(k) {
			want[alt] = true
		}
	}
	inChain := make(map[string]bool, len(chain))
	for _, id := range chain {
		inChain[id] = true
	}
	l := &expiredListing{named: len(keys), manifests: make(map[string]bool, len(chain)), compacted: make(map[string]bool),
		objects: make(map[string]manifest.ObjectStamp, len(chain)), finals: make(map[string][]string, len(chain))}
	stored := make(map[string]bool, len(want))
	for _, lp := range lps {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, o := range page.Contents {
				k := aws.ToString(o.Key)
				if want[k] {
					stored[k] = true
				}
				id, name, ok := strings.Cut(strings.TrimPrefix(k, lp), "/")
				if ok && inChain[id] {
					l.note(id, name, o)
				}
			}
		}
	}
	for _, k := range keys {
		if stored[k] {
			continue
		}
		found, listed := false, under(k)
		for _, alt := range at.Alternates(k) {
			found = found || stored[alt]
			listed = listed && under(alt)
		}
		if !found && listed {
			l.missing = append(l.missing, k)
		}
	}
	sort.Strings(l.missing)
	for _, keys := range l.finals {
		sort.Strings(keys)
	}
	return l, nil
}

// goneManifests returns, sorted, the versions of chain listed with no final
// manifest.
func (l *expiredListing) goneManifests(chain []string) []string {
	var gone []string
	for _, id := range chain {
		if !l.manifests[id] {
			gone = append(gone, id)
		}
	}
	sort.Strings(gone)
	return gone
}

// throughCompaction returns chain, the chain an expired entry records,
// newest first, up to and including its first version `dataset prune`
// compacted, and that version, or chain and "" when none was (#1757 round
// 2). A compacted version builds on nothing, so a restore reads none of the
// versions before it: their manifests are what the prune removed. A writer
// that can't read its manifests can't see the compaction itself. It sees
// the backup of the manifest a prune leaves when it compacts a version
// (preCompactBackupSuffix), and, since #1830, judges the compaction by it
// only when the version's manifest is no longer the object the entry
// records, stamps, and the backup is that object's size: a prune interrupted
// between the backup and the rewrite leaves the version chained to the ones
// before it.
//
// #2005 review F2: or, of a version records, the writer's record of the
// versions it found rewritten, lists, when the backup is the manifest that
// record lists (compactedRecorded). A balance rewrote that version's
// manifest, so the backup of a compaction after it is the balance's
// manifest, and when a cycle within the entry's age recorded the version,
// the entry's stamp of it is the manifest before the balance: the
// compaction wasn't seen, and the cycle uploaded a full version.
//
// judged is set when the version's manifest is that compaction, of the
// manifest stamped or recorded. #2005 review round 3: a cycle that judges a
// compaction records it (Rewrite.Compacted), and the backup, a copy of the
// manifest recorded before, then tells neither: a version so recorded, its
// backup still listed, builds on nothing too, but its manifest is held to
// the record, not judged by the backup, so judged isn't set. Round 4: the
// mark is checked first. The record is newer than the stamp, which an
// expiry before a cycle within the entry's age recorded the compaction
// leaves from before the balance, so the stamp, the backup of its size and
// a manifest put over the compaction judged the put-back a compaction.
func (l *expiredListing) throughCompaction(chain []string, stamps map[string]manifest.ObjectStamp,
	records map[string]manifestcache.Rewrite) (through []string, compacted string, judged bool) {
	for i, id := range chain {
		switch {
		case !l.compacted[id]:
		case records[id].Compacted:
			return chain[:i+1], id, false
		case l.rewrittenByCompaction(id, stamps) || l.compactedRecorded(id, records[id]):
			return chain[:i+1], id, true
		}
	}
	return chain, "", false
}

// compactedRecorded reports whether version id's manifest was rewritten by a
// compaction of the one r, the record of the version, lists (#2005 review
// F2): at a key r lists, another object is listed, beside a backup a
// compaction leaves that is of the size r lists for it (of its ETag, when r
// lists no size), as rewrittenByCompaction judges one against a stamp. An
// object listed at the backup's size is no compaction, as
// rewrittenByCompaction judges it (#2057).
//
// #2070: another by ETag, the listing's or a HEAD's (headRecorded), or,
// where either has none, by size (match). A "" ETag is no ETag: an object
// listed with "" was taken for the one a record made of such a listing
// lists, so no compaction of it was ever seen. One that can't be told from
// the one recorded isn't taken for another, and a backup with no ETag isn't
// of the one recorded.
func (l *expiredListing) compactedRecorded(id string, r manifestcache.Rewrite) bool {
	for _, k := range l.finals[id] {
		rec, ok := r.Manifests[k]
		cur := l.objects[k]
		bak, backed := l.objects[k+preCompactBackupSuffix]
		if !ok || !backed || l.match(k, r) != otherManifest || cur.Size == bak.Size {
			continue
		}
		if size, sized := r.ManifestSizes[k]; sized && bak.Size == size {
			return true
		}
		if _, sized := r.ManifestSizes[k]; !sized {
			if b := strings.Trim(bak.ETag, `"`); b != "" && b == strings.Trim(rec, `"`) {
				return true
			}
		}
	}
	return false
}

// etag returns the ETag of k, a final manifest listed: the one the listing
// gave, or, when it gave none, the one a HEAD after it gave (headRecorded,
// #2070), and "" when neither did.
func (l *expiredListing) etag(k string) string {
	if etag := l.objects[k].ETag; etag != "" {
		return etag
	}
	return l.heads[k]
}

// match compares k, a final manifest listed of a version, with the one r,
// the record of the version, lists at k (matchManifest, #2070): by ETag
// (etag), and by size.
func (l *expiredListing) match(k string, r manifestcache.Rewrite) manifestMatch {
	rec, ok := r.Manifests[k]
	if !ok {
		return otherManifest
	}
	cur, listed := l.objects[k]
	recSize, recSized := r.ManifestSizes[k]
	return matchManifest(l.etag(k), cur.Size, listed, rec, recSize, recSized)
}

// headRecorded reads, with a HEAD, the ETag of each final manifest listed
// that the listing gave none for, of a version records list whose root holds
// a compaction's backup (#2070), as syncParent.headManifests reads a
// snapshot's: compactedRecorded and heldToRecord judge only those, against
// the ETag recorded, which a HEAD gave where the listing gave none. It makes
// no request on a store whose listings give ETags. A HEAD S3 denies, of a key
// gone since the listing, or that gives no ETag either, leaves the key with
// none, and says why (headless). Any other failure is returned.
func (l *expiredListing) headRecorded(ctx context.Context, client objectHeader, bucket string,
	records map[string]manifestcache.Rewrite) error {
	for _, id := range slices.Sorted(maps.Keys(records)) {
		if !l.compacted[id] {
			continue
		}
		for _, k := range l.finals[id] {
			if err := l.head(ctx, client, bucket, id, k); err != nil {
				return err
			}
		}
	}
	return nil
}

// headStamped reads, with a HEAD, the ETag of the manifest of each version
// of chain the listing gave none for, as headRecorded does (#2075): the one
// at the key stamps records of it, or else its first final manifest, which
// the entry's stamp is compared with (matchStamp), and a refresh records
// (stamps). A stamp holds the ETag S3 reported at the manifest's write, or a
// HEAD's at the refresh before, so the listing's "" was taken for another
// object, and every expiry uploaded a full version; and a stamp a refresh
// took from such a listing held "", which matched any manifest of its size
// (#2073 review, I4). It makes no request on a store whose listings give
// ETags.
func (l *expiredListing) headStamped(ctx context.Context, client objectHeader, bucket string, chain []string,
	stamps map[string]manifest.ObjectStamp) error {
	for _, id := range chain {
		k := stamps[id].Key
		if _, listed := l.objects[k]; !listed || k == "" {
			if len(l.finals[id]) == 0 {
				continue
			}
			k = l.finals[id][0]
		}
		if err := l.head(ctx, client, bucket, id, k); err != nil {
			return err
		}
	}
	return nil
}

// head reads, with a HEAD, the ETag of k, a final manifest of version id
// listed with none, into heads, or why it has none into headless
// (headManifest, #2070). A key listed with one, or read already, isn't read
// again. Any other failure is returned, and so is a HEAD that shows k
// rewritten since the listing (headSinceListing, #2083 review L1).
func (l *expiredListing) head(ctx context.Context, client objectHeader, bucket, id, k string) error {
	if _, done := l.headless[k]; done || l.etag(k) != "" {
		return nil
	}
	etag, why, err := l.headSinceListing(ctx, client, bucket, k, id)
	switch {
	case err != nil:
		return err
	case etag != "":
		if l.heads == nil {
			l.heads = make(map[string]string)
		}
		l.heads[k] = etag
	default:
		if l.headless == nil {
			l.headless = make(map[string]string)
		}
		l.headless[k] = why
	}
	return nil
}

// headSinceListing reads, with a HEAD, the ETag of key, a final manifest of
// upload id the chain check's listing, or an expiry's, gave no ETag for, or
// why it has none (headManifest, #2070). It refuses a HEAD showing it
// rewritten since the listing, by size or by the time it was last modified
// (rewrittenSince), as syncParent.headManifests refuses one of the cycle's
// parent (#2079 review L1). The ETag of the HEAD the chain check
// makes of a compacted manifest is that of the stamp a cut records (#2078),
// and the stamp's size is the listing's: a rewrite between the two, as of the
// backup stored over the compaction, was recorded as the compaction, and the
// cycles after it, holding the manifest to that ETag, built on a dataset that
// didn't restore (#2083 review L1). An expiry's HEAD of a version's manifest
// (headStamped) is the ETag it judges the compaction by (matchStamp) and the
// refresh records, with the listing's size: the backup stored over the
// compaction between the two with a new ETag, as under SSE-KMS, was judged a
// compaction, though the listing after it, at the backup's size, tells a copy
// of the backup (#2057). The cycle fails, as a rewrite of the parent the
// snapshot finds fails it, and the next one judges the dataset as it is then.
func (l *expiredListing) headSinceListing(ctx context.Context, client objectHeader, bucket, key,
	id string) (etag, why string, err error) {
	head, why, err := headManifest(ctx, client, bucket, key, id)
	if err != nil || why != "" {
		return "", why, err
	}
	listed, sized := l.objects[key]
	if since := rewrittenSince(bucket, key, listed.Size, sized, l.modified[key], head); since != "" {
		return "", "", &parentChangedError{uploadID: id, what: "was rewritten", err: errors.New(since)}
	}
	return aws.ToString(head.ETag), "", nil
}

// rewrittenByCompaction reports whether version id's manifest was rewritten
// by a compaction (#1830): the object at the key stamps records of it is
// another, and the backup a compaction leaves beside it is the size of the
// one recorded. A copy keeps an object's size, but not always its ETag (an
// SSE-KMS object's isn't its MD5).
//
// #2057: so the object at the key, when it is the backup's size, is a copy
// of the backup, not a compaction: the backup put back with the backup kept,
// as prune's failed undo or an operator leaves it, under SSE-KMS or as a
// multipart write, has a new ETag. It builds on the versions the prune
// removed, and the writer, taking it for the compaction, built on a dataset
// that didn't restore. A compaction folds in the versions it builds on and
// names no parent, so it is the backup's size only by coincidence, and then
// the writer uploads a full version.
//
// #1858 review round 6: a prune stores the compaction of a version a
// release before v0.44.0 stored at the legacy key ("<p>//uploads/…", #1012)
// at the normalized key, with its backup beside it, and removes the legacy
// manifest (#1858 review round 5), while stamps record the legacy key. This
// reports false then, as for a version an earlier release compacted with
// its backup beside the legacy key: the writer finds the versions before
// the compacted one gone, and uploads a full version. That fails closed.
// Judging the manifest a read finds first, not the key stamped, is a reader
// change left to a follow-up.
//
// #2075: the object is another when it is told from the one stamped
// (matchStamp): one that can't be, as one listed with no ETag of the size
// stamped, isn't taken for a compaction.
func (l *expiredListing) rewrittenByCompaction(id string, stamps map[string]manifest.ObjectStamp) bool {
	st, ok := stamps[id]
	if !ok {
		return false
	}
	cur, listed := l.objects[st.Key]
	bak, backed := l.objects[st.Key+preCompactBackupSuffix]
	return listed && backed && l.matchStamp(st) == otherManifest && bak.Size == st.Size && cur.Size != bak.Size
}

// matchStamp compares the manifest listed at the key of st, a stamp the
// entry records, with st (matchManifest, #2075): by the ETag the listing
// gave, or a HEAD after it (etag), and by size. One not listed is another.
// A "" ETag is no ETag: a stamp a refresh took from a listing that gave
// none held "", and ObjectStamp.SameObject matched it with any manifest of
// its size listed with "".
func (l *expiredListing) matchStamp(st manifest.ObjectStamp) manifestMatch {
	cur, listed := l.objects[st.Key]
	if !listed {
		return otherManifest
	}
	return matchManifest(l.etag(st.Key), cur.Size, true, st.ETag, st.Size, true)
}

// stamp returns k, a final manifest listed, as a stamp records it: with the
// ETag the listing gave, or a HEAD after it (etag, #2075).
func (l *expiredListing) stamp(k string) manifest.ObjectStamp {
	st := l.objects[k]
	st.ETag = l.etag(k)
	return st
}

// heldToRecord compares each final manifest listed of version id with the
// one r, the record of the version, lists (#2054 review): sameManifest when
// each is the one recorded, by ETag, and one is listed, so a version r marks
// compacted (Rewrite.Compacted) still has the manifest a cycle recorded as
// its compaction. #2070: by the listing's ETag, or a HEAD's (match), and
// otherManifest when one is another, or none is listed. Otherwise one can't
// be told from the one recorded, as a store's listing that gives no ETags
// lists it, where a HEAD gives none either, and it is untoldManifest.
func (l *expiredListing) heldToRecord(id string, r manifestcache.Rewrite) manifestMatch {
	if len(l.finals[id]) == 0 {
		return otherManifest
	}
	held := sameManifest
	for _, k := range l.finals[id] {
		switch l.match(k, r) {
		case otherManifest:
			return otherManifest
		case untoldManifest:
			held = untoldManifest
		}
	}
	return held
}

// untoldKey returns the first final manifest listed of version id that
// can't be told from the one r, the record of the version, lists
// (heldToRecord), and why (untoldWhy, #2070); "" when there is none.
func (l *expiredListing) untoldKey(id string, r manifestcache.Rewrite) (key, why string) {
	for _, k := range l.finals[id] {
		if l.match(k, r) == untoldManifest {
			return k, untoldWhy(l.headless[k], r.Manifests[k])
		}
	}
	return "", ""
}

// unrecorded returns, sorted, the versions of chain, but those in rewrote,
// whose manifest is listed but isn't the object stamps records of it,
// replaced, and those it records none of, unstamped (#1830). A version with
// no manifest listed is goneManifests'. #2075: and those whose manifest
// can't be told from the one stamped (matchStamp), untold.
func (l *expiredListing) unrecorded(chain []string, stamps map[string]manifest.ObjectStamp,
	rewrote map[string]bool) (replaced, unstamped, untold []string) {
	for _, id := range chain {
		if rewrote[id] || !l.manifests[id] {
			continue
		}
		st, ok := stamps[id]
		if !ok {
			unstamped = append(unstamped, id)
			continue
		}
		switch l.matchStamp(st) {
		case otherManifest:
			replaced = append(replaced, id)
		case untoldManifest:
			untold = append(untold, id)
		}
	}
	sort.Strings(replaced)
	sort.Strings(unstamped)
	sort.Strings(untold)
	return replaced, unstamped, untold
}

// stamps returns the manifest object of each version of chain as listed, for
// a refresh to record (#1830): the one at the key recorded, which a version
// judged against the record matches, or else its first final manifest
// listed, as of a version the walk read, or a compaction or a balance
// rewrote. #2075: with the ETag a HEAD gave where the listing gave none
// (stamp), so the next expiry has one to compare a HEAD with.
func (l *expiredListing) stamps(chain []string, recorded map[string]manifest.ObjectStamp) map[string]manifest.ObjectStamp {
	out := make(map[string]manifest.ObjectStamp, len(chain))
	for _, id := range chain {
		if st, ok := recorded[id]; ok {
			if _, listed := l.objects[st.Key]; listed {
				out[id] = l.stamp(st.Key)
				continue
			}
		}
		if keys := l.finals[id]; len(keys) > 0 {
			out[id] = l.stamp(keys[0])
		}
	}
	return out
}

// rewrittenOrLost sorts missing, the data objects entry names that
// listExpired found at none of their keys, by the version whose root holds
// them, and judges each version as checkCachedParent judges the parent
// (#1757 round 2): one whose missing objects, and the objects stored in
// their place, are what `cargoship balance --execute` leaves
// (syncParent.balanced) was rewritten, not lost. It is returned in found,
// as listed, for checkRewrites to record. The objects of any other version
// are returned in lost, sorted, as are those of a version whose manifest is
// gone too, as a prune that compacted the version after it removes it:
// nothing then says what stands in for them. One outside the uploads/ roots
// is lost.
//
// #1843 review round 3: entry is the dataset as of its head, so a version's
// own chunks whose files a later version replaced are unnamed too. They are
// judged against recorded, what checkRewrites recorded of each version
// (recordedObjects), or by name (syncParent.supersededChunk). The head has
// none (ownChunks).
func rewrittenOrLost(ctx context.Context, p syncRunParams, entry *manifest.Manifest,
	missing []string, recorded map[string][]string) (lost, unjudged []string, found []*syncParent, err error) {
	byUpload := make(map[string][]string)
	lps := manifest.UploadsPrefixes(p.prefix)
	for _, k := range missing {
		var id string
		for _, lp := range lps {
			if u, _, ok := manifest.UploadIDFromKey(lp, k); ok {
				id = u
				break
			}
		}
		if id == "" {
			lost = append(lost, k)
			continue
		}
		byUpload[id] = append(byUpload[id], k)
	}
	for _, id := range slices.Sorted(maps.Keys(byUpload)) {
		v, err := snapshotSyncParent(ctx, p.s3Client, p.bucket, p.prefix, id)
		var changed *parentChangedError
		switch {
		case errors.As(err, &changed):
			lost = append(lost, byUpload[id]...)
			unjudged = append(unjudged, id)
			continue
		case err != nil:
			return nil, nil, nil, err
		}
		var dl *parentDataLostError
		switch {
		case !errors.As(v.checkData(entry), &dl):
			// stored since the listing
		case v.balanced(entry, dl.lost, v.unnamedData(entry), ownChunks(v, entry, recorded)):
			// #2070: a record of it holds the ETag a HEAD gives of a
			// manifest the listing gave none for (recordFirstSight).
			if err := v.headManifests(ctx); err != nil {
				return nil, nil, nil, err
			}
			found = append(found, v)
		default:
			lost = append(lost, byUpload[id]...)
		}
	}
	sort.Strings(lost)
	sort.Strings(unjudged)
	return lost, unjudged, found, nil
}

// ownChunks is what balanced takes for an object v itself stored, as
// rewrittenOrLost judges v, a version of entry's chain (#1843 review round
// 3): supersededChunk, by recorded's record of v.
// For entry's head it is nil, as checkCachedParent judges the parent. entry
// is the dataset as of its head, so it names every chunk the head stored;
// only an older version's chunks go unnamed, when a later version replaced
// the files in them.
func ownChunks(v *syncParent, entry *manifest.Manifest, recorded map[string][]string) func(string) bool {
	if v.uploadID == entry.UploadID {
		return nil
	}
	return v.supersededChunk(recorded[v.uploadID])
}

// unusableRewrites is checkRewrites' answer when the record of the versions
// the writer found rewritten can't be used, err: the cycle can't check that
// their data is still stored, so it uploads every file again as a full
// version. #3166 review round 2: not for a record the format floor refuses,
// which fails the cycle, as refusedCacheRecords fails it first.
func unusableRewrites(p syncRunParams, err error) (cachedParentCheck, error) {
	if floor.Refused(err) {
		return cachedParentCheck{}, cacheFloorRefusal(p, err)
	}
	cause := fmt.Sprintf("the record of the versions this writer found rewritten since it cached them, and "+
		"built on, can't be used (%v), so this cycle can't check that their data is still stored", err)
	return cachedParentCheck{gone: true, cause: cause, warning: cause + ", and uploads every file again as a " +
		"full version of the dataset instead of chaining to them"}, nil
}

// rewriteRecords returns, by upload ID, what checkRewrites recorded of
// each version the writer found rewritten (#1843 review round 3, #1859).
// None when nothing is recorded, or the record can't be used: checkRewrites
// says so, and the cycle uploads a full version. A record the format floor
// refuses doesn't get here: the cycle refused it first (refusedCacheRecords,
// #3166).
func rewriteRecords(p syncRunParams) map[string]manifestcache.Rewrite {
	if p.manifestCache == nil {
		return nil
	}
	rewrites, err := p.manifestCache.LoadRewrites(cacheKeyFor(p))
	if err != nil {
		return nil
	}
	out := make(map[string]manifestcache.Rewrite, len(rewrites))
	for _, r := range rewrites {
		out[r.UploadID] = r
	}
	return out
}

// recordedObjects returns, by upload ID, the objects records list under the
// roots of each version (rewriteRecords).
func recordedObjects(records map[string]manifestcache.Rewrite) map[string][]string {
	out := make(map[string][]string, len(records))
	for id, r := range records {
		out[id] = r.Objects
	}
	return out
}

// warning is the heartbeat warning of the full version a cycle uploads when
// it couldn't re-validate its expired entry (#1757): why, and every file of
// the dataset the full version leaves out, which local, the scan, doesn't
// hold. A dry run's says what it would do (round 2). "" when there is
// nothing to say. The caller adds it only to a cycle with changes: one
// without writes nothing.
func (c expiredCheck) warning(p syncRunParams, local []manifest.FileInfo) string {
	if c.entry == nil {
		return ""
	}
	why, next := c.why(p)
	if next != "" {
		why += ". " + next
	}
	uploads, leaves := "This cycle uploads", "It leaves out"
	if p.dryRun {
		uploads, leaves = "This dry run would upload", "It would leave out"
	}
	return fmt.Sprintf("the manifest cache entry for this source, as of upload %s, had expired, and %s. %s every file "+
		"again as a full version of the dataset instead of chaining to it. %s", c.entry.UploadID, why, uploads,
		c.leftOut(p, local, leaves))
}

// why says why c's entry couldn't be re-validated, as the clause after "had
// expired, and", and, as next, what the full version a cycle uploads then does
// about it, or "". #1929 review round 3: emptyFullCause says it of a cycle
// that writes nothing, so without next.
func (c expiredCheck) why(p syncRunParams) (why, next string) {
	switch {
	case c.denied != nil:
		return fmt.Sprintf("listing s3://%s/%s to check it was denied (%v). Give this writer's role the policy "+
			"`cargoship ghostship iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its own "+
			"prefix", p.bucket, manifest.UploadsPrefix(p.prefix), c.denied), ""
	case c.unread != nil:
		return fmt.Sprintf("this writer can't read the manifests of its versions to check that the dataset restores "+
			"(%v), and the entry records no chain of them to check from a listing, as one written before v0.52.0 "+
			"doesn't", c.unread), "The full version starts one, so the next expiry can be checked"
	}
	var lost []string
	if len(c.missing) > 0 {
		gone := fmt.Sprintf("%d of the %d data objects it names %s no longer in s3://%s/%s (%s)",
			len(c.missing), c.named, isAre(len(c.missing)), p.bucket, p.prefix, namedList(c.missing))
		if len(c.unjudged) > 0 {
			// #1830: a balance replaces the chunks it moves, and a prune
			// then removes the manifest that says so.
			gone += fmt.Sprintf("; the manifest of %s, which held them, %s gone too, as when a `dataset prune` "+
				"removed it, so this writer can't tell whether a `cargoship balance --execute` replaced them "+
				"before then, or they are lost", uploadList(c.unjudged), isAre(len(c.unjudged)))
		}
		lost = append(lost, gone)
	}
	if len(c.gone) > 0 {
		lost = append(lost, fmt.Sprintf("the manifest of %s, which a restore of it reads, %s gone",
			uploadList(c.gone), isAre(len(c.gone))))
	}
	if len(c.replaced) > 0 {
		// #1859: and a balance that kept every chunk leaves that, beside its
		// chunks, as one interrupted before its manifest write leaves its
		// chunks beside one written over outside CargoShip.
		lost = append(lost, fmt.Sprintf("the manifest of %s, which a restore of it reads, %s been replaced since "+
			"this writer recorded it: another object, by size or ETag, is at its key, such as one written over it "+
			"or a copy of another version's manifest. A `cargoship balance --execute` that kept every chunk the "+
			"entry names leaves that too, and this writer can't tell its chunk-rebalance-* chunks from those of a "+
			"balance stopped before its manifest write, so after such a balance the full version is a cost, not a "+
			"loss", uploadList(c.replaced), hasHave(len(c.replaced))))
	}
	if len(c.untold) > 0 {
		lost = append(lost, fmt.Sprintf("the store's listing gives no ETag of the manifest of %s, which a restore of "+
			"it reads, and a HEAD of it gave none, or this writer's record of it holds none, and its size doesn't "+
			"tell it from the one this writer recorded, so a manifest written over that one, or a copy of another "+
			"version's, of its size wouldn't show (%s)", uploadList(c.untold), etaglessAdvice))
	}
	if len(c.unstamped) > 0 {
		lost = append(lost, fmt.Sprintf("the entry records no size and ETag of the manifest of %s, which a "+
			"restore of it reads and this writer can't read, so a listing can't show that one was replaced "+
			"(the write that stored it didn't report them, or a build that doesn't record them wrote the entry)",
			uploadList(c.unstamped)))
		next = "The full version records them, so the next expiry can be checked"
	}
	return strings.Join(lost, ", and "), next
}

// leftOut says which files of the dataset the full version leaves out
// (leaves is "It leaves out", or a dry run's "It would leave out"): those
// the scan, local, doesn't find. One whose data object is among c.missing
// is lost; any other stays only in the versions before the full version,
// until they are pruned (#1757 round 2).
func (c expiredCheck) leftOut(p syncRunParams, local []manifest.FileInfo, leaves string) string {
	return c.leftOutOf(p, local, leaves, "the dataset's files")
}

// leftOutOf is leftOut, which names the files of c.entry as files: "the
// dataset's files", or, of a dataset that holds only the files of its root,
// "the dataset's files under" that root (#1870 review round 2).
func (c expiredCheck) leftOutOf(p syncRunParams, local []manifest.FileInfo, leaves, files string) string {
	left := manifest.LeftOut(local, c.entry)
	if len(left) == 0 {
		return leaves + " none of " + files + "."
	}
	gone := make(map[string]bool, len(c.missing))
	for _, k := range c.missing {
		gone[k] = true
	}
	at := manifest.NewObjectKeys(c.entry, p.prefix)
	lostPath := make(map[string]bool)
	for _, f := range c.entry.Files {
		if f.S3Key != "" && gone[at.Key(f.S3Key)] {
			lostPath[f.Path] = true
		}
	}
	var lost, kept []string
	for _, path := range left {
		if lostPath[path] {
			lost = append(lost, path)
		} else {
			kept = append(kept, path)
		}
	}
	out := fmt.Sprintf("%s %d of %s, which the scan doesn't find.", leaves, len(left), files)
	if len(kept) > 0 {
		out += fmt.Sprintf(" %s only in the versions before it, until they are pruned: %s.",
			ofThem(len(kept), "stays", "stay"), namedList(kept))
	}
	if len(lost) > 0 {
		their := "their"
		if len(lost) == 1 {
			their = "its"
		}
		out += fmt.Sprintf(" %s lost, since %s data is no longer stored: %s.", ofThem(len(lost), "is", "are"), their,
			namedList(lost))
	}
	return out
}

// recordedRoot is sourcePath as a version of it records its root: in slash
// form and cleaned, as the pipeline records it (#1047, #1782).
func recordedRoot(sourcePath string) string {
	return filepath.ToSlash(filepath.Clean(sourcePath))
}

// otherRoot reports whether parent, the dataset a cycle of sourcePath would
// build on, records a source root that readers judge another than the one
// this cycle's version records (manifest.MixedSourceRoots), so the chain
// would record two (#1803 review round 2).
func otherRoot(parent *manifest.Manifest, sourcePath string) bool {
	here := &manifest.Manifest{UploadID: "this cycle", SourcePath: recordedRoot(sourcePath)}
	return manifest.MixedSourceRoots([]*manifest.Manifest{parent, here}) != nil
}

// otherRootWarning says why the cycle uploads a full version of the dataset
// in place of one built on parent, which records another root (otherRoot),
// and which of the dataset's files the full version leaves out.
func otherRootWarning(p syncRunParams, parent *manifest.Manifest, local []manifest.FileInfo) string {
	uploads, leaves := "This cycle uploads", "It leaves out"
	if p.dryRun {
		uploads, leaves = "This dry run would upload", "It would leave out"
	}
	return fmt.Sprintf("upload %s, the version this cycle would build on, records its source root as %s, and this "+
		"cycle records %s, so a version built on it would record two roots, and restore and `cargoship dataset prune` "+
		"refuse a chain of two. An agent before v0.52.0 recorded a root it was given relative as written (#1782). "+
		"%s every file again as a full version of the dataset instead of chaining to it. %s", parent.UploadID,
		parent.SourcePath, recordedRoot(p.sourcePath), uploads, expiredCheck{entry: parent}.leftOut(p, local, leaves))
}

// rootSplit is a dataset split by the source root it records (#1870 review
// round 2). own is the dataset with only the files a scan of that root
// relates to (manifest.SourceRelative, #1943): the ones a delta matches with the
// scan, and so the ones the deletion guard counts. other names the stored
// files of other roots, as a chain of two roots holds (#1713), sorted: a
// scan of the root never holds them, so a guard that counted them refused
// the sync, but a full version leaves them out of the dataset too.
type rootSplit struct {
	own   *manifest.Manifest
	other []string
}

// splitByRoot splits dataset by the source root it records (rootSplit).
// With no root recorded, every file is the root's.
func splitByRoot(dataset *manifest.Manifest) rootSplit {
	own := *dataset
	own.Files = make([]manifest.FileEntry, 0, len(dataset.Files))
	seen := make(map[string]bool)
	var other []string
	place := manifest.SourceRelative(dataset) // #1943: as the delta places them
	for _, f := range dataset.Files {
		_, under := place(f.Path)
		switch {
		case dataset.SourcePath == "" || under:
			own.Files = append(own.Files, f)
		case f.S3Key != "" && !seen[f.Path]: // a split file once; one never stored is never restored (#902)
			seen[f.Path] = true
			other = append(other, f.Path)
		}
	}
	sort.Strings(other)
	return rootSplit{own: &own, other: other}
}

// otherRootsLeftOut says that a full version (who: "sync" or "cycle") in
// place of dataset, whose files split as s (splitByRoot), leaves out the
// files of other roots (also is "It also leaves out", or a dry run's "It
// would also leave out"), and that the deletion guard doesn't count them;
// "" when there are none.
func otherRootsLeftOut(also, who string, dataset *manifest.Manifest, s rootSplit) string {
	if len(s.other) == 0 {
		return ""
	}
	return fmt.Sprintf(" %s the %s of the dataset outside %s, which uploads of another directory recorded: %s. "+
		"The deletion guard doesn't count them, since this %s's source doesn't hold them. They stay only in the "+
		"versions before it, until those are pruned.", also, filesCount(len(s.other)), dataset.SourcePath,
		namedList(s.other), who)
}

// mixedChainWarning says why a sync (who: "sync", or "cycle" for an agent
// cycle) uploads a full version of the dataset in place of a version built
// on dataset, whose version chain already records two source roots, or whose
// files aren't all under the root it records (mixed, #1870), and which of
// the dataset's files the full version leaves out: those of its own root
// the scan, local, doesn't find, and apart from them those of other roots
// (#1870 review round 2). A restore refuses a version built on it, as it
// refuses the chain.
func mixedChainWarning(who string, dryRun bool, prefix string, dataset *manifest.Manifest, mixed mixedRoots,
	local []manifest.FileInfo) string {
	uploads, leaves, also := "This "+who+" uploads", "It leaves out", "It also leaves out"
	if dryRun {
		uploads, leaves, also = "This dry run would upload", "It would leave out", "It would also leave out"
	}
	s := splitByRoot(dataset)
	return fmt.Sprintf("upload %s, the version this %s would build on, %s. A restore refuses that without "+
		"--allow-mixed-roots, and so it would refuse a version built on it (#1713). %s every file again as a full "+
		"version of the dataset instead of chaining to it. %s%s", dataset.UploadID, who, mixed.ofChain(), uploads,
		expiredCheck{entry: s.own}.leftOutOf(syncRunParams{prefix: prefix}, local, leaves,
			"the dataset's files under "+dataset.SourcePath),
		otherRootsLeftOut(also, who, dataset, s))
}

// mixedChainFullReason is why the version a sync (who: "sync", or "cycle"
// for an agent cycle) would upload in place of one built on dataset, of a
// chain of two roots (mixed), is a full one, for a refusal of it (#1870
// review round 2): a refused run writes no warning, and #1884 review round
// 3, sync's no longer comes first.
func mixedChainFullReason(who string, dataset *manifest.Manifest, mixed mixedRoots) string {
	return fmt.Sprintf("The %s would upload a full version since upload %s, the version it would build on, %s, and a "+
		"restore refuses a version built on it without --allow-mixed-roots (#1713)", who, dataset.UploadID, mixed.ofChain())
}

// mixedChainNote says, of a sync with no changes on dataset, whose version
// chain records two source roots or whose files aren't all under the root
// it records (mixed), that the dataset's newest version restores only with
// --allow-mixed-roots, and what uploads one that restores without it (#1870
// review round 2).
func mixedChainNote(dataset *manifest.Manifest, mixed mixedRoots) string {
	return fmt.Sprintf("upload %s, this dataset's newest version, %s, so it restores only with --allow-mixed-roots "+
		"(#1713). This sync found no changes, so it writes nothing. The next sync with a change uploads a full version "+
		"of the dataset that restores without it, and so does `cargoship sync --force` now", dataset.UploadID,
		mixed.ofChain())
}

// ofChain says, of the version a sync would build on, how the files of its
// dataset don't share one source root (#1870): the roots its chain records,
// or, of a dataset merged into one manifest, the root it records and a file
// outside it.
func (mr mixedRoots) ofChain() string {
	if len(mr.roots) > 0 {
		return fmt.Sprintf("is of a version chain that records %d source roots (%s)", len(mr.roots), mr.named())
	}
	return fmt.Sprintf("records its source root as %s, but %s of the dataset as of it %s outside it, such as %s, "+
		"since its versions were uploaded from different directories", mr.outside.SourcePath,
		filesCount(mr.outside.Files), isAre(mr.outside.Files), mr.outside.First)
}

// ofThem is "1 of them one", or "n of them many".
func ofThem(n int, one, many string) string {
	if n == 1 {
		return "1 of them " + one
	}
	return fmt.Sprintf("%d of them %s", n, many)
}

// namedList names the first manifest.MaxNamedSkipped of items, then a
// count of the rest.
func namedList(items []string) string {
	return namedListOf(items, len(items))
}

// namedListOf is namedList of total items, of which items are the first
// (#1849 review round 4).
func namedListOf(items []string, total int) string {
	if len(items) > manifest.MaxNamedSkipped {
		items = items[:manifest.MaxNamedSkipped]
	}
	if total <= len(items) {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items, ", "), total-len(items))
}

// uploadList names ids, "upload X" or "uploads X, Y".
func uploadList(ids []string) string {
	if len(ids) == 1 {
		return "upload " + ids[0]
	}
	return "uploads " + strings.Join(ids, ", ")
}

// isAre is "is" for one, "are" otherwise.
func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// hasHave is "has" for one, "have" otherwise.
func hasHave(n int) string {
	if n == 1 {
		return "has"
	}
	return "have"
}

// Delta sources reported in syncRunResult.DeltaSource and fleet.SourceStatus.
const (
	deltaSourceS3    = "s3"
	deltaSourceCache = "cache"
	deltaSourceNone  = "none"
)

// previousManifestResolution is the decision about what this cycle diffs against.
type previousManifestResolution struct {
	manifest *manifest.Manifest
	source   string // deltaSourceS3 | deltaSourceCache | deltaSourceNone
	note     string // non-fatal cache problem worth logging
	err      error  // the previous state exists but can't be read: fail the cycle
	// identity is a cache entry refused only for its age, read for the dataset
	// it names and never diffed against: the full version this cycle uploads
	// continues that dataset (#1454), and is checked against the writer's
	// LastScan (#1639). It is also the dataset of a chain read from S3 with
	// unreachable legacy chunks, which gets a full version too (#1642). nil
	// otherwise.
	identity *manifest.Manifest
	// legacy reports that identity is the dataset of a chain with unreachable
	// legacy chunks (#1642), for what a refusal says of it (#1894), and
	// legacyClause what of that chain a cycle doesn't build on
	// (legacyChunksError.chainClause), "" for the "//" chunks.
	legacy       bool
	legacyClause string
	// fullWarning says, for the heartbeat, why a cycle that read S3 uploads
	// a full version in place of a chain with a version held rooted (#2141,
	// option (c)): legacyChunksError's text. "" otherwise.
	fullWarning string
	// gone is why identity, the version the manifest cache builds on, can't
	// be built on (cachedParentCheck.cause), and dropped the newest version
	// of the dataset drop_encryption leaves (#1641), for what a refusal says
	// of them (#1929 review).
	gone    string
	dropped *manifest.Manifest
	// own is set when identity is this writer's own last version, as its
	// manifest cache names it (#1890 review round 4): the full version
	// continues it. One read from S3 may be another writer's, where two
	// share a writer id.
	own bool
	// newDataset says why a writer that can't read its manifests has no
	// record of the watch path's dataset, so the cycle starts a new one
	// (#1939): its manifest cache has no entry for it, or none it can read
	// the dataset from, or it keeps none. "" otherwise.
	newDataset string
	// unlisted is set when S3 denied the writer the listing of its prefix,
	// so a first cycle, which has nothing to fork, can't be told from one
	// that does (#1961 review): newDatasetWarning says how to grant it.
	unlisted bool
	// expired is an entry refused only for its age, read whole, and the
	// chain of versions it records (#1757): revalidateExpired lists what it
	// names before the cycle diffs against it. nil otherwise.
	expired      *manifest.Manifest
	expiredChain []string
	// expiredStamps are the manifest objects the expired entry records of
	// the versions of expiredChain (#1830).
	expiredStamps map[string]manifest.ObjectStamp
	// recorded is what the entry of a manifest read from the cache, or of
	// expired, records besides it: its S3 time and the versions it judged
	// emptied by a balance are checkCachedParent's (#1861). Of expired
	// refreshed, its chain and stamps are those the refresh records (#2074).
	recorded manifestcache.Recorded
	// refreshed is set when expired was listed as stored and is the manifest
	// diffed against (#1757).
	refreshed bool
	// rewritten are the versions refreshed's re-validation found rewritten
	// (#1757 round 2, rewrittenOrLost), for checkRewrites to record.
	rewritten []*syncParent
}

func (r previousManifestResolution) syncType() string {
	if r.manifest == nil {
		return manifest.SyncTypeFull
	}
	return manifest.SyncTypeIncremental
}

// fullCause says why the cycle uploads a full version in place of one
// built on the version it would build on, for a refusal of the cycle, which
// has no heartbeat warning to say it in (#2483 review, nit 3): a chain with
// a version held rooted (fullWarning), or the version the manifest cache
// builds on can't be built on (gone). "" for any other cycle.
func (r previousManifestResolution) fullCause() string {
	if r.fullWarning != "" {
		return r.fullWarning
	}
	if r.gone != "" {
		return r.gone + ", so this cycle uploads every file again as a full version of the dataset"
	}
	return ""
}

// resolvePreviousManifest picks the manifest to compute this cycle's delta against.
// fromS3 is injected so the decision can be tested without a live S3 client or pipeline.
//
// The ordering is the whole trust argument:
//
//   - force: no previous manifest at all, and the cache is NOT consulted. --force must
//     mean a genuine full re-upload, otherwise there is no way to rebuild from scratch.
//   - S3 first, always: it reflects what is actually stored. The cache only reflects
//     what this agent believes it stored, so it must never override a readable S3.
//     That includes a readable S3 that holds nothing for this source: a first sync.
//   - cache only when S3 denies access: the write-only case this exists for (#1024).
//     It used to be used on ANY error, so a broken chain (an ancestor deleted or
//     lost) hid behind the cache, and the agent kept writing increments on an
//     unrestorable HEAD while the heartbeat said OK. KMS refusing the key of an
//     encrypted manifest the writer may GET is a denial too (#1561, isDenial). The
//     cycle then lists the cached version before building on it (checkCachedParent).
//   - any other S3 error fails the cycle (err): throttling, a KMS failure other than
//     a denial, a corrupt or archived manifest, a broken chain. Guessing would either
//     diff against stale state or re-upload everything as a new chain (#992).
//   - a rejected entry yields no manifest and a note. Failing closed means a needless
//     full re-upload, which costs bandwidth; trusting a bad entry skips files, which
//     loses data.
//
// First, a record beside the entry that the format floor refuses fails the
// cycle, --force too (refusedCacheRecords, #3166 review round 2).
func resolvePreviousManifest(p syncRunParams, fromS3 func() (*manifest.Manifest, error)) previousManifestResolution {
	if err := refusedCacheRecords(p); err != nil {
		return previousManifestResolution{source: deltaSourceNone, err: err}
	}
	if p.force {
		return previousManifestResolution{source: deltaSourceNone}
	}
	pm, err := fromS3()
	switch {
	case err == nil && pm != nil:
		return previousManifestResolution{manifest: pm, source: deltaSourceS3}
	case err == nil || errors.Is(err, errNoPreviousManifest):
		// #1642: a chain with unreachable legacy chunks gets a full version
		// (#1012), which continues the chain's dataset (#1454).
		// #2141, option (c): and so does a chain with a version held
		// rooted, and the heartbeat says why.
		var legacy *legacyChunksError
		if errors.As(err, &legacy) {
			res := previousManifestResolution{source: deltaSourceNone, identity: legacy.dataset, legacy: true,
				legacyClause: legacy.chainClause()}
			if legacy.rooted != nil {
				res.fullWarning = legacy.Error()
			}
			return res
		}
		return previousManifestResolution{source: deltaSourceNone}
	case errors.As(err, new(*rootedChainError)):
		// #2139 review H1: nor on a chain with a version held rooted whose
		// listing failed, other than by S3's refusal (#2483 review, I2).
		return previousManifestResolution{source: deltaSourceNone, err: rootedCycleError(p, err,
			"wait for the next cycle, which lists it again, or "+fleetForceSync(p,
				"to start a new full version that doesn't build on it"))}
	case errors.Is(err, manifest.ErrManifestDowngrade):
		// #1629: a manifest of the chain is refused as a read refuses it, so
		// a version built on it wouldn't restore. The cache doesn't stand in:
		// S3 was read.
		way := fleetForceSync(p, "to start a new full version that doesn't build on it")
		if k := (*manifest.ManifestKeyError)(nil); !p.guardFlagOptIns && errors.As(err, &k) && k.Writer != "" &&
			!errors.As(err, new(*unresolvedAliasError)) { // #2430 review N4: the alias failure leads, alone
			way = fleetTrustKeyWay(k, way) // #2416
		}
		return previousManifestResolution{source: deltaSourceNone, err: parentRefusedError(p, err, way)}
	case !isAccessDenied(err):
		// #1784: the full version the refusal names keeps the watch path's
		// excludes and encryption. #1849: none gets past a manifest under the
		// prefix that can't be read, since every cycle lists them all, so
		// that refusal names the way that does.
		way := "Fix the cause, or " + fleetForceSync(p, "to start a new full version")
		if u := (*manifest.UnreadableManifestsError)(nil); errors.As(err, &u) {
			way = unreadableManifestsWay(u, "cycle of this writer")
		}
		return previousManifestResolution{source: deltaSourceNone, err: fmt.Errorf(
			"cannot read the previous backup state under s3://%s/%s: %w; refusing to back up on top of it "+
				"(the manifest cache stands in only when S3 denies access). %s", p.bucket, p.prefix, err, way)}
	}
	unlisted := listingDenied(err)
	if p.manifestCache == nil {
		return previousManifestResolution{source: deltaSourceNone,
			newDataset: "it keeps no manifest cache (--no-manifest-cache)", unlisted: unlisted}
	}
	pm, rec, err := p.manifestCache.LoadRecorded(cacheKeyFor(p), p.manifestCacheMaxAge)
	switch {
	case err == nil:
		return previousManifestResolution{manifest: pm, source: deltaSourceCache, recorded: rec}
	case errors.Is(err, manifestcache.ErrNotFound):
		// First cycle for this source: a full sync is correct, not a problem.
		// #1939: but after one the entry was lost, and the new dataset forks
		// the path's, so the heartbeat says so.
		return previousManifestResolution{source: deltaSourceNone,
			newDataset: "its manifest cache has no entry for this watch path", unlisted: unlisted}
	default:
		res := previousManifestResolution{source: deltaSourceNone, note: err.Error(), unlisted: unlisted}
		// #1454: an entry refused only for its age still names the dataset, so
		// the full re-upload continues it instead of starting a new one.
		// #3170: not one at an older schema, which the cache discards, as
		// #1586 read it for its dataset.
		id, idErr := p.manifestCache.LoadIdentity(cacheKeyFor(p))
		if idErr == nil {
			res.identity, res.own = id, true
		} else {
			res.newDataset = "its manifest cache entry for this watch path can't be used, nor read for the dataset it names"
		}
		// #1757: an entry refused only for its age is re-validated.
		if errors.Is(err, manifestcache.ErrExpired) {
			if m, rec, xErr := p.manifestCache.LoadExpired(cacheKeyFor(p)); xErr == nil {
				res.expired, res.expiredChain, res.expiredStamps, res.recorded = m, rec.Chain, rec.Stamps, rec
			}
		}
		if rerr := refusedCacheEntry(p, err, idErr); rerr != nil {
			return previousManifestResolution{source: deltaSourceNone, err: rerr}
		}
		return res
	}
}

// refusedCacheRecords is the refusal of the records p's manifest cache keeps
// of its watch path, its entry and, beside it, a pending version, the last
// scan and the versions found rewritten, that the format floor refuses
// (#3166), or nil (cacheFloorRefusal). #3166 review round 2: the cycle read
// each where it needed it, and took one refused for none. A pending version
// refused was a warning, and no version was looked for; a rewrites record
// refused was data gone, and every file was uploaded again as a full
// version; a last scan refused was no count, and written over. So every
// cycle reads them first, and refuses the cycle, exit 1, naming each
// refused, before it uploads or writes anything. --force too, which reads
// the last scan, and writes over the other two.
//
// Round 3: the entry too, and the entry an agent before v0.52.0 kept under
// the watch path as written (p.cacheKeyAsWritten, #1939). The entry was
// refused only where S3 denied the cycle its manifests, and the cache stood
// in for them (refusedCacheEntry); on any other cycle, --force too, the
// cycle stored a version and wrote its entry over the refused one, and
// exited 0. #3170: an entry of a newer schema is a later release's too,
// refused here, and never written over. The entry as written is no longer
// moved to the absolute path's key, which only that agent's release could
// read it for, but it is still looked for: every one is a release's before
// v0.58.0, and a write-only writer that passed over it would start a new
// dataset of the path, which it names, without a word.
func refusedCacheRecords(p syncRunParams) error {
	if p.manifestCache == nil {
		return nil
	}
	k := cacheKeyFor(p)
	_, entry := p.manifestCache.LoadIdentity(k)
	var asWritten error
	if p.cacheKeyAsWritten != "" {
		from := k
		from.SourcePath = p.cacheKeyAsWritten
		_, asWritten = p.manifestCache.LoadIdentity(from)
	}
	_, _, _, pending := p.manifestCache.LoadPending(k)
	_, _, scan := p.manifestCache.LoadLastScan(k)
	_, rewrites := p.manifestCache.LoadRewrites(k)
	var refused []error
	for _, err := range []error{entry, asWritten, pending, scan, rewrites} {
		if floor.Refused(err) {
			refused = append(refused, err)
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return cacheFloorRefusal(p, floor.Join(refused...)) // #3166 review round 8: each way on once
}

// cacheFloorRefusal is the refusal of p's cycle for err, the format floor's
// refusal of records of its manifest cache (#3166), which err names each of
// by its file, with the way on from them. #3166 review round 3: from records
// a later release wrote (floor.ErrNewer), it is to upgrade cargoship, which
// reads them, and nothing here removes or writes over them. From ones a
// release before v0.58.0 wrote (floor.ErrBelow), it is to move them aside,
// and then to write a full version with `cargoship sync --force`.
//
// #3166 review round 7: a join that held a later release's record as well
// gave no way on for the others, and neither did a store it didn't know the
// directory of. Round 8, rule F: each record's refusal gives its way on,
// once (floor.Join), and a later release's is to upgrade; this adds only
// the cycle's steps, after it.
func cacheFloorRefusal(p syncRunParams, err error) error {
	refused := fmt.Errorf("can't use the manifest cache's records for s3://%s/%s: %w", p.bucket, p.prefix, err)
	var below, newer int // what wrote each record err joins
	for _, e := range joinedErrors(err) {
		switch {
		case errors.Is(e, floor.ErrNewer):
			newer++
		case errors.Is(e, floor.ErrBelow):
			below++
		}
	}
	if below == 0 {
		return refused // each says to upgrade cargoship, which reads it
	}
	dir := "the directory it is in"
	if p.manifestCache != nil {
		dir = "the manifest cache directory, " + agentPath(p.manifestCache.Dir())
	}
	force := fleetForceSync(p, "for a new full version of the dataset")
	uploads := belowUploadsStep(p)
	if newer == 0 {
		return fmt.Errorf("%w. To go on with this release, move each file named here out of %s. %s. Then %s", refused,
			dir, uploads, force)
	}
	// #3166 review round 8: a later release's record refuses every cycle
	// of this release, --force too, until cargoship is upgraded, as its
	// refusal says. The step for the others comes after that.
	return fmt.Errorf("%w. After upgrading, move the %s named here as written by a release before %s, which no "+
		"later release reads either, out of %s. %s. Then %s", refused, plural(below, "file", "files"), floor.Release,
		dir, uploads, force)
}

// belowUploadsStep is the step of cacheFloorRefusal's way on for the uploads
// a release before v0.58.0 stored under p's prefix, which it doesn't list,
// as it reads nothing in S3 before it refuses (#3166 review round 10). The
// full version `cargoship sync --force` stores goes past them, a new dataset
// when it can't read them, but every cycle after it of a writer that may
// list the manifests there is refused while one can't be read
// (unreadableManifestsWay), so they go first, with that release.
func belowUploadsStep(p syncRunParams) string {
	return fmt.Sprintf("If s3://%s/%s still holds uploads a release before %s stored, remove each with that release's "+
		"`cargoship delete` too, after restoring what you need from it with that release: a cycle that may list the "+
		"manifests there is refused while one can't be read", p.bucket, p.prefix, floor.Release)
}

// refusedCacheEntry is the refusal of p's manifest cache entry that one of
// errs, the reads of it, says. #1582: an entry a newer cargoship wrote names
// a dataset, but this build can't read it, nor the dataset in S3, so the
// full sync would start a new dataset beside it; LoadIdentity also finds an
// expired entry too new. #3166: one the format floor refuses, as a release
// before v0.58.0 wrote it, or a later release, is cacheFloorRefusal's,
// whose way on from a later release's is to upgrade (#3166 review round 3:
// it was #1582's, which says to remove it). #3170: so is one of a newer
// schema, the last that was #1582's alone (manifestcache's newerSchema).
// refusedCacheRecords refuses such an entry first. nil when none does, and
// the full sync goes on.
func refusedCacheEntry(p syncRunParams, errs ...error) error {
	for _, e := range errs {
		if floor.Refused(e) {
			return cacheFloorRefusal(p, e)
		}
	}
	return nil
}

// markCachedViews judges again, in the views of the dataset prev read from
// the manifest cache, its manifest and its expired one, the files of a
// compacted version of the uploads a prune before v0.52.0 merged into it, as
// a read of the chain from S3 judges them (manifest.MarkCachedView). The
// cache keeps which files those are, and not the verdict of the listing
// that let one be read where its upload stored it, or refused it, which is
// one listing's (the #2704 review, 1 and 2).
func markCachedViews(ctx context.Context, p syncRunParams, prev previousManifestResolution) {
	if p.s3Client == nil {
		return
	}
	if prev.source == deltaSourceCache && prev.manifest != nil {
		manifest.MarkCachedView(ctx, p.s3Client, p.bucket, p.prefix, prev.manifest)
	}
	if prev.expired != nil {
		manifest.MarkCachedView(ctx, p.s3Client, p.bucket, p.prefix, prev.expired)
	}
}

// rootedCycleError is the refusal of an agent cycle to build on a chain with
// a version held rooted, err a *rootedChainError (#2139 review H1). Since
// #2141 (option (c)) a cycle stores a full version instead, unless the
// listing of where that version's objects are failed for any reason but S3's
// refusal (rootedChainError.storesFull, #2483 review, I2). way is how past
// it: the next cycle, or fleetForceSync for a cycle that read S3,
// removeCacheEntry for one on its manifest cache.
func rootedCycleError(p syncRunParams, err error, way string) error {
	return fmt.Errorf("refusing to back up on top of the previous version under s3://%s/%s: %w. To back up this "+
		"source, %s", p.bucket, p.prefix, err, way)
}

// parentRefusedError is the refusal of an agent cycle to build on a version
// whose manifest, or an ancestor's, isn't trusted (#1629). The agent has no
// --trust-plaintext-manifest: every cycle judges the chain again, so only a
// new full version, which builds on nothing, ends the refusals. way is how
// to get one (#1784): fleetForceSync for a cycle that read S3,
// removeCacheEntry for one on its manifest cache.
func parentRefusedError(p syncRunParams, err error, way string) error {
	return fmt.Errorf("refusing to back up on top of the previous version under s3://%s/%s: %w. A version built on it "+
		"wouldn't restore. Find out who wrote that manifest; once you know the dataset is genuine, %s",
		p.bucket, p.prefix, err, way)
}

// fleetTrustKeyWay is the way past the refusal, by the cycle of an agent run
// with a config, of a version sealed under another key than its own, k a
// writer's refusal (#2416), with full the way to a full version
// (fleetForceSync). Its key is the config's s3_config.kms_key_id, so the
// key it sealed under before a move to a new one is listed in the same
// config, in trust_manifest_keys, until a full version under the new key
// exists: each cycle checks the chain it builds on again. #2430 review: a
// move is a new kms_key_id or, for an alias, the alias re-pointed, which
// changes no config, so the way names both; and a --config file isn't
// signed, so it says "the config".
//
// #2518: a refusal of data under a key S3 names none of has no key to list,
// and lists none: the way past is the data's encryption, or the full version.
// #2513 review 2, N-b: it follows "once you know the dataset is genuine,"
// (parentRefusedError), so it leads with what to do.
func fleetTrustKeyWay(k *manifest.ManifestKeyError, full string) string {
	if k.Key == "" {
		return fmt.Sprintf("check how the object the refusal names is stored (aws s3api head-object shows its "+
			"SSEKMSKeyId): the data is under a KMS key S3 didn't name, so no key listed in the config's "+
			"trust_manifest_keys gets past it, and if S3's answer was incomplete, the next cycle asks again. To stop "+
			"building on this version, %s", full)
	}
	return fmt.Sprintf("if %s is a key this writer sealed under before a move to %s (a new s3_config.kms_key_id, or "+
		"the alias it names re-pointed), list it in the config's trust_manifest_keys. Each cycle checks the chain it "+
		"builds on, so keep it listed until a full version sealed under %s exists. To store one, or to stop building "+
		"on this version, %s", k.Key, k.Writer, k.Writer, full)
}

// refuseFleetEncryptionDowngrade is refuseEncryptionDowngrade for an agent
// cycle (#1641), worded for a fleet writer: its encryption is the signed
// config's s3_config.kms_key_id and encrypt_manifest (in flag mode,
// --kms-key-id and --encrypt-manifest), and the agent has no --force. It
// checks the version the cycle builds on, or, when the cache entry expired
// and couldn't be re-validated, the dataset the entry names, which the cycle's full version continues
// (#1454). The manifest judged may be a cache entry no guard
// judged this cycle, so the refusal names no key it records (#2844).
func refuseFleetEncryptionDowngrade(p syncRunParams, prev previousManifestResolution) error {
	m, version := prev.manifest, ""
	if m != nil {
		version = "the version this cycle builds on (upload " + m.UploadID + ")"
	} else if m = prev.identity; m != nil {
		version = "upload " + m.UploadID + ", the newest version of the dataset this cycle's full version continues,"
	}
	if m == nil {
		return nil
	}
	return refuseWeakerEncryption(m, version, fleetEncryptionWay(m), p.enc.kmsKeyID, p.enc.encryptManifest, nil)
}

// fleetEncryptionWay is refuseWeakerEncryption's way past for an agent cycle
// on m: put the setting back, or say in the signed config that dropping it is
// meant (drop_encryption). That is the one remedy (#1762 round 4). `cargoship
// sync --force` doesn't end the refusals of a write-only writer, which can't
// read the encrypted manifests it leaves and stays on its cache, and for a
// writer that can read them it extends the encrypted dataset with a
// plaintext full version, which drop_encryption never does.
func fleetEncryptionWay(m *manifest.Manifest) func(pass, keep string) string {
	return func(pass, keep string) string {
		setting := "s3_config.kms_key_id"
		if pass == "--encrypt-manifest" {
			setting = "encrypt_manifest: true"
		}
		return fmt.Sprintf("set %s in the signed config again (%s in flag mode) %s. To drop it on purpose, set "+
			"drop_encryption: true on this watch path and re-sign the config (--drop-encryption in flag mode): the next "+
			"cycle starts a new dataset with a full version, and %s stays as it is", setting, pass, keep, datasetOf(m))
	}
}

// parentCheck is how a sync judges the versions it builds on (#1629).
type parentCheck struct {
	trust bool      // --trust-plaintext-manifest: refusals become notes
	notes io.Writer // gets what the check couldn't prove; nil drops it
	// trustKeys is --trust-manifest-key: the refusal of an encrypted version
	// sealed under one is a note (#2363), as a read has it.
	trustKeys []string
	// writerKeys is the key the writer stores the version it writes under
	// (--kms-key-id). It builds only on encrypted versions sealed under it or
	// a key of trustKeys (manifest.ManifestStorageGuard.WriterKeys, #2363
	// review 2), so after a move to a new key the old one is trusted while a
	// version sealed under it is in the chain. An alias is resolved to the key
	// it names when the chain has an encrypted version, or the writer seals
	// (resolveWriterKeys, #2363 review), each time a chain is judged.
	writerKeys []string
	// seals is set when the writer seals the version it writes under
	// writerKeys (--encrypt-manifest): that version over a plaintext HEAD is
	// judged as a read of it will judge it
	// (manifest.ManifestStorageGuard.WriterSeals, #2363 review 3).
	seals bool
	// trustIn names where trustKeys are listed, for the writer's notes and
	// refusals ("" for --trust-manifest-key): a fleet agent run with a
	// config takes them from its trust_manifest_keys alone (#2430 review).
	trustIn string
}

// configTrustList is where an agent run with a config lists the keys its
// cycles trust (parentCheck.trustIn, #2416).
const configTrustList = "the config's trust_manifest_keys"

// writerKeysOf is parentCheck.writerKeys for a writer given --kms-key-id
// kmsKeyID; none without one.
func writerKeysOf(kmsKeyID string) []string {
	if kmsKeyID == "" {
		return nil
	}
	return []string{kmsKeyID}
}

// sourcedFetcher reads the version chain of head, the newest version, as a
// restore reads it, also recording in srcs the manifest object each version
// is read from, for the guard (#1629).
//
// #1652: each version is read in either form, so a plaintext version built
// on an encrypted one (`upload --incremental --kms-key-id` without
// --encrypt-manifest wrote that before v0.52.0) finds its parent. Before, the
// chain was read in head's form alone, and that lookup failed.
//
// #1652 review: each version is read first in the form of the version read
// before it (head's, for head's parent), since a chain is mostly of one
// form: one GET a version. Reading the encrypted form first cost a
// plaintext chain four GETs a version of keys that aren't there. A role
// without s3:ListBucket gets 403 for those, so a plaintext chain read as
// AccessDenied, and a role that may skip what it can't read skipped the
// check. readVersion says how each form gives way to the other.
func (s syncManifestStore) sourcedFetcher(head *manifest.Manifest, srcs map[string]manifest.ManifestSource) manifest.ChainFetcher {
	encrypted := head != nil && head.Encryption != nil && head.Encryption.ManifestEncrypted
	return func(ctx context.Context, id string) (*manifest.Manifest, error) {
		m, src, err := s.readVersion(ctx, id, encrypted)
		if err != nil && manifest.IsNotFound(err) {
			// #2486: a parent a release before v0.44.0 stored under
			// /p/uploads/<id>/, which the chain's judgment sees held rooted.
			m, src, err = s.rootedVersionSource(ctx, id)
		}
		if err == nil {
			srcs[id] = src
			encrypted = src.Encrypted
		}
		return m, err
	}
}

// readVersion reads upload id's final manifest as a restore reads it
// (manifest.DownloadFromS3WithSource: the encrypted form, then the plaintext
// one), except that with encryptedFirst unset the plaintext form is tried
// first (#1652 review). It gives way to the restore's read when it isn't
// there, when S3 refuses it, or when it records manifest encryption, which
// the restore refuses when no encrypted form is stored. S3 refuses a GET of a
// key that isn't there with 403 to a role without s3:ListBucket.
//
// With encryptedFirst, an encrypted form S3 refuses gives way to a plaintext
// one that records no manifest encryption, for the same reason. A KMS denial
// doesn't: that encrypted manifest is there.
//
// A plaintext form read first while an encrypted one is stored too, which
// CargoShip never writes, is judged by the guard as the plaintext manifest it
// is (an unauthenticated one beside KMS data is refused), not trusted for the
// encrypted one a restore would read.
func (s syncManifestStore) readVersion(ctx context.Context, id string, encryptedFirst bool) (*manifest.Manifest, manifest.ManifestSource, error) {
	return s.readVersionWith(ctx, id, encryptedFirst, manifest.DownloadOptions{})
}

// readVersionWith is readVersion with opts, for each read it makes (#1796:
// opts.ETag, so the source names the ETag of the object whose bytes it
// parsed).
func (s syncManifestStore) readVersionWith(ctx context.Context, id string, encryptedFirst bool,
	opts manifest.DownloadOptions) (*manifest.Manifest, manifest.ManifestSource, error) {
	if encryptedFirst {
		m, src, err := manifest.DownloadFromS3WithOptions(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id, opts)
		if err == nil || !s3Refused(err) {
			return m, src, err
		}
		pm, psrc, perr := manifest.DownloadPlaintextWithOptions(ctx, s.s3, s.bucket, s.prefix, id, opts)
		if perr == nil && !claimsManifestEncryption(pm) {
			return pm, psrc, nil
		}
		return nil, src, err
	}
	m, src, err := manifest.DownloadPlaintextWithOptions(ctx, s.s3, s.bucket, s.prefix, id, opts)
	switch {
	case err == nil && !claimsManifestEncryption(m):
		return m, src, nil
	case err == nil, manifest.IsNotFound(err), s3Refused(err):
		return manifest.DownloadFromS3WithOptions(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id, opts)
	}
	return nil, src, err
}

// claimsManifestEncryption reports whether plaintext manifest m records
// manifest encryption, which a restore refuses in a plaintext manifest of an
// upload with no encrypted one (#1039).
func claimsManifestEncryption(m *manifest.Manifest) bool {
	e := m.Encryption
	return e != nil && (e.ManifestEncrypted || e.ManifestKMSKeyID != "" || e.EncryptedDEK != "" || e.Algorithm != "")
}

// s3Refused reports whether err is S3 refusing the request, an AccessDenied
// or a 403, as it refuses a GET or HEAD of a key that isn't there to a role
// without s3:ListBucket. A KMS denial (AccessDeniedException) isn't one.
func s3Refused(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden":
			return true
		}
	}
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusForbidden
}

// chainRole is the part of the version guardedChain judges, for what it
// says, and what it does when that version's chain can't be read (#1652).
type chainRole struct {
	// name follows the version's upload ID in what guardedChain says.
	name string
	// skipUnread lets a role that S3 or KMS refuses the chain or the
	// manifest (a write-only one) go on unchecked, told so on parent.notes.
	// Without it, that is an error like any other.
	skipUnread bool
	// fullOnLegacyChunks is set for a role whose caller stores a full
	// version, which builds on nothing, for a chain with a version whose
	// chunks are where a sync doesn't build on them (resolveSyncChain,
	// #1012). guardedChain doesn't refuse such a chain for a version held
	// rooted, which a chunked one is of: that full version restores, as it
	// did before #2132.
	fullOnLegacyChunks bool
	// fullOnRooted is set for a role whose caller stores a full version for
	// a chain with a version held rooted (#2141, option (c)): guardedChain
	// judges the chain as it judges any other, and returns it with the
	// *rootedChainError, which the caller takes for the reason to store one.
	fullOnRooted bool
}

// syncBuildsOn is the role of the version a sync builds on: a refusal it
// can't read is returned, and the agent's cache stands in (#1455).
var syncBuildsOn = chainRole{name: "the version this sync builds on", fullOnLegacyChunks: true, fullOnRooted: true}

// guardedChain resolves the version chain of latest, the newest manifest of
// the source, and judges it as a read of the dataset judges it (#1629): a
// sync that built a version on a chain a read refuses wrote a version that
// doesn't restore, and nothing said so until a restore. latest's own
// manifest object is found with HEAD requests, since the lister read it
// (manifest.LocateManifest). A refusal wraps manifest.ErrManifestDowngrade.
// role names latest in its errors (#1652: `upload --incremental` judges its
// --prev-manifest's chain here too); with role.skipUnread, a chain the role
// can't read all of returns the part it read, newest first, once that is
// judged. The source-root check then checks that part (#1863 review round
// 2): a nil chain left it prev alone, so a chain of A then B after a version
// the role couldn't read wasn't refused, while the note said the versions
// after that one are checked.
func (s syncManifestStore) guardedChain(ctx context.Context, latest *manifest.Manifest, role chainRole) ([]*manifest.Manifest, error) {
	return s.guardedChainRead(ctx, latest, manifest.ManifestSource{}, role)
}

// guardedChainRead is guardedChain for latest read from read, the manifest
// object a lister read it from, with the key KMS reported for an encrypted
// one (#2363); the zero ManifestSource when the caller didn't read it from
// S3. The guard judges an encrypted version by that key, which only a read
// of the manifest shows: one whose read the caller didn't make is read
// again, a GET and a KMS Decrypt. An encrypted read is itself the object
// judged, for no request (#2363 review), and a version read encrypted that
// records no manifest encryption is refused first (refuseUnclaimedSeal).
// Round 2: the writer builds only on encrypted versions sealed under its
// keys, parent.writerKeys with an alias resolved to the key it names
// (resolveWriterKeys), or under a key of parent.trustKeys
// (manifest.ManifestStorageGuard.WriterKeys).
//
// A chain with a version held rooted is a *rootedChainError, returned alone,
// unless role.fullOnRooted: then it is returned with the chain, once the
// chain is judged, for a caller that stores a full version (#2141).
func (s syncManifestStore) guardedChainRead(ctx context.Context, latest *manifest.Manifest, read manifest.ManifestSource,
	role chainRole) ([]*manifest.Manifest, error) {
	chain, _, err := s.guardedChainShown(ctx, latest, read, role)
	return chain, err
}

// chainShows is what the guard that judged a chain shows of how its data is
// stored (#2844), for a refusal to say: the zero value, with no guard, shows
// nothing.
type chainShows struct {
	g *manifest.ManifestStorageGuard
}

// dataKey returns the KMS key the data the chain's newest version decides is
// found stored under (manifest.ManifestStorageGuard.DataKey), "" when nothing
// shows one: no guard, a HEAD that failed, a newest version that is sealed,
// or no such data under a KMS key. It HEADs what the guard's judgment didn't,
// so a caller asks only when it says the key.
func (c chainShows) dataKey(ctx context.Context) string {
	if c.g == nil {
		return ""
	}
	if _, enc, err := c.g.DataKey(ctx); err == nil && enc.KMS() {
		return enc.KMSKeyID
	}
	return ""
}

// guardedChainShown is guardedChainRead, which also returns what the guard
// that judged the chain shows of how its data is stored, when it judged it.
func (s syncManifestStore) guardedChainShown(ctx context.Context, latest *manifest.Manifest, read manifest.ManifestSource,
	role chainRole) ([]*manifest.Manifest, chainShows, error) {
	notes := s.parent.notes
	if notes == nil {
		notes = io.Discard
	}
	unread := func(err error) bool {
		return role.skipUnread && isAccessDenied(err)
	}
	srcs := map[string]manifest.ManifestSource{}
	chain := []*manifest.Manifest{latest}
	if latest.PreviousManifestID != "" {
		// #1652 review: the ancestors read, in chain order, so a role that
		// can't read one still judges the versions after it. One it couldn't
		// read skipped the whole check.
		var read []*manifest.Manifest
		fetch := s.sourcedFetcher(latest, srcs)
		resolved, err := manifest.ResolveChain(ctx, latest, func(fctx context.Context, id string) (*manifest.Manifest, error) {
			m, err := fetch(fctx, id)
			if err == nil {
				read = append(read, m)
			}
			return m, err
		})
		switch {
		case err == nil:
			chain = resolved
		case unread(err):
			oldest := latest
			if len(read) > 0 {
				oldest = read[len(read)-1]
			}
			_, _ = fmt.Fprintf(notes, "⚠️  upload %s, which upload %s, %s, chains to, can't be read (%v), so it and the "+
				"versions before it aren't checked as a restore would check them; the %d after it are\n",
				oldest.PreviousManifestID, latest.UploadID, role.name, err, len(read)+1)
			chain = append(chain, read...)
		default:
			return nil, chainShows{}, fmt.Errorf("resolve the version chain of upload %s, %s: %w", latest.UploadID, role.name, err)
		}
	}
	// #2139 review H1: a version built on a chain with a version held rooted
	// wouldn't restore that version's files (#2141). Review of 7f3f385a, M1:
	// one moved to the current layout is built on as before, so this runs
	// before the guard, which reads the chain's keys. A chain a sync stores a
	// full version for (#1012) isn't refused: nothing is built on it. #2141,
	// option (c): nor, for a role that stores a full version for it
	// (fullOnRooted), is a chain with a version held rooted. It is judged as
	// any other, and returned with the refusal, which says why. #2483 review,
	// I2: unless the listing of where that version's objects are failed for
	// any reason but S3's refusal (storesFull): that is refused, to be
	// retried.
	builtOn := !role.fullOnLegacyChunks || !hasUnreachableLegacyChunks(chain)
	var rooted *rootedChainError
	if err := refuseRootedChain(ctx, s.s3, s.bucket, s.prefix, chain, latest, role); err != nil && builtOn {
		rooted = err.(*rootedChainError)
	}
	if rooted != nil && (!role.fullOnRooted || !rooted.storesFull()) {
		return nil, chainShows{}, rooted
	}
	// #2363 review: an encrypted manifest the caller read latest from is the
	// object judged, as a read of the dataset reads it. locateManifest finds
	// the object of the form latest's content records, which whoever sealed
	// it chose: one sealed under another key that records no encryption,
	// beside a plaintext decoy, had the decoy judged, and the content of the
	// object read built on.
	src := read
	if !read.Encrypted || read.Key == "" {
		var err error
		src, err = s.locateManifest(ctx, latest, role)
		if err == nil && src.Encrypted {
			src, err = s.sealedSource(ctx, latest, src, role)
		}
		if err != nil {
			if unread(err) {
				_, _ = fmt.Fprintf(notes, "⚠️  the manifest of upload %s, %s, can't be read (%v), so its version chain isn't "+
					"checked as a restore would check it\n", latest.UploadID, role.name, err)
				return nil, chainShows{}, nil
			}
			return nil, chainShows{}, err
		}
	}
	srcs[latest.UploadID] = src
	// #2363 review: what a version read encrypted holds must say so.
	// CargoShip seals only a manifest that records its encryption, and sync
	// judges the encryption of what it writes against what the version it
	// builds on records (refuseEncryptionDowngrade). Round 2: before the
	// guard, which takes no request for it either, since no key trusted gets
	// past this: the guard's refusal of the same version said to trust its key.
	if err := refuseUnclaimedSeal(chain, srcs, role); err != nil {
		return nil, chainShows{}, err
	}
	writerKeys, unresolved := s.resolveWriterKeys(ctx, notes, latest, srcs)
	// #2363; #2430 review: TrustListedIn names where trustKeys come from.
	guard := manifest.NewManifestStorageGuard(s.s3, s.bucket, s.prefix, latest.UploadID).
		Chain(manifest.NewReadChain(s.prefix, chain, srcs)).Trust(s.parent.trust).
		TrustKeys(s.parent.trustKeys).TrustListedIn(s.parent.trustIn).WriterKeys(writerKeys).WriterSeals(s.parent.seals)
	if s.kms != nil {
		guard.AliasResolver(s.kms) // #2582 review round 2, B1
	}
	if err := guard.CheckChain(ctx); err != nil {
		if unresolved != "" && errors.Is(err, manifest.ErrManifestKeyNotTrusted) {
			// #2363 review 3: the failure leads, as trusting a key isn't its
			// remedy.
			return nil, chainShows{}, &unresolvedAliasError{err: fmt.Errorf("upload %s, %s: %s. Without the key the alias names, "+
				"this writer can't tell a version sealed under it from one sealed under another, so it refuses each: %w",
				latest.UploadID, role.name, unresolved, err)}
		}
		return nil, chainShows{}, fmt.Errorf("upload %s, %s: %w", latest.UploadID, role.name, err)
	}
	for _, n := range guard.Notes() {
		_, _ = fmt.Fprintf(notes, "⚠️  %s\n", n)
	}
	if rooted != nil {
		return chain, chainShows{guard}, rooted
	}
	return chain, chainShows{guard}, nil
}

// unresolvedAliasError is guardedChainRead's refusal of a chain judged
// without the key the writer's alias names, which couldn't be resolved
// (#2363 review 3). Trusting a key isn't its remedy, so a fleet cycle's
// refusal of it adds no trust_manifest_keys advice (#2430 review N4).
type unresolvedAliasError struct{ err error }

func (e *unresolvedAliasError) Error() string { return e.err.Error() }
func (e *unresolvedAliasError) Unwrap() error { return e.err }

// sealedSource returns latest's encrypted manifest object, which
// locateManifest found as src, with the KMS key it is sealed under, from a
// read of it now (#2363), for a caller that didn't read it: a GET and a KMS
// Decrypt. A read that finds no encrypted manifest there is an error: it was
// replaced since it was found.
func (s syncManifestStore) sealedSource(ctx context.Context, latest *manifest.Manifest, src manifest.ManifestSource,
	role chainRole) (manifest.ManifestSource, error) {
	_, again, err := s.readVersion(ctx, latest.UploadID, true)
	switch {
	case err != nil:
		return manifest.ManifestSource{}, fmt.Errorf("read the encrypted manifest of upload %s, %s: %w", latest.UploadID,
			role.name, err)
	case !again.Encrypted:
		return manifest.ManifestSource{}, fmt.Errorf("upload %s, %s: its encrypted manifest s3://%s/%s was found, but a "+
			"read of it found s3://%s/%s, a plaintext one: it was replaced since", latest.UploadID, role.name, src.Bucket,
			src.Key, again.Bucket, again.Key)
	}
	return again, nil
}

// refuseUnclaimedSeal refuses a version of chain that was read from an
// encrypted manifest object (srcs) but records no manifest encryption (#2363
// review): CargoShip seals only a manifest that records it (#163), so
// someone else sealed this one, and its content may record weaker
// encryption than the dataset's, which a writer would then write under. No
// key trusted gets past it.
func refuseUnclaimedSeal(chain []*manifest.Manifest, srcs map[string]manifest.ManifestSource, role chainRole) error {
	for _, m := range chain {
		if src := srcs[m.UploadID]; src.Encrypted && (m.Encryption == nil || !m.Encryption.ManifestEncrypted) {
			return &unclaimedSealError{uploadID: m.UploadID, role: role.name, src: src}
		}
	}
	return nil
}

// unclaimedSealError is refuseUnclaimedSeal's refusal of upload uploadID, of
// the chain of the version role names, read from its encrypted manifest
// object src. It wraps manifest.ErrManifestDowngrade.
type unclaimedSealError struct {
	uploadID, role string
	src            manifest.ManifestSource
}

func (e *unclaimedSealError) Error() string {
	return fmt.Sprintf("%v: %s", manifest.ErrManifestDowngrade,
		unclaimedSealText(fmt.Sprintf("upload %s, of the chain of %s,", e.uploadID, e.role), e.src))
}

// unclaimedSealText says of subject, a version read from its encrypted
// manifest object src whose content records no manifest encryption, why
// what it records isn't trusted: the words of every refusal of one
// (unclaimedSealError's, prune's), so they can't drift apart (#2463).
func unclaimedSealText(subject string, src manifest.ManifestSource) string {
	sealed := ""
	if src.KeyID != "" {
		sealed = ", sealed under KMS key " + src.KeyID
	}
	return fmt.Sprintf("%s was read from its encrypted manifest s3://%s/%s%s, but what it holds records no manifest "+
		"encryption. CargoShip seals only a manifest that records it, so this one wasn't written by CargoShip, and what "+
		"it records of the dataset's encryption isn't trusted", subject, src.Bucket, src.Key, sealed)
}

// Unwrap returns manifest.ErrManifestDowngrade.
func (e *unclaimedSealError) Unwrap() error { return manifest.ErrManifestDowngrade }

// resolveWriterKeys returns parent.writerKeys with each alias resolved to the
// key ARN it names now (encryption.ResolveKey: one KMS GenerateDataKey,
// which a writer that seals under the alias is allowed), when a version of
// the chain read (srcs) has an encrypted manifest (#2363 review): KMS
// reports the key ARN a manifest is sealed under, which an alias never
// matched, so every version sealed under the alias was refused. A writer
// that seals (parent.seals) resolves it over a plaintext chain too (#2363
// review 4): the version it would seal over a plaintext HEAD is judged by
// the key of the data below it, which S3 reports as a key ARN, so an alias
// writer that turned --encrypt-manifest on over its own plaintext dataset
// was refused, its own key named as one that may mean tampering. A key ARN or
// key ID takes no request. It is resolved each time a chain is judged: up to
// twice a run, for `upload --incremental` and `cargoship resume`.
//
// The alias's earlier targets aren't writer keys. Nothing a version records
// ties it to the alias but its sealed content's manifest_kms_key_id, which
// anyone who seals one under another key may write too; so after the alias
// is re-pointed, the versions under an earlier target need that key trusted
// (--trust-manifest-key), as an ARN writer's do after a move to a new key
// (#2363 review 2). An alias that can't be resolved stays as it is, matching
// no key, said on notes; unresolved says so for a refusal.
//
// #2582 review round 3, N1: each alias resolved is kept too, after the keys,
// as the writer gives it: a plaintext version this writer wrote records it
// so, and the guard judges that record as this writer's own key
// (manifest.ManifestStorageGuard.WriterKeys). A write-only writer, which S3
// refuses each HEAD of data, is judged by that record alone, and may make no
// kms:DescribeKey to resolve it, so one given an alias was refused each cycle
// that sealed over its own plaintext versions.
func (s syncManifestStore) resolveWriterKeys(ctx context.Context, notes io.Writer, latest *manifest.Manifest,
	srcs map[string]manifest.ManifestSource) (keys []string, unresolved string) {
	keys = s.parent.writerKeys
	sealed := slices.ContainsFunc(slices.Collect(maps.Values(srcs)), func(src manifest.ManifestSource) bool { return src.Encrypted })
	if !slices.ContainsFunc(keys, func(k string) bool { return !encryption.NamesOneKey(k) }) || (!sealed && !s.parent.seals) {
		return keys, ""
	}
	keys = slices.Clone(keys)
	var given []string // each alias resolved, as given (N1)
	for i, k := range keys {
		if encryption.NamesOneKey(k) {
			continue
		}
		resolved, err := encryption.ResolveKey(ctx, s.kmsClient(), k, encryption.ManifestIdentity{UploadID: latest.UploadID})
		if err != nil {
			unresolved = fmt.Sprintf("--kms-key-id %s is an alias, and it couldn't be resolved to the key it names: %v. "+
				"Give the key's ARN, not an alias, so a version sealed under it is built on as this writer's", k, err)
			_, _ = fmt.Fprintf(notes, "⚠️  %s\n", unresolved)
			continue
		}
		keys[i] = resolved
		given = append(given, k)
	}
	return append(keys, given...), unresolved
}

// locateManifest finds latest's own manifest object, of the form latest
// records, with HEAD requests (manifest.LocateManifest).
//
// #1652: a version that records an encrypted manifest, of which only a
// plaintext one is stored, is refused as manifest.CheckWrittenManifest
// refuses it, with manifest.ErrManifestDowngrade: CargoShip never writes
// that, so the plaintext one may have replaced the encrypted one. It was
// "has no manifest", which no retry gets past. #1652 review: only when no
// encrypted one is there; a HEAD that failed otherwise (a 500, a timeout)
// doesn't show that, and is returned. Round 3: or when S3 refused it, as it
// refuses a HEAD of a key that isn't there to a role without s3:ListBucket.
// That refusal was returned, which a role that can't read the manifest goes
// on past, so the plaintext one in its place was built on unchecked.
func (s syncManifestStore) locateManifest(ctx context.Context, latest *manifest.Manifest, role chainRole) (manifest.ManifestSource, error) {
	encrypted := latest.Encryption != nil && latest.Encryption.ManifestEncrypted
	src, err := manifest.LocateManifest(ctx, s.s3, s.bucket, s.prefix, latest.UploadID, encrypted)
	if err == nil {
		return src, nil
	}
	if encrypted && (noManifestThere(err) || s3Refused(err)) {
		if plain, perr := manifest.LocateManifest(ctx, s.s3, s.bucket, s.prefix, latest.UploadID, false); perr == nil {
			return manifest.ManifestSource{}, fmt.Errorf("%w: upload %s, %s, was written with an encrypted manifest, but "+
				"s3://%s holds only a plaintext one, s3://%s/%s. Nothing authenticates a plaintext manifest, so it may have "+
				"replaced the encrypted one, written by someone who can't use the key: it is not trusted",
				manifest.ErrManifestDowngrade, latest.UploadID, role.name, plain.Bucket, plain.Bucket, plain.Key)
		}
	}
	return manifest.ManifestSource{}, fmt.Errorf("find the manifest of upload %s, %s: %w", latest.UploadID, role.name, err)
}

// noManifestThere reports whether err, from manifest.LocateManifest, is its
// "has no manifest": every HEAD it made found nothing. Its other errors wrap
// the HEAD's that failed; that one wraps nothing.
func noManifestThere(err error) bool {
	return err != nil && errors.Unwrap(err) == nil
}

// isAccessDenied reports whether err is S3 refusing the request: what a
// write-only identity gets for a List or a Get. A KMS denial on an SSE-KMS object
// also comes back from S3 as AccessDenied.
//
// #1455: an error that holds several, as manifest.UnreadableManifestsError does
// (one per manifest it couldn't read), is a denial only when every one of them
// is. errors.As found a denial among them even when another manifest was
// corrupt, so the cache stood in for a dataset S3 holds but can't read.
func isAccessDenied(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			errs := multi.Unwrap()
			for _, inner := range errs {
				if !isAccessDenied(inner) {
					return false
				}
			}
			return len(errs) > 0
		}
		if isDenial(e) {
			return true
		}
	}
	return false
}

// isDenial reports whether e itself, not anything it wraps, is S3's access
// denial: an API error coded AccessDenied, or Forbidden, the code of a HEAD's
// 403, which has no body to say why. Or KMS's, AccessDeniedException (#1561):
// the write-only policy lets a writer GET its own manifests, but its
// kms:Decrypt is only through S3, so KMS refuses it the key of an
// --encrypt-manifest one. That manifest is as unreadable to it as one S3
// refuses, and its cache stands in, as it always did; counting the refusal as
// any other failure failed every cycle.
//
// #1778: an S3 error is judged by its code alone. The comment said any HTTP
// 403 was a denial, but S3's *s3shared.ResponseError unwraps straight to the
// API error, past the *awshttp.ResponseError it embeds, so the status check
// below never sees one; it matches only a bare *awshttp.ResponseError, as
// another service's client may return. That is what keeps a 403 that is no
// refused permission (SignatureDoesNotMatch, RequestTimeTooSkewed,
// InvalidAccessKeyId) from being taken for one, as #1777's s3:ListBucket
// remedy relies on.
func isDenial(e error) bool {
	if apiErr, ok := e.(smithy.APIError); ok {
		switch apiErr.ErrorCode() {
		case "AccessDenied", "Forbidden", "AccessDeniedException":
			return true
		}
	}
	respErr, ok := e.(*awshttp.ResponseError)
	return ok && respErr.HTTPStatusCode() == http.StatusForbidden
}

// cacheKeyFor builds the manifest-cache key for a sync. p.prefix is already
// writer-folded, so two writers sharing a bucket cannot read each other's entries.
func cacheKeyFor(p syncRunParams) manifestcache.Key {
	return manifestcache.Key{
		Bucket:     p.bucket,
		Prefix:     p.prefix,
		SourcePath: p.sourcePath,
		WriterID:   p.writerID,
	}
}

// newDatasetWarning says, for the heartbeat, that a cycle of a writer that
// can't read its manifests starts a new dataset of the watch path, and why
// (#1939); "" when why is. Right on the path's first cycle, it forks the
// dataset after one, as when the writer's manifest cache entry is lost, and
// the cycle said nothing of it.
//
// #1961 review: unlisted is set when S3 denied the writer the listing of its
// prefix too. A writer that may list it sees that nothing is stored on its
// first cycle, and says nothing; one that may not can't tell, so it says this
// on every first cycle, and how to grant the listing.
func newDatasetWarning(p syncRunParams, why string, unlisted bool) string {
	if why == "" {
		return ""
	}
	w := fmt.Sprintf("this writer can't read its manifests under s3://%s/%s, and %s, so this cycle starts a new "+
		"dataset of the watch path, with a full version. That is right on the path's first cycle. After one, the "+
		"versions before are in another dataset, which this one doesn't build on, and a restore of this one has only "+
		"the files this cycle found (#1939)", p.bucket, p.prefix, why)
	if unlisted {
		w += ". S3 denied this writer the listing of its prefix as well, so it can't tell a first cycle, with nothing " +
			"stored to fork, from a later one. Give its role the policy `cargoship ghostship iam-policy --write-only` " +
			"prints, as `ghostship init --mint` does, which lists its own prefix"
	}
	return w
}

// listingDenied reports whether err is S3 denying a listing (ListObjectsV2),
// as a role without s3:ListBucket on the writer's prefix is denied, rather
// than a read of an object (#1961 review).
func listingDenied(err error) bool {
	var op *smithy.OperationError
	return isAccessDenied(err) && errors.As(err, &op) && op.Operation() == "ListObjectsV2"
}

func prevUploadID(m *manifest.Manifest) string {
	if m != nil {
		return m.UploadID
	}
	return ""
}

// ghostshipPipelineParams builds the pipeline inputs for one agent cycle.
//
// Extracted from runOneSync so the defaults it hard-codes are testable: runOneSync
// itself needs S3, a delta and a manifest chain, so the only thing that could be
// asserted about it before was nothing. #725 is exactly the bug that hides in an
// untestable struct literal — FileChecksums sat at Go's zero value on this path
// for as long as the path existed.
func ghostshipPipelineParams(p syncRunParams, includeFiles []string, syncType, previousUploadID string,
	deletedPaths []string, datasetID string, versionOrdinal int) syncPipelineParams {
	return syncPipelineParams{
		bucket:           p.bucket,
		prefix:           p.prefix,
		region:           p.region,
		writerID:         p.writerID,
		storageClass:     p.storageClass,
		tagChunks:        p.tagChunks, // #1077
		shardCount:       p.shardCount,
		shardStrategy:    p.shardStrategy,
		compressionLevel: p.compressionLevel,
		chunkFlags:       p.chunkFlags, // #1647
		sourcePath:       p.sourcePath,
		sourceLink:       p.sourceLink, // #1359: the followed watch path
		includeFiles:     includeFiles,
		excludePatterns:  p.excludePatterns,
		// #725: ALWAYS on for the ghostship agent, and deliberately not a config
		// knob. An unattended, write-only writer is the last place that should
		// silently lose per-file verifiability: nobody is watching it, its data sits
		// longest, and its own identity cannot read objects back to check them. A
		// signed config should not be able to quietly downgrade an integrity
		// guarantee either. The cost is ~0.35s of CPU per GB (sha256 measured at
		// ~2.9 GB/s here) against an upload path measured at 58 MB/s on the
		// deployment that motivated this — roughly 2%, and overlapped with transfer.
		fileChecksums:    true,
		syncType:         syncType,
		previousUploadID: previousUploadID,
		deletedPaths:     deletedPaths,
		datasetID:        datasetID,
		versionOrdinal:   versionOrdinal,
		s3Client:         p.s3Client,
		enc:              p.enc, // #990
		ghostship:        true,  // #1625 review round 3
		trackDeletes:     p.trackDeletes,
		allowEmptySource: p.allowEmptySource, // #1959 review round 2
		maxDeletePercent: p.maxDeletePercent, // #1959 review round 2
	}
}
