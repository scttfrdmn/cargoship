package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// syncRunParams carries the inputs for one headless incremental sync cycle (#604).
// It mirrors the inputs `cargoship sync` resolves from flags; the daemon
// (`cargoship ghostship run`) reuses it to drive the same real engine on an
// interval. prefix is already writer-folded (see pipeline.WriterPrefix).
type syncRunParams struct {
	s3Client         *s3.Client
	bucket           string
	prefix           string
	sourcePath       string
	region           string
	writerID         string
	storageClass     string
	tagChunks        bool // #1077: opt-in lifecycle tag (ghostship run --tag-chunks / tag_chunks)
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
	// --max-delete-percent), so its refusals name those, not the config's
	// keys.
	guardFlagOptIns bool
	// #710: patterns from the signed config's watch_paths[].exclude_patterns. Matched
	// per path segment relative to the source, so a directory pattern excludes its
	// whole subtree.
	excludePatterns []string
	force           bool
	dryRun          bool
	projectID       string        // #629: cost/cap attribution key (ghostship: the writer id)
	costMgr         *cost.Manager // #629: pre-write cap gate; nil = enforcement off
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

	// P1: local manifest cache. A write-only identity cannot GET its own previous
	// manifest, so without this the delta is always computed against nil and every
	// cycle re-uploads the whole source. nil disables the cache entirely.
	manifestCache       *manifestcache.Store
	manifestCacheMaxAge time.Duration // 0 = manifestcache.DefaultMaxAge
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
	// budget (#991), for the caller to log. The bytes are in S3 either way.
	CostNote string
	// ParentWarning says, for the heartbeat, that the version this cycle
	// would have built on was gone, so it uploaded a full version, or that
	// it couldn't be confirmed (#1561). Empty otherwise.
	ParentWarning string
	// ScanWarning says, for the heartbeat, that this cycle's scan found
	// more than max_delete_percent fewer files than the writer's cycles last
	// found, so the count a full version is checked against stays as it was,
	// or that the record of that count couldn't be used (#1639 review). Empty
	// otherwise.
	ScanWarning string
}

// runOneSync performs exactly one incremental-sync cycle headlessly (no prints, no
// prompts): download the previous manifest (unless forced) → scan → compute delta →
// short-circuit on no-changes/dry-run → resolve the dataset version → build the sync
// pipeline config → run the real pipeline. It is the same sequence `cargoship sync`
// performs, factored for reuse by the ghostship daemon. Unlike the sync command it
// also treats a non-Success pipeline result as an error, so a daemon cycle that
// fails is surfaced rather than silently logged as done.
func runOneSync(ctx context.Context, p syncRunParams) (*syncRunResult, error) {
	store := syncManifestStore{s3: p.s3Client, kms: p.enc.kmsClient, bucket: p.bucket, prefix: p.prefix}
	prev := resolvePreviousManifest(p, func() (*manifest.Manifest, error) {
		// #691: the newest manifest lists only ITS OWN increment, so diffing against it
		// marks everything stored by earlier versions as New and re-uploads the dataset.
		// Resolve the chain to the effective dataset first — the same view restore and
		// verify already use, and the same lookup `cargoship sync` makes (#992).
		return resolveSyncPredecessor(ctx, store, p.sourcePath)
	})
	if prev.err != nil {
		return nil, prev.err
	}
	// #1757: an entry refused only for its age is listed against what is
	// stored. When everything it names is, it is refreshed and the cycle
	// chains on as before; otherwise the cycle uploads a full version, as it
	// did at every expiry, and says what that version leaves out.
	var expiry expiredCheck
	if prev.expired != nil {
		var err error
		if prev, expiry, err = revalidateExpired(ctx, p, prev); err != nil {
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
		prev = previousManifestResolution{source: deltaSourceNone, note: prev.note}
		expiry = expiredCheck{} // a new dataset: it leaves nothing of the old one out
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
	parentWarning := dropWarning
	switch {
	case previousManifest != nil && deltaSource == deltaSourceS3:
		var err error
		if parent, err = snapshotSyncParent(ctx, p.s3Client, p.bucket, p.prefix, previousManifest.UploadID); err != nil {
			return nil, err
		}
		// #1638: a version an interrupted delete left without its data is
		// refused, every cycle, until it is deleted: the cycle after that
		// builds on the version before it.
		if err := parent.checkData(previousManifest); err != nil {
			return nil, err
		}
	case previousManifest != nil && deltaSource == deltaSourceCache:
		cp, err := checkCachedParent(ctx, p, previousManifest)
		if err != nil {
			return nil, err
		}
		parent, parentWarning = cp.parent, cp.warning
		if cp.gone {
			// The cached manifest is the dataset as the deleted version left
			// it: diffed against, it would leave out what only that version
			// stored. It names the dataset and the version, so the full
			// version continues it (manifest.NextFullVersion, #1454).
			prev.identity = previousManifest
			previousManifest = nil
			syncType = manifest.SyncTypeFull
			deltaSource = deltaSourceNone
		}
	}
	writeClient := parent.guard(p.s3Client)

	// #716: the delta must see the same tree the uploader will, or excluded files are
	// reported New forever and every cycle writes an empty manifest version.
	tree, err := manifest.ScanLocalTree(p.sourcePath, p.excludePatterns)
	if err != nil {
		return nil, fmt.Errorf("scan local files: %w", err)
	}
	// #1239: a source whose entries were all skipped (symlinks, FIFOs) backs up
	// nothing. The cycle fails rather than reporting no changes forever.
	if err := tree.NothingToUpload(p.sourcePath); err != nil {
		return nil, fmt.Errorf("scan local files: %w", err)
	}
	localFiles := tree.Files

	delta, err := manifest.ComputeDelta(localFiles, previousManifest, &manifest.SyncOptions{
		UseChecksum:  p.useChecksum,
		TrackDeletes: p.trackDeletes,
	})
	if err != nil {
		return nil, fmt.Errorf("compute delta: %w", err)
	}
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
	case previousManifest != nil:
		guardErr = guard.Check(p.sourcePath, len(localFiles), previousManifest, delta)
	case prev.identity != nil:
		// #1639: a full version that continues the dataset, after the cache
		// entry expired or the cached version was deleted, leaves out what
		// the scan doesn't find. It is checked against the anchor of what
		// this writer's cycles found, not against the dataset, which keeps
		// every path it ever saw when the writer doesn't track deletes.
		guardErr = scan.checkFull(guard, p.sourcePath, len(localFiles))
	default:
		guardErr = guard.Check(p.sourcePath, len(localFiles), nil, nil)
	}
	if guardErr != nil {
		return nil, guardErr
	}
	if w := expiry.warning(p, localFiles); w != "" && parentWarning != "" {
		parentWarning += "; " + w
	} else if w != "" {
		parentWarning = w
	}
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
			DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning}
		if !p.dryRun {
			res.recordScan(scan, guard, p.sourcePath, len(localFiles), previousManifest == nil, len(delta.Deleted), time.Now())
		}
		return res, nil
	}
	if p.dryRun {
		return &syncRunResult{Delta: delta, SyncType: syncType, PrevUploadID: prevUploadID(previousManifest),
			DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning}, nil
	}

	// #1018: only deletions. Record them as a version of their own; the pipeline
	// can't, because an empty include list uploads everything.
	if len(delta.GetChangedFiles()) == 0 && previousManifest != nil {
		datasetID, versionOrdinal := manifest.NextVersion(ctx, previousManifest, datasetFetch)
		m, err := writeDeletionOnlyVersion(ctx, writeClient, deletionOnlyVersion{
			bucket: p.bucket, prefix: p.prefix, region: p.region, sourcePath: p.sourcePath, sourceLink: p.sourceLink, writerID: p.writerID,
			previousUploadID: previousManifest.UploadID, deleted: delta.Deleted,
			datasetID: datasetID, versionOrdinal: versionOrdinal, enc: p.enc,
		})
		if err != nil {
			if refused := refusedVersion(ctx, p.s3Client, p.bucket, p.prefix, "", []error{err}); refused != nil {
				return nil, refused
			}
			return nil, err
		}
		res := &syncRunResult{Delta: delta, Result: &pipeline.Result{Success: true, UploadID: m.UploadID},
			SyncType: syncType, PrevUploadID: previousManifest.UploadID, DeltaSource: deltaSource, CacheNote: cacheNote,
			ParentWarning: parentWarning}
		cacheEffective(p, res, m, previousManifest)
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
	if id, ord, ok := manifest.NextFullVersion(ctx, prev.identity, nil); previousManifest == nil && ok {
		datasetID, versionOrdinal = id, ord
	}

	pc := newSyncPipelineConfig(ghostshipPipelineParams(p, includeFiles, syncType,
		previousUploadID, delta.Deleted, datasetID, versionOrdinal))
	pc.S3Client = writeClient // #1506
	pc.MagikaConfig = magikaConfigFromViper()

	// #629: pre-write cap gate — refuse a cycle that would exceed this writer's
	// configured volume quota / cost budget, before any bytes move. #1294: the
	// changed files are one object each when the pipeline stores them directly.
	if p.costMgr != nil {
		var deltaBytes int64
		for _, f := range delta.GetChangedFiles() {
			deltaBytes += f.Size
		}
		load := budgetLoad{sizeGB: float64(deltaBytes) / (1024 * 1024 * 1024),
			objects: gateObjects(ctx, pc, p.sourcePath, len(includeFiles))}
		if err := enforceBudgetCaps(ctx, p.costMgr, p.projectID, cargoconfig.StorageClass(p.storageClass), p.region, load); err != nil {
			return nil, err
		}
	}

	pipe, err := pipeline.NewPipeline(pc)
	if err != nil {
		return nil, fmt.Errorf("create pipeline: %w", err)
	}
	result, err := pipe.Run(ctx, p.sourcePath)
	if err != nil {
		return nil, fmt.Errorf("sync run: %w", err)
	}
	res := &syncRunResult{Delta: delta, Result: result, SyncType: syncType, PrevUploadID: previousUploadID,
		DeltaSource: deltaSource, CacheNote: cacheNote, ParentWarning: parentWarning}
	if !result.Success {
		// Do NOT cache a partial upload. Its manifest would list files as stored that
		// never landed, and the next delta would skip them forever — the one failure mode
		// of this feature that loses data rather than wasting bandwidth.
		if refused := refusedVersion(ctx, p.s3Client, p.bucket, p.prefix, result.UploadID, result.Errors); refused != nil {
			return res, refused // #1506
		}
		// #1622: with the first error's text, since the pipeline doesn't print
		// an unconfirmed manifest's; the agent logs it and puts it in the
		// heartbeat. The next cycle is the rerun.
		if len(result.Errors) > 0 {
			return res, fmt.Errorf("sync completed with %d error(s): %v", len(result.Errors), result.Errors[0])
		}
		return res, fmt.Errorf("sync completed with %d error(s)", len(result.Errors))
	}

	// #991: record what this cycle stored against the writer, so its quota
	// fills. The gate above used to be the only budget call, so a per-writer
	// quota never filled. Only into an existing budget store: an agent with no
	// budget doesn't start writing one.
	if p.costMgr != nil && budgetStoreExists() {
		if err := p.costMgr.RecordCompletedUpload(ctx, result.UploadID, result.TotalBytes, result.StoredObjects(),
			cargoconfig.StorageClass(p.storageClass), p.region, result.UploadID, p.projectID, nil); err != nil {
			res.CostNote = err.Error()
		}
	}

	// Record what this cycle stored so the next one has a previous manifest even without
	// read access. Best-effort: a cache failure costs a future full re-upload, so it must
	// not fail a cycle whose bytes are already safely in S3.
	if p.manifestCache != nil {
		if m := pipe.GetManifest(); m != nil {
			cacheEffective(p, res, m, previousManifest)
		} else {
			res.CacheNote = "pipeline reported success but exposed no manifest to cache"
		}
	}
	res.recordScan(scan, guard, p.sourcePath, len(localFiles), previousManifest == nil, len(delta.Deleted), time.Now())
	return res, nil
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
	// refreshed is set when the cycle refreshed an expired manifest cache
	// entry (#1757): it vouches for the dataset as a full version does.
	refreshed bool
}

// loadWriterScan reads p's LastScan record. One that can't be used is no
// record, with a note for the heartbeat, never a count of 0.
func loadWriterScan(p syncRunParams) writerScan {
	if p.manifestCache == nil {
		return writerScan{}
	}
	ws := writerScan{store: p.manifestCache, key: cacheKeyFor(p)}
	last, ok, err := p.manifestCache.LoadLastScan(ws.key)
	if err != nil {
		ws.note = fmt.Sprintf("the record of how many files this writer's cycles found can't be used, so it was "+
			"taken as no record, which checks a full version only for an empty source, and the next cycle that "+
			"finds files records a new one: %v", err)
		return ws
	}
	ws.last, ws.ok = last, ok
	return ws
}

// checkFull guards a full version that continues the dataset (#1639): against
// the record's anchor, or, with no record, for an empty source only.
func (ws writerScan) checkFull(g manifest.DeletionGuard, root string, scanned int) error {
	if !ws.ok {
		return g.Check(root, scanned, nil, nil)
	}
	return g.CheckScan(root, scanned, ws.last.Anchor, ws.last.AnchorAt, ws.store.LastScanPath(ws.key))
}

// raise records, before the cycle writes its version, that its scan of root
// found scanned files, when that is more than the record's anchor (#1639
// round 4). The record otherwise moves only once the version is written, so
// an agent that died in between lost the rise, and once the source lost
// what it gained, the full version at expiry dropped it. Raising the anchor
// early can only refuse a full version, never let one through. An empty
// scan never moves the record. It returns a cache note when the record
// can't be written.
func (ws writerScan) raise(scanned int, now time.Time) string {
	if ws.store == nil || scanned == 0 {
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
		return "record the count of files this cycle found before writing its version: " + err.Error()
	}
	return ""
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
		note := "save the count of files this cycle found: " + err.Error()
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
// agent never needs a read it does not have.
func cacheEffective(p syncRunParams, res *syncRunResult, m, previous *manifest.Manifest) {
	if p.manifestCache == nil {
		return
	}
	effective := m
	if previous != nil {
		effective = manifest.MergeChain([]*manifest.Manifest{m, previous})
	}
	if sErr := p.manifestCache.Save(cacheKeyFor(p), effective, versionpkg.Version); sErr != nil {
		res.CacheNote = sErr.Error()
	}
	// #1758 round 4: a full version builds on no earlier one, so the
	// versions this writer found rewritten are out of its chain. A record
	// left behind would fail a later cycle on a version it no longer needs.
	// #1758 round 5: one that can't be cleared, as a directory at its path
	// can't, is the heartbeat's to say, not the log's alone: when it can't be
	// read either, every cycle uploads a full version until it is removed.
	if previous == nil {
		k := cacheKeyFor(p)
		if err := p.manifestCache.SaveRewrites(k, nil); err != nil {
			res.ParentWarning = joinWarnings(res.ParentWarning, fmt.Sprintf("the record of the versions this writer "+
				"found rewritten, %s, couldn't be cleared after this full version (%v). Remove it: while it is there "+
				"and can't be read, each cycle uploads every file again as a full version", p.manifestCache.RewritesPath(k), err))
		}
	}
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
	// warning is for the heartbeat when it is gone, couldn't be listed, or
	// was rewritten since it was cached (#1751).
	warning string
	// rewritten is set when parent was rewritten since it was cached, and
	// is built on as stored (lostCachedParent).
	rewritten bool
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
func checkCachedParent(ctx context.Context, p syncRunParams, cached *manifest.Manifest) (cachedParentCheck, error) {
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
				cerr = parentRefusedError(p, cerr)
			}
			return cachedParentCheck{}, cerr
		}
		// #1643: a version built on one whose objects it reads that was
		// deleted, as `delete --allow-dependents` deletes one, is gone as far
		// as the dataset goes. This is checked before the version's own data,
		// so that what the cycle finds there can't skip it. A listing S3
		// denies leaves it unchecked, with a warning, as a denied listing of
		// the version itself does: it is never read as a delete.
		var warning string
		gone, err := goneUploads(ctx, p.s3Client, p.bucket, p.prefix, cached)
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
			return cachedParentCheck{gone: true, warning: fmt.Sprintf("upload %s, the version this source's manifest "+
				"cache builds on, reads files from %s, which %s no longer in s3://%s/%s (deleted, as `cargoship delete "+
				"--allow-dependents` deletes a version others build on), so the dataset as cached doesn't restore. This "+
				"cycle uploads every file again as a full version of the dataset instead of chaining to it",
				cached.UploadID, uploadList(gone), isAre(len(gone)), p.bucket, p.prefix)}, nil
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
		return checkRewrites(ctx, p, cached, cp)
	case errors.As(err, &changed):
		return cachedParentCheck{gone: true, warning: fmt.Sprintf("upload %s, the version this source's manifest cache "+
			"builds on, is no longer in s3://%s/%s (it was deleted), so this cycle uploads every file again as a full "+
			"version of the dataset instead of chaining to it", cached.UploadID, p.bucket, p.prefix)}, nil
	case isAccessDenied(err):
		return cachedParentCheck{warning: fmt.Sprintf("can't confirm that upload %s, the version this cycle builds on, "+
			"is still in s3://%s/%s: listing it was denied (%v). A delete of it isn't seen, and the next version would "+
			"chain to it and not restore. Give this writer's role the policy `cargoship ghostship iam-policy --write-only` "+
			"prints, as `ghostship init --mint` does, which lists its own prefix", cached.UploadID, p.bucket, p.prefix, err)}, nil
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
// the kept versions read, isn't lost data either: the writer can't tell which
// of its objects compaction kept. Whether its data is gone is #1643's call
// (goneUploads), which checkCachedParent made before this, and its entry is
// dropped, since there is nothing left to check it against.
func checkRewrites(ctx context.Context, p syncRunParams, cached *manifest.Manifest, cp cachedParentCheck) (cachedParentCheck, error) {
	k := cacheKeyFor(p)
	rewrites, err := p.manifestCache.LoadRewrites(k)
	if err != nil {
		return cachedParentCheck{gone: true, warning: fmt.Sprintf("the record of the versions this writer found "+
			"rewritten since it cached them, and built on, can't be used (%v), so this cycle can't check that their "+
			"data is still stored, and uploads every file again as a full version of the dataset instead of chaining "+
			"to them", err)}, nil
	}
	reads := readUploads(cached, p.prefix)
	keep := make([]manifestcache.Rewrite, 0, len(rewrites)+1)
	for _, r := range rewrites {
		if !reads[r.UploadID] {
			continue // out of the dataset
		}
		stored := cp.parent.objects
		if r.UploadID != cp.parent.uploadID {
			anc, err := snapshotSyncParent(ctx, p.s3Client, p.bucket, p.prefix, r.UploadID)
			var changed *parentChangedError
			switch {
			case errors.As(err, &changed):
				continue // its manifest is gone: goneUploads judged its data
			case err != nil:
				return cachedParentCheck{}, fmt.Errorf("check upload %s, which this writer found rewritten and the "+
					"dataset chains through: %w", r.UploadID, err)
			default:
				stored = anc.objects
			}
		}
		if gone := missingObjects(stored, r.Objects); len(gone) > 0 {
			return cachedParentCheck{gone: true, warning: rewriteLostWarning(p, r, gone)}, nil
		}
		if r.UploadID == cp.parent.uploadID && cp.rewritten {
			continue // listed again below
		}
		keep = append(keep, r)
	}
	if cp.rewritten {
		keep = append(keep, manifestcache.Rewrite{UploadID: cp.parent.uploadID, At: time.Now(),
			Objects: cp.parent.dataObjects()})
	}
	if p.dryRun || (!cp.rewritten && len(keep) == len(rewrites)) {
		return cp, nil
	}
	if err := p.manifestCache.SaveRewrites(k, keep); err != nil {
		if cp.rewritten {
			cp.warning += fmt.Sprintf(". What this cycle listed of it wasn't recorded (%v), so a cycle after this "+
				"one doesn't see a loss of it", err)
		} else {
			cp.warning = joinWarnings(cp.warning, fmt.Sprintf("the record of the versions this writer found "+
				"rewritten couldn't drop the ones the dataset no longer reads (%v); they are dropped again next cycle", err))
		}
	}
	return cp, nil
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

// joinWarnings is a and b, for one heartbeat warning, with "; " between
// them when both are set.
func joinWarnings(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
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

// rewriteLostWarning is the heartbeat warning of a cycle that uploads a full
// version because objects gone were listed under r's version, which this
// writer found rewritten and built on (checkRewrites).
func rewriteLostWarning(p syncRunParams, r manifestcache.Rewrite, gone []string) string {
	return fmt.Sprintf("upload %s, a version this writer found rewritten since it cached it, and built on, at %s, is "+
		"missing %d of the %d data objects it listed under its uploads/%s/ then (%s among them). %s So does a "+
		"second `cargoship balance --execute` of it. The dataset in s3://%s/%s chains through it, and this writer "+
		"can't read its stored manifest to check, so this cycle uploads every file again as a full version of the "+
		"dataset instead of chaining to it. %s", r.UploadID, r.At.UTC().Format(time.RFC3339), len(gone),
		len(r.Objects), r.UploadID, gone[0], lostDataCauses, p.bucket, p.prefix,
		sentence((&parentDataLostError{bucket: p.bucket, prefix: p.prefix, uploadID: r.UploadID}).ifInterrupted()))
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
// seen here. Nor is a delete of one interrupted before its manifest, whose
// root still holds that (#1643 review); a delete of a version others build on
// starts only with --allow-dependents, which says they break.
func goneUploads(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, cached *manifest.Manifest) ([]string, error) {
	lps := manifest.UploadsPrefixes(prefix)
	present := make(map[string]bool)
	for _, lp := range lps {
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(lp), Delimiter: aws.String("/")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, cp := range page.CommonPrefixes {
				present[strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), lp), "/")] = true
			}
		}
	}
	var gone []string
	for id := range readUploads(cached, prefix) {
		if id != cached.UploadID && !present[id] {
			gone = append(gone, id)
		}
	}
	sort.Strings(gone)
	return gone, nil
}

// expiredCheck is what a cycle found when it couldn't re-validate its
// expired manifest cache entry (#1757), for the warning of the full version
// it uploads instead. The zero value is an entry re-validated, or none.
type expiredCheck struct {
	entry   *manifest.Manifest // the expired entry; nil when there is nothing to say
	named   int                // how many data objects it names
	missing []string           // those listed nowhere, sorted
	gone    []string           // versions in its chain whose manifest is gone, sorted
	denied  error              // the listing S3 denied
}

// revalidateExpired lists what prev.expired, the manifest cache entry Load
// refused only for its age, names (#1757). The entry expires because the
// cache can't see a version's objects deleted, expired by a lifecycle rule
// or lost, and the full version every expiry uploaded instead left out
// every file deleted locally since the one before, which a writer without
// track_deletes is configured to keep: once `dataset prune` removed the
// older versions, the backup no longer held them.
//
// One flat listing of the writer's uploads/ roots, current and pre-#1012,
// shows whether every data object the entry names, at its key or at one of
// its alternates, is still stored, and the manifest of every version its
// chain records (Entry.Chain). Keys are matched, not sizes. An entry that
// records no chain, as one written before v0.52.0 doesn't, checks its own
// version's manifest and its previous version's only, and says so. When all of it is stored,
// the entry is refreshed (except in a dry run) and the cycle diffs against
// it from the cache, as before it expired. Otherwise, or when S3 denies the
// listing, the cycle uploads the full version it always did, and
// expiredCheck.warning says why and what that version leaves out. Any other
// failure to list fails the cycle, as a failure to list the parent does.
func revalidateExpired(ctx context.Context, p syncRunParams, prev previousManifestResolution) (previousManifestResolution, expiredCheck, error) {
	entry := prev.expired
	chain := prev.expiredChain
	chained := len(chain) > 0
	if !chained {
		chain = []string{entry.UploadID}
		if entry.PreviousManifestID != "" {
			chain = append(chain, entry.PreviousManifestID)
		}
	}
	chk := expiredCheck{entry: entry}
	var err error
	chk.named, chk.missing, chk.gone, err = listExpired(ctx, p.s3Client, p.bucket, p.prefix, entry, chain)
	switch {
	case isAccessDenied(err):
		chk.denied = err
		return prev, chk, nil
	case err != nil:
		return prev, expiredCheck{}, fmt.Errorf("check the expired manifest cache entry for upload %s against s3://%s/%s: %w",
			entry.UploadID, p.bucket, p.prefix, err)
	case len(chk.missing) > 0 || len(chk.gone) > 0:
		return prev, chk, nil
	}
	note := fmt.Sprintf("the manifest cache entry for upload %s had expired; every data object it names, and the "+
		"manifest of each version it chains through, is still in s3://%s/%s, so it was refreshed", entry.UploadID,
		p.bucket, p.prefix)
	if !chained {
		note += fmt.Sprintf(". It records no chain of versions, as an entry written before v0.52.0 doesn't until "+
			"this writer's next full version, so only the manifests of upload %s and the version before it were "+
			"checked, not those of the versions before that", entry.UploadID)
	}
	if !p.dryRun {
		if err := p.manifestCache.Refresh(cacheKeyFor(p), entry.UploadID); err != nil {
			note += fmt.Sprintf("; it couldn't be saved refreshed (%v), so the next cycle lists it again", err)
		}
	}
	return previousManifestResolution{manifest: entry, source: deltaSourceCache, note: note, refreshed: true},
		expiredCheck{}, nil
}

// listExpired lists every object under the writer's uploads/ roots, with no
// delimiter: one request per 1,000 objects (#1757). It returns how many
// data objects entry names, those it names that are stored at none of the
// keys a read of entry finds them at, and the versions in chain with no
// final manifest. An object whose key, or an alternate, is outside those
// roots isn't counted missing: it may be stored where the listing doesn't
// look. Only the keys entry names and the chain's manifests are kept, so
// memory is bounded by the entry, not by the listing.
func listExpired(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, entry *manifest.Manifest,
	chain []string) (named int, missing, gone []string, err error) {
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
	stored := make(map[string]bool, len(want))
	manifests := make(map[string]bool, len(chain))
	for _, lp := range lps {
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(lp)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return 0, nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, lp, err)
			}
			for _, o := range page.Contents {
				k := aws.ToString(o.Key)
				if want[k] {
					stored[k] = true
				}
				if id, name, ok := strings.Cut(strings.TrimPrefix(k, lp), "/"); ok && inChain[id] && isFinalManifestName(name) {
					manifests[id] = true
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
			missing = append(missing, k)
		}
	}
	for _, id := range chain {
		if !manifests[id] {
			gone = append(gone, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(gone)
	return len(keys), missing, gone, nil
}

// warning is the heartbeat warning of the full version a cycle uploads when
// it couldn't re-validate its expired entry (#1757): why, and every file of
// the dataset the full version leaves out, which local, the scan, doesn't
// hold. Those stay in the versions before it only until they are pruned. ""
// when there is nothing to say.
func (c expiredCheck) warning(p syncRunParams, local []manifest.FileInfo) string {
	if c.entry == nil {
		return ""
	}
	var why string
	if c.denied != nil {
		why = fmt.Sprintf("listing s3://%s/%s to check it was denied (%v). Give this writer's role the policy "+
			"`cargoship ghostship iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its own "+
			"prefix", p.bucket, manifest.UploadsPrefix(p.prefix), c.denied)
	} else {
		var lost []string
		if len(c.missing) > 0 {
			lost = append(lost, fmt.Sprintf("%d of the %d data objects it names %s no longer in s3://%s/%s (%s)",
				len(c.missing), c.named, isAre(len(c.missing)), p.bucket, p.prefix, namedList(c.missing)))
		}
		if len(c.gone) > 0 {
			lost = append(lost, fmt.Sprintf("the manifest of %s, which it chains through, %s gone", uploadList(c.gone),
				isAre(len(c.gone))))
		}
		why = strings.Join(lost, ", and ")
	}
	drops := "It leaves out none of the dataset's files."
	if left := manifest.LeftOut(local, c.entry); len(left) > 0 {
		drops = fmt.Sprintf("It leaves out %d of the dataset's files, which the scan doesn't find and which stay only in "+
			"the versions before it, until they are pruned: %s", len(left), namedList(left))
	}
	return fmt.Sprintf("the manifest cache entry for this source, as of upload %s, had expired, and %s. This cycle "+
		"uploads every file again as a full version of the dataset instead of chaining to it. %s", c.entry.UploadID,
		why, drops)
}

// namedList names the first manifest.MaxNamedSkipped of items, then a
// count of the rest.
func namedList(items []string) string {
	if len(items) <= manifest.MaxNamedSkipped {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:manifest.MaxNamedSkipped], ", "),
		len(items)-manifest.MaxNamedSkipped)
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
	// expired is an entry refused only for its age, read whole, and the
	// chain of versions it records (#1757): revalidateExpired lists what it
	// names before the cycle diffs against it. nil otherwise.
	expired      *manifest.Manifest
	expiredChain []string
	// refreshed is set when expired was listed as stored and is the manifest
	// diffed against (#1757).
	refreshed bool
}

func (r previousManifestResolution) syncType() string {
	if r.manifest == nil {
		return manifest.SyncTypeFull
	}
	return manifest.SyncTypeIncremental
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
func resolvePreviousManifest(p syncRunParams, fromS3 func() (*manifest.Manifest, error)) previousManifestResolution {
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
		var legacy *legacyChunksError
		if errors.As(err, &legacy) {
			return previousManifestResolution{source: deltaSourceNone, identity: legacy.dataset}
		}
		return previousManifestResolution{source: deltaSourceNone}
	case errors.Is(err, manifest.ErrManifestDowngrade):
		// #1629: a manifest of the chain is refused as a read refuses it, so
		// a version built on it wouldn't restore. The cache doesn't stand in:
		// S3 was read.
		return previousManifestResolution{source: deltaSourceNone, err: parentRefusedError(p, err)}
	case !isAccessDenied(err):
		return previousManifestResolution{source: deltaSourceNone, err: fmt.Errorf(
			"cannot read the previous backup state under s3://%s/%s: %w; refusing to back up on top of it "+
				"(the manifest cache stands in only when S3 denies access). Fix the cause, or run "+
				"`cargoship sync --force` once for this source and writer to start a new full version",
			p.bucket, p.prefix, err)}
	}
	if p.manifestCache == nil {
		return previousManifestResolution{source: deltaSourceNone}
	}
	pm, err = p.manifestCache.Load(cacheKeyFor(p), p.manifestCacheMaxAge)
	switch {
	case err == nil:
		return previousManifestResolution{manifest: pm, source: deltaSourceCache}
	case errors.Is(err, manifestcache.ErrNotFound):
		// First cycle for this source: a full sync is correct, not a problem.
		return previousManifestResolution{source: deltaSourceNone}
	default:
		res := previousManifestResolution{source: deltaSourceNone, note: err.Error()}
		// #1454: an entry refused only for its age still names the dataset, so
		// the full re-upload continues it instead of starting a new one. So
		// does an entry at an older schema (#1586).
		id, idErr := p.manifestCache.LoadIdentity(cacheKeyFor(p))
		if idErr == nil {
			res.identity = id
		}
		// #1757: an entry refused only for its age is re-validated.
		if errors.Is(err, manifestcache.ErrExpired) {
			if m, chain, xErr := p.manifestCache.LoadExpired(cacheKeyFor(p)); xErr == nil {
				res.expired, res.expiredChain = m, chain
			}
		}
		// #1582: so does an entry a newer cargoship wrote, but this build can't
		// read it, nor the dataset in S3, so the full sync would start a new
		// dataset beside it. LoadIdentity also finds an expired entry too new.
		for _, e := range []error{err, idErr} {
			if errors.Is(e, manifestcache.ErrWrittenByNewerCargoship) {
				return previousManifestResolution{source: deltaSourceNone, err: newerCacheEntryError(p, e)}
			}
		}
		return res
	}
}

// parentRefusedError is the refusal of an agent cycle to build on a version
// whose manifest, or an ancestor's, isn't trusted (#1629). The agent has no
// --trust-plaintext-manifest: every cycle judges the chain again, so only a
// new full version, which builds on nothing, ends the refusals.
func parentRefusedError(p syncRunParams, err error) error {
	return fmt.Errorf("refusing to back up on top of the previous version under s3://%s/%s: %w. A version built on it "+
		"wouldn't restore. Find out who wrote that manifest; once you know the dataset is genuine, run "+
		"`cargoship sync --force` once for this source and writer to start a new full version that doesn't build on it",
		p.bucket, p.prefix, err)
}

// refuseFleetEncryptionDowngrade is refuseEncryptionDowngrade for an agent
// cycle (#1641), worded for a fleet writer: its encryption is the signed
// config's s3_config.kms_key_id and encrypt_manifest (in flag mode,
// --kms-key-id and --encrypt-manifest), and the agent has no --force. It
// checks the version the cycle builds on, or, when the cache entry expired
// and couldn't be re-validated, the dataset the entry names, which the cycle's full version continues
// (#1454). An entry at an older schema names no encryption, so its full
// version isn't checked.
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
	return refuseWeakerEncryption(m, version, fleetEncryptionWay(m), p.enc.kmsKeyID, p.enc.encryptManifest)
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
	if encryptedFirst {
		m, src, err := manifest.DownloadFromS3WithSource(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id)
		if err == nil || !s3Refused(err) {
			return m, src, err
		}
		pm, psrc, perr := manifest.DownloadPlaintextWithSource(ctx, s.s3, s.bucket, s.prefix, id)
		if perr == nil && !claimsManifestEncryption(pm) {
			return pm, psrc, nil
		}
		return nil, src, err
	}
	m, src, err := manifest.DownloadPlaintextWithSource(ctx, s.s3, s.bucket, s.prefix, id)
	switch {
	case err == nil && !claimsManifestEncryption(m):
		return m, src, nil
	case err == nil, manifest.IsNotFound(err), s3Refused(err):
		return manifest.DownloadFromS3WithSource(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id)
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
}

// syncBuildsOn is the role of the version a sync builds on: a refusal it
// can't read is returned, and the agent's cache stands in (#1455).
var syncBuildsOn = chainRole{name: "the version this sync builds on"}

// guardedChain resolves the version chain of latest, the newest manifest of
// the source, and judges it as a read of the dataset judges it (#1629): a
// sync that built a version on a chain a read refuses wrote a version that
// doesn't restore, and nothing said so until a restore. latest's own
// manifest object is found with HEAD requests, since the lister read it
// (manifest.LocateManifest). A refusal wraps manifest.ErrManifestDowngrade.
// role names latest in its errors (#1652: `upload --incremental` judges its
// --prev-manifest's chain here too); with role.skipUnread, a chain the role
// can't read all of returns a nil chain once the part it read is judged.
func (s syncManifestStore) guardedChain(ctx context.Context, latest *manifest.Manifest, role chainRole) ([]*manifest.Manifest, error) {
	notes := s.parent.notes
	if notes == nil {
		notes = io.Discard
	}
	unread := func(err error) bool {
		return role.skipUnread && isAccessDenied(err)
	}
	srcs := map[string]manifest.ManifestSource{}
	chain := []*manifest.Manifest{latest}
	partial := false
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
			chain, partial = append(chain, read...), true
		default:
			return nil, fmt.Errorf("resolve the version chain of upload %s, %s: %w", latest.UploadID, role.name, err)
		}
	}
	src, err := s.locateManifest(ctx, latest, role)
	if err != nil {
		if unread(err) {
			_, _ = fmt.Fprintf(notes, "⚠️  the manifest of upload %s, %s, can't be read (%v), so its version chain isn't "+
				"checked as a restore would check it\n", latest.UploadID, role.name, err)
			return nil, nil
		}
		return nil, err
	}
	srcs[latest.UploadID] = src
	guard := manifest.NewManifestStorageGuard(s.s3, s.bucket, s.prefix, latest.UploadID).
		Chain(manifest.NewReadChain(s.prefix, chain, srcs)).Trust(s.parent.trust)
	if err := guard.CheckChain(ctx); err != nil {
		return nil, fmt.Errorf("upload %s, %s: %w", latest.UploadID, role.name, err)
	}
	for _, n := range guard.Notes() {
		_, _ = fmt.Fprintf(notes, "⚠️  %s\n", n)
	}
	if partial {
		return nil, nil
	}
	return chain, nil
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

// newerCacheEntryError is the refusal of a sync whose only record of its
// dataset, its manifest cache entry, a newer cargoship wrote (#1582).
func newerCacheEntryError(p syncRunParams, err error) error {
	return fmt.Errorf("can't use the manifest cache entry for s3://%s/%s: %w. This writer can't read S3, so "+
		"the entry is its only record of the dataset; a full sync would start a new dataset beside it, so "+
		"this sync is refused. Run the cargoship that wrote the entry, or run `cargoship sync --force` "+
		"once for this source and writer to start a new dataset", p.bucket, p.prefix, err)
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
	}
}
