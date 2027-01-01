package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewSyncCmd creates the 'sync' command for incremental uploads (Issue #148)
func NewSyncCmd() *cobra.Command {
	var (
		projectID        string // #991: budget attribution
		ignoreBudget     bool   // #991
		storageClass     string
		shardCount       int
		shardStrategy    string
		compressionLevel int
		region           string
		useChecksum      bool
		trackDeletes     bool
		allowEmptySource bool // #1450
		maxDeletePercent int  // #1450
		dryRun           bool
		force            bool
		noFileChecksums  bool
		quiet            bool
		writerID         string
		tagChunks        bool
		kmsKeyID         string       // #990
		encryptManifest  bool         // #990
		trustPlaintext   bool         // #1629: --trust-plaintext-manifest
		trustKeys        manifestKeys // #2363: --trust-manifest-key
		jsonOut          bool         // #1279: print jsonRes on stdout at the end
		jsonRes          uploadResult
		excludes         []string // #1784: --exclude, a watch path's exclude_patterns
	)

	cmd := &cobra.Command{
		Use:   "sync SOURCE_DIR S3_URL",
		Short: "Incrementally sync directory to S3 (only upload new/changed files)",
		Long: `Incrementally sync a local directory to S3 by uploading only new or modified files.

The sync command provides efficient incremental backups by:
1. Downloading the latest manifest for the source path (if exists)
2. Comparing local filesystem state against the manifest
3. Uploading only files that are new or have changed
4. Creating a new manifest that references the previous one

First sync uploads everything (like 'upload' command).
Subsequent syncs only upload changed files, saving time and bandwidth.
If a previous manifest exists but can't be read (access denied, throttling,
a corrupt manifest, a broken version chain), sync fails without uploading;
use --force for a deliberate full re-upload. A sync whose previous version is
deleted or rewritten while it runs (a delete, a dataset prune) records nothing,
deletes what it stored and fails; the next sync builds on the dataset as it is.

A SOURCE_DIR that is a symbolic link to a directory is followed, as find -H
does, and links inside the tree are skipped. Versions belong to the directory
the link points to, not to the link: when the link moves, sync warns and backs
up the new directory as its own dataset (or continues the one it has).

Change detection compares SIZE and MODIFICATION TIME against the previous
manifest. Content is not hashed, so an edit that preserves both size and mtime is
not detected. Use --force for a full re-upload when you need certainty.

--force uploads every file again as a full version that reuses nothing stored
before. It stays in the source's dataset as its newest version, so restore and
prune see one history; earlier versions are kept until you prune them.

A previous version of a chain that records two source roots, as an
upload --incremental of another directory recorded before v0.52.0, isn't built
on: restore refuses that chain, and any version built on it. A sync with
changes to the files of its own root uploads a full version of the dataset
instead, as --force does, and says why on stderr, even under --quiet. One with
no changes writes nothing, and says that the newest version restores only
with --allow-mixed-roots.

--exclude keeps the paths a pattern matches out of the scan, so they aren't
backed up, as a ghostship watch path's exclude_patterns does. Pass the same
patterns on every sync of a source: a sync without one backs up what it
excluded as new files.

A source directory that holds no files is refused, since an unmounted share
or a missing container bind mount looks exactly like one: a first sync of it
would store nothing, and a later one would record every file deleted (with
--track-deletes) or report no changes. Pass --allow-empty-source when an empty
directory is expected. A sync that would record more than --max-delete-percent
(default 50) of the previous version's files deleted is refused too, and so is
a full version (--force, or in place of a chain of two roots) that would leave
out more than that share of the dataset's files under its source root: they
drop out of the dataset whether or not deletes are tracked. The files of
another root, which a scan of this one never holds, aren't counted; the sync
names them on stderr.

Examples:
  # First sync: uploads all files
  cargoship sync /home/photos s3://my-bucket/backups

  # Second sync: only uploads new/changed photos
  cargoship sync /home/photos s3://my-bucket/backups

  # Dry run to see what would be synced
  cargoship sync /home/photos s3://my-bucket/backups --dry-run

  # Upload everything again as the dataset's next (full) version
  cargoship sync /data s3://my-bucket/backups --force

  # Store data and manifests under a KMS key, with the manifest envelope-encrypted
  cargoship sync /data s3://my-bucket/backups --kms-key-id alias/backups --encrypt-manifest

Once a dataset is encrypted, a sync without the same options is refused rather
than writing its next version under weaker encryption; --force starts a new full
version instead.
` + uploadJSONHelp,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// #678: refuse --checksum rather than accepting it and doing nothing.
			// manifest.hasChanged takes SyncOptions and never reads UseChecksum, so this
			// flag has always been inert while its help promised "guaranteed accuracy" —
			// and the case it exists for (same size, same mtime, different content) is
			// exactly the one that still slips through. Failing here, before any work, is
			// the honest behaviour for an integrity option that is not implemented.
			// Checked against the value, not Changed(), so an explicit --checksum=false
			// (meaning "don't") stays valid. #1402: a usage error (exit 2), since the
			// fix is in the command line.
			if useChecksum {
				return fmt.Errorf("%w: --checksum is not implemented (see issue #678): change detection "+
					"compares size and modification time only, so this flag would not have done what it says. "+
					"Use --force for a full re-upload when you need certainty", ErrUsage)
			}

			// #1044: the help said 1-100 and nothing checked it. A negative count
			// panicked building the manifest (makeslice), and 0 silently became 8.
			if shardCount < 1 || shardCount > 100 {
				return fmt.Errorf("%w: --shard-count must be 1-100, got %d", ErrUsage, shardCount)
			}
			// #1450: a share of the previous version's files.
			if maxDeletePercent < 1 || maxDeletePercent > 100 {
				return fmt.Errorf("%w: --max-delete-percent must be 1-100, got %d", ErrUsage, maxDeletePercent)
			}
			if err := validateExcludes(excludes); err != nil { // #1784
				return err
			}
			// #989/#990: the config file's storage.kms_key_id is the --kms-key-id
			// default, as for upload. It used to be set on the pipeline config apart
			// from --kms-key-id, whose empty default then overwrote it, so a
			// configured key encrypted nothing.
			settings := userSettings()
			if !cmd.Flags().Changed("kms-key-id") && settings.KMSKeyID != "" {
				kmsKeyID = settings.KMSKeyID
			}
			// #990: as in upload (#163).
			if encryptManifest && kmsKeyID == "" {
				return fmt.Errorf("%w: --encrypt-manifest requires --kms-key-id (or storage.kms_key_id in the config file) to be set", ErrUsage)
			}

			// #1773: the command's, as `cargoship ghostship run` runs its
			// cycles, so a caller can cancel the run (main's is Background).
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			// Parse arguments
			sourcePath := args[0]
			s3URL := args[1]

			// #1359: a source path that is a symbolic link to a directory is
			// followed, as `find -H` does; the links inside the tree are still
			// skipped. The dataset is the directory it points to: versions are
			// matched on it, and the manifest records the link as source_link.
			root, err := manifest.ResolveSourceRoot(sourcePath)
			if err != nil {
				return err
			}
			absPath := root.Resolved

			// Validate source directory exists
			stat, err := os.Stat(absPath)
			if err != nil {
				return fmt.Errorf("source path error: %w", err)
			}
			if !stat.IsDir() {
				return fmt.Errorf("source path must be a directory: %s", absPath)
			}

			// Parse S3 URL
			bucket, prefix, err := parseS3URL(s3URL)
			if err != nil {
				return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1309
			}

			// #520 writer isolation: resolve the writer id (flag > CARGOSHIP_WRITER_ID
			// env; "auto" derives an opaque per-host id) and fold writers/<id>/ into the
			// prefix so a fleet sharing one bucket never collides. Empty = today's
			// layout. Folding here makes the whole sync — previous-manifest lookup,
			// display, upload — writer-scoped, so a writer only ever extends its own chain.
			resolvedWriterID, err := pipeline.ResolveWriterID(writerID, cmd.Flags().Changed("writer-id"))
			if err != nil {
				return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err) // #1331
			}
			// #1611: with a writer id the URL is a fleet base, read as `ghostship
			// run SOURCE_DIR S3_URL` reads it (parseFleetBase): one with a "." or
			// ".." segment, which s3://b/a/.. made the bucket root's
			// writers/<id>/, or a writers segment (#1424) is refused.
			if resolvedWriterID != "" {
				if _, prefix, err = parseFleetBase(s3URL); err != nil {
					return fleetURLUsage("S3 URL", err)
				}
			} else if err := rootDetourPrefix("S3_URL", s3URL, prefix, "s3://"+bucket); err != nil {
				return err // #2095 item 4: without one, a plain prefix
			}
			prefix = pipeline.WriterPrefix(prefix, resolvedWriterID)
			// #1012: one form of the prefix for every key. As typed, "s3://b" and
			// "s3://b/p/" put the manifest at "/uploads/…" and "p//uploads/…".
			prefix = manifest.NormalizePrefix(prefix)

			// #316: now that these flags do something, validate them the way
			// upload does — an unknown strategy should be a usage error, not a
			// silent fall-through to the default.
			if err := validateShardStrategy(&shardStrategy); err != nil { // #1348: exit 2
				return err
			}
			if err := validateCompressionLevel(compressionLevel); err != nil {
				return err
			}
			// #1647: these shape chunks, and automatic direct mode makes none,
			// so a small tree dropped them without a word. Setting one packs
			// the tree into chunks, as upload does (#1461).
			chunkFlags := chunkFlagsSet(cmd)
			// #989: the config file's storage.default_storage_class is the
			// --storage-class default, and security.require_encryption refuses a
			// sync with no KMS key, from --kms-key-id or the file (above).
			// #1565: a bad class from the file names the key, not the flag.
			if storageClass, err = writerStorageClass(cmd, storageClass, settings); err != nil { // #1463
				return err
			}
			if err := requireEncryption(settings, kmsKeyID, "sync"); err != nil {
				return err
			}
			// #2217: a budget in the config file refuses the sync (#1694)
			// before it says or reads anything. The refusal came at the
			// gate, after the scan and the delta were printed, and a sync
			// with nothing to upload, or only deletions to record, wasn't
			// refused at all. A dry run writes nothing, and isn't. The gate
			// keeps its own check.
			if err := refuseFilePolicies(settings, "sync", storageClass); err != nil && !dryRun { // #2318: --ignore-budget too, not a dry run
				return err
			}
			if !ignoreBudget && !dryRun {
				if err := refuseFileBudgets(settings, "sync"); err != nil {
					return err
				}
			}
			jsonRes.Bucket, jsonRes.Prefix, jsonRes.StorageClass = bucket, prefix, storageClass

			if !quiet {
				termsafe.Printf("🔄 CargoShip Sync: %s → s3://%s/%s\n", absPath, bucket, prefix)
				if root.IsLink() {
					termsafe.Printf("   (followed from the symbolic link %s)\n", root.Given)
				}
				termsafe.Println()
			}

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)
			// #990: the KMS client decrypts an encrypted predecessor's manifest and
			// encrypts this version's. Building it makes no request. In the bucket's
			// region, with the S3 client (#986).
			kmsClient := newKMSClient(cfg, s3Client, bucket)
			// #2363: --trust-manifest-key, and the key this sync stores its
			// version under, judge the encrypted versions it builds on.
			store := syncManifestStore{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
				parent: parentCheck{trust: trustPlaintext, notes: termsafe.Stderr(), trustKeys: trustKeys,
					writerKeys: writerKeysOf(kmsKeyID), seals: encryptManifest}}

			// Step 1: Try to download previous manifest (if exists and not forced)
			var previousManifest *manifest.Manifest
			var syncType string
			// replaced is the HEAD a --force sync replaces, for its dataset
			// identity only, and stored every manifest under the prefix
			// (#1454); nil without --force or when there's none.
			var replaced *manifest.Manifest
			var stored []*manifest.Manifest
			// replacedDataset is the dataset as of replaced, its chain merged,
			// for the deletion guard (#1639).
			var replacedDataset *manifest.Manifest
			// legacyClause says what of replaced's chain a sync doesn't build
			// on, when that is why it uploads a full version
			// (legacyChunksError.chainClause); "" otherwise.
			var legacyClause string
			// fullReason is why a sync of a source with a version stored
			// uploads a full version, for --json (#2483 review, nit 4); ""
			// for any other sync.
			var fullReason string
			// parent is the stored state of the version this sync builds on,
			// looked at again just before the new version is written (#1506);
			// nil without one.
			var parent *syncParent
			// chain is the version chain previousManifest merges, newest
			// first, for the source roots it records (#1870), and listed every
			// manifest stored under the prefix, which a full version in its
			// place is numbered among (#1870 review round 2).
			var chain, listed []*manifest.Manifest
			// reads are the manifest objects findSyncVersions read, by upload
			// ID, for the snapshot of parent (#1978).
			var reads map[string]manifest.ManifestSource
			// shows is what the guard that judged chain shows of how its
			// data is stored, for the refusal of a weaker encryption (#2844).
			var shows chainShows

			if !force {
				var versions manifest.RootVersions
				versions, listed, reads, err = findSyncVersions(ctx, store, root)
				if err == nil {
					var read manifest.ManifestSource
					if versions.Latest != nil {
						read = reads[versions.Latest.UploadID]
					}
					previousManifest, chain, shows, err = resolveSyncChain(ctx, store, versions.Latest, read, absPath)
				}
				// #1359: the path as given resolved elsewhere last time, as when a
				// "latest" link moved from run-42 to run-43. Say which dataset this
				// sync attaches to; a chain that can't be read fails below anyway.
				if (err == nil || errors.Is(err, errNoPreviousManifest)) && versions.Retargeted(root) {
					var prev *manifest.Manifest
					if err == nil {
						prev = previousManifest
					}
					id, next := manifest.NextVersion(ctx, prev, store.fetcherFor(prev))
					_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %s\n", retargetWarning(root, versions.ViaGiven, prev, id, next-1))
				}
				switch {
				case errors.Is(err, errNoPreviousManifest):
					// S3 was read and holds nothing usable for this source: the first sync.
					var legacy *legacyChunksError
					if errors.As(err, &legacy) {
						_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %v\n", legacy)
						fullReason = legacy.Error()
						// #1642: the full version continues the chain's dataset, as
						// a --force version does (#1454), and is guarded as one is
						// against what it leaves out of it (#1639). #2705: and is
						// numbered among every manifest listed, as a --force
						// version is: a version of the dataset recorded for another
						// directory isn't in the chain, and can be numbered higher.
						// #2726 review: and among the chain's, which tell a chain
						// from before #521 its dataset, and the listing may not
						// hold, as a parent held rooted (#2486).
						replaced, stored, replacedDataset = legacy.chain[0], withChain(listed, legacy.chain), legacy.dataset
						legacyClause = legacy.chainClause()
					} else {
						// #1973: the dataset of this directory under another spelling.
						if w := listedCaseVariant(listed, bucket, prefix, absPath, "sync"); w != "" {
							_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %s\n", w)
						}
						if !quiet {
							termsafe.Println("📝 No previous manifest found - performing full sync")
						}
					}
					previousManifest = nil
					syncType = manifest.SyncTypeFull
				case err != nil:
					// #992: any other failure used to fall into the branch above and
					// re-upload everything as a new chain, every run, for a 403, a KMS
					// denial, throttling, an archived or corrupt manifest, or a broken
					// chain.
					return previousManifestReadError(bucket, prefix, err)
				default:
					// #990: don't quietly write the next version under weaker encryption.
					// #2844: naming the key only where its data is shown under it.
					if err := refuseEncryptionDowngrade(previousManifest, kmsKeyID, encryptManifest,
						func() string { return shows.dataKey(ctx) }); err != nil {
						return err
					}
					// #1506: as read, so a delete or prune of it while this
					// sync runs is seen before the new version chains to it.
					// #1978: and a rewrite of its manifest since the read.
					if parent, err = snapshotReadParent(ctx, s3Client, bucket, prefix, previousManifest.UploadID,
						reads[previousManifest.UploadID]); err != nil {
						return fmt.Errorf("sync failed: %w", err)
					}
					// #1638: nor on one an interrupted delete left without its data.
					if err := parent.checkData(previousManifest); err != nil {
						return fmt.Errorf("sync failed: %w", err)
					}
					// #2151: nor on a chain whose objects the new version's
					// readers would read where its versions don't store them,
					// as a copy of it at another prefix was read.
					if err := refuseMisreadChain(bucket, prefix, chain,
						"run `cargoship sync --force` to upload every file as a full version of the dataset"); err != nil {
						return fmt.Errorf("sync failed: %w", err)
					}
					// #2196: nor on a chain whose other versions' data objects
					// the dataset reads are gone, before any "No changes" exit.
					if err := parent.checkChainData(ctx, previousManifest,
						"run `cargoship sync --force` to upload every file as a full version of the dataset"); err != nil {
						return fmt.Errorf("sync failed: %w", err)
					}
					// #1934: a version a run of this sync stored, but lost the
					// response to its manifest's write, so it recorded nothing.
					if !dryRun {
						recordBuiltOn(ctx, cmd.ErrOrStderr(), nil, store, previousManifest.UploadID, completedCost{
							projectID: projectID, storageClass: storageClass,
							region: cargoconfig.ClientBucketRegion(s3Client, bucket), location: cost.UploadLocation(bucket, prefix),
						})
					}
					if !quiet {
						termsafe.Printf("✅ Found previous manifest: %s (%d files, %s)\n",
							previousManifest.UploadID,
							previousManifest.TotalFiles,
							humanize.Bytes(uint64(previousManifest.TotalBytes)))
					}
					syncType = manifest.SyncTypeIncremental
				}
			} else {
				if !quiet {
					termsafe.Println("⚠️  Force mode: uploading every file as a full version")
				}
				syncType, fullReason = manifest.SyncTypeFull, "--force"
				var fdErr error
				if replaced, stored, replacedDataset, fdErr = forcedReplacement(ctx, store, root, maxDeletePercent >= 100); fdErr != nil {
					return fdErr
				}
				listed = stored // #1890 review round 4: every manifest, for manifest.OnlyHead
			}

			// Step 2: Scan local filesystem
			if !quiet {
				termsafe.Println("\n🔍 Scanning local filesystem...")
			}

			tree, err := manifest.ScanLocalTree(absPath, excludes) // #1784
			if err != nil {
				return fmt.Errorf("failed to scan local files: %w", err)
			}
			localFiles := tree.Files
			// Step 3: Compute delta. #1864: before the scan's warnings, so
			// they name a file the previous version holds that is now a link
			// or a special file as upload names it, and with the entries the
			// scan skipped, so no version records such a file deleted.
			opts := &manifest.SyncOptions{
				UseChecksum:  useChecksum,
				TrackDeletes: trackDeletes,
				SkippedPaths: tree.SkippedPaths,
			}
			// #1870: a chain whose versions already record two source roots,
			// as an `upload --incremental --prev-manifest` of another directory
			// recorded before v0.52.0 (#1713), is refused by restore and by a
			// prune that compacts it, and so is any version built on it. A sync
			// with changes uploads a full version of the dataset instead, as a
			// --force one does. One with no changes writes nothing, and says
			// so. Review round 2: the chain is judged before the delta and its
			// guard, and the delta is of the files of this sync's root only
			// (splitByRoot). Those of the other root aren't this sync's to
			// find: with --track-deletes they were deleted in the delta, and the
			// incremental guard refused the sync of an unchanged source.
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
				return fmt.Errorf("failed to compute delta: %w", err)
			}
			builtOn := delta // the delta against the version the sync would build on
			mixedFull := mixed.any() && delta.HasChanges()
			if mixedFull {
				// The full version's delta, before the scan's warnings: it
				// keeps no copy of the version it doesn't build on, so a path
				// that is now a link has no copies that stand (#1864).
				if delta, err = manifest.ComputeDelta(localFiles, nil, opts); err != nil {
					return fmt.Errorf("failed to compute delta: %w", err)
				}
			}
			// #1239: name what the scan skipped, and refuse a tree with nothing
			// else in it; it printed "No changes detected" and exited 0.
			warnSkipped(termsafe.Stderr(), tree, delta.NotRegular)
			if err := tree.NothingToUpload(absPath); err != nil {
				return err
			}
			jsonRes.Skipped = skippedEntries{Symlinks: tree.Symlinks, Special: tree.NonRegular,
				RestoreTemps: int64(len(tree.RestoreTemps))} // #2660

			if !quiet {
				termsafe.Printf("✅ Scanned %d files\n", len(localFiles))
				termsafe.Println("\n📊 Computing delta...")
			}

			if !quiet {
				if mixedFull { // #1884 review round 3: apart from the full version's, below
					termsafe.Printf("✅ Delta against upload %s: %s\n", previousManifest.UploadID, builtOn.SummaryString())
				} else {
					termsafe.Printf("✅ Delta: %s\n", builtOn.SummaryString())
				}
			}

			// #1450: an empty source, or one that lost most of its files, is
			// refused before anything is recorded, dry run included. With
			// --track-deletes it used to record every file deleted, and a later
			// prune then deleted all of the data.
			guard := manifest.DeletionGuard{AllowEmptySource: allowEmptySource, MaxDeletePercent: maxDeletePercent}
			var otherRootsWarning string // printed once the guards pass (#1923)
			switch {
			case mixedFull:
				// A refusal says why the version is a full one (#1870 review
				// round 2), and the warning, once the guards pass, what it
				// leaves out. #1884 review round 3: the warning came first,
				// so a refused sync said "This sync uploads every file
				// again" before its refusal.
				if err = refuseEmptyOnMixedRoots(absPath, localFiles, previousManifest, mixed); err == nil {
					// As a --force version is (#1639), against the files of its
					// own root only.
					if err = guard.CheckFull(absPath, localFiles, split.own); err != nil {
						err = fmt.Errorf("%w. %s", err, mixedChainFullReason("sync", previousManifest, mixed))
					}
				}
			case diffed != nil:
				err = guard.Check(absPath, len(localFiles), diffed, delta)
			default:
				// #1639: a --force version leaves out what the scan doesn't
				// find of the dataset it replaces, with or without
				// --track-deletes. #1870 review round 2: of the files of its
				// own root, which a scan can find; it names the rest.
				var own *manifest.Manifest
				own, otherRootsWarning = ownRootOfReplaced(replacedDataset, dryRun)
				err = guard.CheckFull(absPath, localFiles, own)
			}
			if err != nil {
				return err
			}
			if err := refuseEmptyForce(ctx, force, absPath, localFiles, replaced, stored, replacedDataset, legacyClause); err != nil {
				return err
			}
			if otherRootsWarning != "" {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s\n", otherRootsWarning)
			}
			if mixedFull {
				// --quiet doesn't hide it: the dataset's next version leaves out
				// what the other root's versions hold (#1854's rule).
				fullReason = mixedChainWarning("sync", dryRun, prefix, previousManifest, mixed, localFiles)
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s\n", fullReason)
				replaced, stored = previousManifest, listed // the full version continues the dataset (#1454)
				previousManifest, parent, syncType = nil, nil, manifest.SyncTypeFull
				if !quiet {
					termsafe.Printf("✅ Delta of the full version: %s\n", delta.SummaryString())
				}
			}

			if previousManifest != nil {
				jsonRes.PreviousUploadID = previousManifest.UploadID
			}

			// Check if there are any changes
			if !delta.HasChanges() {
				if !quiet {
					termsafe.Println("\n✨ No changes detected - everything is up to date!")
				}
				if mixed.any() { // #1870 review round 2
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  %s\n", mixedChainNote(previousManifest, mixed))
				}
				jsonRes.Unchanged = true
				// #2320: a dry run with no changes is a dry run too, and
				// direct is how the dataset stores its files.
				jsonRes.DryRun = dryRun
				jsonRes.Direct = parentTransferMode(previousManifest) == resume.TransferModeDirect
				if jsonOut && previousManifest != nil {
					// #1279: the current version, which this sync leaves as it is.
					id, next := manifest.NextVersion(ctx, previousManifest, store.fetcherFor(previousManifest))
					jsonRes.DatasetID, jsonRes.Version = id, next-1
				}
				return nil
			}

			// #2483 review, nit 4: what kind of version it stores, and why a
			// full one in place of a version built on what is stored.
			jsonRes.SyncType, jsonRes.FullVersionReason = syncType, fullReason

			// Calculate total size to upload
			var totalSize int64
			changedFiles := delta.GetChangedFiles()
			for _, file := range changedFiles {
				totalSize += file.Size
			}

			if !quiet {
				termsafe.Printf("\n📦 Ready to sync %d files (%s)\n",
					len(changedFiles), humanize.Bytes(uint64(totalSize)))

				if len(delta.New) > 0 {
					termsafe.Printf("   ├─ New: %d files\n", len(delta.New))
				}
				if len(delta.Modified) > 0 {
					termsafe.Printf("   ├─ Modified: %d files\n", len(delta.Modified))
				}
				if len(delta.Deleted) > 0 {
					termsafe.Printf("   └─ Deleted: %d files (tracked only)\n", len(delta.Deleted))
				}
				termsafe.Println()
			}

			// Dry run - stop here
			if dryRun {
				termsafe.Println("🔍 Dry run - no files uploaded")
				// #1279: files and bytes are what the sync would upload.
				jsonRes.DryRun = true
				jsonRes.Files, jsonRes.Bytes, jsonRes.Deleted = int64(len(changedFiles)), totalSize, len(delta.Deleted)
				if jsonOut { // #2320: as the sync would store them
					jsonRes.Direct = syncDryRunDirect(ctx, absPath, changedFiles, excludes, previousManifest, chunkFlags, encryptManifest)
				}
				return nil
			}
			// #1888: a version that gives its dataset an encrypted manifest says
			// prune refuses the dataset from then on, under --quiet too, and a
			// plaintext full version of such a dataset says prune still does.
			if line := syncEncryptionNotice(previousManifest, replaced, encryptManifest,
				len(changedFiles) == 0 && previousManifest != nil) +
				keptEncryptionNotice(ctx, previousManifest, replaced, stored, encryptManifest, "s3://"+bucket+"/"+prefix); line != "" {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), line)
			}

			// #1018: only deletions. Record them as a version of their own; the
			// pipeline can't, because an empty include list uploads everything.
			enc := syncEncryption{kmsKeyID: kmsKeyID, encryptManifest: encryptManifest, kmsClient: kmsClient} // #990
			// #1506: the client the new version is written with checks the
			// parent again just before its manifest is.
			writeClient := parent.guard(s3Client)
			if len(changedFiles) == 0 && previousManifest != nil {
				datasetID, versionOrdinal := manifest.NextVersion(ctx, previousManifest, store.fetcherFor(previousManifest))
				m, _, err := writeDeletionOnlyVersion(ctx, writeClient, deletionOnlyVersion{
					bucket: bucket, prefix: prefix, region: cargoconfig.ClientBucketRegion(s3Client, bucket), sourcePath: absPath, sourceLink: root.Link(), writerID: resolvedWriterID,
					previousUploadID: previousManifest.UploadID, deleted: delta.Deleted,
					datasetID: datasetID, versionOrdinal: versionOrdinal, enc: enc,
					foldsCase: previousManifest.SourceFoldsCase, // #2297 review
				})
				if err != nil {
					// It stores nothing but its manifest, so nothing is left to delete.
					if refused := refusedVersion(ctx, s3Client, bucket, prefix, "", []error{err}, nil, nil); refused != nil {
						return refused
					}
					if !errors.As(err, new(*pipeline.ManifestUnconfirmedError)) {
						return fmt.Errorf("sync failed: %w", err)
					}
				}
				// #1933: its manifest may be stored, as a pipeline version's may
				// (#1622), and then the next sync builds on it, so --json names
				// it, as it names a failed pipeline version (#1279).
				jsonRes.UploadID = m.UploadID
				if err != nil {
					return fmt.Errorf("sync failed: %w. Run sync again: if the manifest is stored, it finds upload %s as "+
						"the newest version; if not, it records the deletions again", err, jsonRes.UploadID)
				}
				if !quiet {
					termsafe.Printf("✅ Sync complete: recorded %d deletion(s) as upload %s (nothing to upload)\n",
						len(delta.Deleted), m.UploadID)
				}
				jsonRes.ManifestKey = finalManifestKey(prefix, m.UploadID, encryptManifest)
				jsonRes.DatasetID, jsonRes.Version, jsonRes.Deleted = datasetID, versionOrdinal, len(delta.Deleted)
				return nil
			}

			// Step 4: Upload changed files using existing pipeline with file filtering
			// Convert FileInfo to string paths for pipeline
			var includeFiles []string
			for _, file := range changedFiles {
				includeFiles = append(includeFiles, file.Path)
			}

			// #316: --compression-level is an override; 0, the default since
			// #1254, keeps content-aware per-chunk selection.
			effectiveCompression := compressionLevel
			previousUploadID := ""
			if previousManifest != nil {
				previousUploadID = previousManifest.UploadID
			}
			// #521: inherit the dataset chain identity from the predecessor so every
			// version shares one DatasetID; a first sync (no predecessor) leaves it
			// empty and the pipeline starts a new dataset (this upload = root, v1).
			datasetID, versionOrdinal := manifest.NextVersion(ctx, previousManifest, store.fetcherFor(previousManifest))
			// #1454: a --force version is full, but stays in the dataset.
			// #1890 review round 3: it records the HEAD it replaced, so a
			// prune knows which line of the dataset it continues. Round 4:
			// only when that is the dataset's only head among every manifest
			// listed, for --force and for a full version in place of a chain
			// of two roots (#1870) or of legacy chunks (#1642) alike. In a
			// fork it may be another writer's tip, so the full version
			// records none and continues nothing. #2726 review: among
			// stored, which holds every manifest listed and, in place of a
			// legacy chain, the chain's too (withChain): a version whose
			// dataset can't be told is taken for another head.
			// #3053: it records the time a read counts that HEAD from, as
			// not_before, when it is later than its own: a read counts it
			// from there only while that HEAD is stored. The #3089 review,
			// round 7: as a read of its dataset counts it, over the
			// dataset's members (readCountedTime) in the listing, not in
			// stored, which holds a legacy chain's versions no lister finds.
			var replaces string
			var notBefore time.Time
			if id, ord, ok := manifest.NextFullVersion(ctx, replaced, stored); ok {
				datasetID, versionOrdinal = id, ord
				if listed != nil && manifest.OnlyHead(ctx, replaced, stored) {
					replaces, notBefore = replaced.UploadID, readCountedTime(ctx, listed, replaced.UploadID, id)
				}
			}

			// #2314: a sync saves its partial manifest, as upload does, but
			// not under --writer-id, the fleet's layout, whose writer roles
			// can't delete it once the version is recorded.
			savePartial := resolvedWriterID == ""
			pipelineConfig := newSyncPipelineConfig(syncPipelineParams{
				bucket:           bucket,
				prefix:           prefix,
				region:           cargoconfig.ClientBucketRegion(s3Client, bucket), // #986: the bucket's, after any redirect
				writerID:         resolvedWriterID,
				storageClass:     storageClass,
				tagChunks:        tagChunks, // #1077
				shardCount:       shardCount,
				trackDeletes:     trackDeletes,
				allowEmptySource: allowEmptySource, // #1959 review round 2
				maxDeletePercent: maxDeletePercent, // #1959 review round 2
				shardStrategy:    shardStrategy,
				compressionLevel: effectiveCompression,
				sourcePath:       absPath,
				sourceLink:       root.Link(), // #1359
				includeFiles:     includeFiles,
				excludePatterns:  excludes,         // #1784: a full sync's pipeline scans the tree itself
				fileChecksums:    !noFileChecksums, // #725: on unless explicitly disabled
				syncType:         syncType,
				previousUploadID: previousUploadID,
				deletedPaths:     delta.Deleted,  // #555: persist deletions (empty unless --track-deletes)
				datasetID:        datasetID,      // #521
				versionOrdinal:   versionOrdinal, // #521
				replaces:         replaces,       // #1890 review round 3
				notBefore:        notBefore,      // #3053
				s3Client:         writeClient,    // #1506
				enc:              enc,            // #990
				cleanupOnFailure: true,           // #1563
				partialManifest:  savePartial,    // #2314
				chunkFlags:       chunkFlags,     // #1647
				projectID:        projectID,      // #1897
				// #1798 review round 1: an incremental keeps its dataset's mode.
				parentMode: parentTransferMode(previousManifest),
			})
			switch notice, mixes := syncModeNotice(chunkFlags, parentTransferMode(previousManifest), encryptManifest, " (sync --force)"); {
			case mixes:
				// #1854: it changes what prune can do, so --quiet doesn't hide it.
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), notice)
			case notice != "" && !quiet:
				_, _ = fmt.Fprint(cmd.OutOrStdout(), notice)
			}
			// Issue #30: AI file-type detection, if configured.
			pipelineConfig.MagikaConfig = magikaConfigFromViper()
			pipelineConfig.Quiet = quiet // #1254: the pipeline's own lines too
			// #1766: the files it may leave out are a share of the source's.
			pipelineConfig.SourceFiles = int64(len(localFiles))

			// #991: the pre-write cap gate upload and ghostship run have (#629). Sync
			// had none, so a cron'd sync ran past every volume quota and budget. The
			// cycle adds the changed files' bytes, as one object each when the
			// pipeline will store them directly (#1294). A budget store that can't
			// be loaded refuses the sync (#1078); --ignore-budget skips the check.
			var costMgr *cost.Manager
			var budgetHold *cost.BudgetHold // #2880: the gate's reservation, if it made one
			gate := newGateContext(ctx)     // #2754 review, round 3
			defer gate.stop()
			if !ignoreBudget {
				if costMgr, err = loadBudgetGate(gate.ctx, cmd.ErrOrStderr(), "sync"); err != nil {
					return err
				}
				if costMgr != nil {
					load := budgetLoad{sizeGB: float64(totalSize) / (1024 * 1024 * 1024),
						objects: gateObjects(ctx, pipelineConfig, absPath, len(changedFiles))}
					load.small = smallFiles(load.objects, changedFiles)                             // #2198
					load.members = gateMembers(load.objects, pipelineConfig, absPath, changedFiles) // #1970
					load.location = cost.UploadLocation(bucket, prefix)                             // #3018
					hold, err := enforceBudgetCaps(ctx, cmd.ErrOrStderr(), costMgr, projectID, cargoconfig.StorageClass(storageClass),
						cargoconfig.ClientBucketRegion(s3Client, bucket), load)
					if err != nil {
						return err
					}
					budgetHold = hold
					defer endBudgetHold(cmd.ErrOrStderr(), hold) // #2880: released after the record, or left for a resume
				}
			}

			pipe, err := pipeline.NewPipeline(pipelineConfig)
			if err != nil {
				return fmt.Errorf("failed to create pipeline: %w", err)
			}
			// #3155 review, round 3: the lock of the upload's runs (#3137) is
			// held past a refused version's delete (refusedVersion), as upload's is.
			defer func() { _ = pipe.Close() }()
			jsonRes.UploadID = pipelineConfig.UploadID // #1279: a failure can name it
			// #1773: the version this sync builds on, as it is stored now, beside
			// the resume state, as `upload --incremental` saves it (#1625): a
			// `cargoship resume` of an interrupted sync compares the version with
			// how the sync found it. Kept only while a state to resume is.
			defer saveParentSnapshot(cmd.ErrOrStderr(), pipelineConfig.UploadID, parent, resume.CycleSync)()

			// Inform user about filtered upload
			if !quiet {
				printSyncUpload(len(includeFiles), len(delta.Same))
			}

			// #2314: SIGINT or SIGTERM stops the run as it stops upload's
			// (#1244): it keeps what it stored, saves its partial manifest and
			// resume state, aborts its open multipart uploads, and the sync
			// exits 130 or 143. Sync caught neither, so a cron timeout or a
			// shutdown killed it mid-run and saved nothing.
			runCtx, caughtSignal, stopSignals := signalHandler(ctx)
			boundBudgetHolds(runCtx, budgetHold)                                   // #2991: its end, after a signal
			nameBudgetHold(cmd.ErrOrStderr(), budgetHold, pipelineConfig.UploadID) // #2880 review
			result, err := pipe.Run(runCtx, absPath)
			ranBudgetHold(cmd.ErrOrStderr(), budgetHold, result, cost.UploadLocation(bucket, prefix)) // #2880 review: by what the run stored
			// #2710: the handler is held until the run's cost is recorded,
			// below, or what a refused version leaves is (holdSignals). A
			// run that saw the signal's cancellation finds it caught now:
			// the handler records it first.
			sig := caughtSignal()
			if interruptedRun(sig, result, err) {
				stopSignals()
				// #2314 review: resumable only when the run saved a state. One
				// stopped before its first write (with no result: the upload
				// ID check's listing) saved none.
				return &syncInterruptedError{InterruptedError: &InterruptedError{Signal: sig, UploadID: pipelineConfig.UploadID, Manifest: manifestMayLandAt(result)},
					partial: pipelineConfig.EnablePartialManifest, saved: resumableState(pipelineConfig.UploadID),
					started: syncStored(result), trust: resumeTrustFlags(pipelineConfig.PreviousUploadID, trustPlaintext, trustKeys)}
			}
			// As it failed on its own (#2038 review), as upload says it. A
			// sync that completed stops once its cost is recorded, below, as
			// upload does (#2754 review).
			var said os.Signal
			if sig != nil && !runCompleted(result, err) {
				warnSignalOnFailure(cmd.ErrOrStderr(), sig, "upload "+pipelineConfig.UploadID)
				said = sig
			}
			runErr := err
			held := holdSignals(caughtSignal, stopSignals, said, func(late os.Signal) {
				warnRunSignal(cmd.ErrOrStderr(), late, pipelineConfig.UploadID, result, runErr)
			})
			defer held.end()
			if err != nil {
				return fmt.Errorf("sync failed: %w", err)
			}
			if err := syncResultError(result); err != nil {
				// #1506: the parent changed, so the version wasn't recorded and
				// what it stored is removed. #2039: what that delete leaves is
				// recorded, as this sync would record what it stored.
				if refused := refusedVersion(ctx, s3Client, bucket, prefix, result.UploadID, result.Errors,
					heldRecorder(runCtx, cmd.ErrOrStderr(), costMgr, completedCost{projectID: projectID,
						storageClass: storageClass, region: cargoconfig.ClientBucketRegion(s3Client, bucket),
						uploadID: result.UploadID, location: cost.UploadLocation(bucket, prefix), gate: gate,
						hold: budgetHold, started: result.Started}), budgetHold); refused != nil { // #3011
					return refused
				}
				return err
			}
			// #991: record what this sync stored, so its project's quota and the
			// global ceiling fill. Best-effort: the bytes are already in S3.
			// #2198: with its objects under 128 KB, where the run knows each
			// one's size. #2754 review, round 2: under runCtx, which a signal
			// the handler holds cancels, so the signal cuts its live prices
			// short (costRecordContexts).
			recorded := recordCompletedCost(runCtx, cmd.ErrOrStderr(), costMgr, completedCost{
				projectID: projectID, storageClass: storageClass, region: cargoconfig.ClientBucketRegion(s3Client, bucket),
				uploadID: result.UploadID, bytes: result.TotalBytes, stored: result.StoredBytes(), objects: result.StoredObjects(),
				usage: []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(storageClass), SizeBytes: result.TotalBytes,
					StoredBytes: result.StoredBytes(), Objects: result.StoredObjects(), Small: result.SmallObjects()}},
				location: cost.UploadLocation(bucket, prefix), gate: gate, hold: budgetHold, completed: true, started: result.Started, // #3011
			})
			// #2710: recorded, so a signal from here on has its default
			// handling again. #2754 review: one caught since the run stops it
			// here, as upload's does, without the summary.
			late := held.release()
			if late != nil {
				warnStoppedAfterRecord(cmd.ErrOrStderr(), late, result.UploadID, recorded, nil)
			}

			// Success summary
			if !quiet && late == nil {
				termsafe.Printf("\n✅ Sync complete!\n")
				termsafe.Printf("   Upload ID: %s\n", result.UploadID)
				termsafe.Printf("   Sync type: %s (detected)\n", syncType)
				if previousManifest != nil {
					termsafe.Printf("   Previous: %s (detected)\n", previousManifest.UploadID)
				}
				termsafe.Printf("   Delta: %s\n", delta.SummaryString())
				termsafe.Printf("   Location: s3://%s/%s\n", bucket, prefix)
			}

			// #1279: the tree scan's skip counts stand; the pipeline scanned only
			// the changed files.
			skipped := jsonRes.Skipped
			jsonRes.setFromPipeline(pipe, result, encryptManifest)
			jsonRes.Skipped = skipped
			// A first sync starts a dataset of its own: this upload, v1.
			jsonRes.DatasetID, jsonRes.Version, jsonRes.Deleted = datasetID, versionOrdinal, len(delta.Deleted)
			if jsonRes.DatasetID == "" {
				jsonRes.DatasetID = result.UploadID
			}
			// #1766: the files it left out, which exit 1.
			return leftOutError(cmd.ErrOrStderr(), result)
		},
	}
	// #1279: with --json, stdout is one result object and the run's own
	// output goes to stderr.
	runSync := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !jsonOut {
			return runSync(cmd, args)
		}
		return runWithJSONResult(cmd, &jsonRes, func() error { return runSync(cmd, args) })
	}

	// #991: the budget options upload has.
	cmd.Flags().StringVar(&projectID, "project", "",
		"Project ID the sync's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only")
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false,
		"Skip the pre-sync budget/volume cap check, including the refusal when the budget store can't be loaded (#991, #1078)")
	cmd.Flags().StringVar(&storageClass, "storage-class", "STANDARD", "S3 storage class (STANDARD, GLACIER_IR, DEEP_ARCHIVE)")
	cmd.Flags().BoolVar(&tagChunks, "tag-chunks", false, tagChunksFlagHelp) // #1077: opt-in
	// #990: the same encryption options as upload.
	cmd.Flags().StringVar(&kmsKeyID, "kms-key-id", "", "AWS KMS key ID or ARN for encryption (data and manifests stored with SSE-KMS); default: the config file's storage.kms_key_id")
	cmd.Flags().BoolVar(&encryptManifest, "encrypt-manifest", false,
		"Encrypt the manifest with KMS envelope encryption (requires --kms-key-id); every file is then packed into chunks")
	cmd.Flags().IntVar(&shardCount, "shard-count", 10, "Number of shards for parallel uploads (1-100)")
	// #316: same wording as upload's flags, which these now share behavior with.
	cmd.Flags().StringVar(&shardStrategy, "shard-strategy", pipeline.ShardStrategyRoundRobin,
		"Shard distribution strategy (round-robin, hash, size, type, directory)")
	cmd.Flags().IntVar(&compressionLevel, "compression-level", 0, compressionLevelFlagHelp) // #1254
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	// NOT IMPLEMENTED (#678). manifest.hasChanged accepts SyncOptions and never reads
	// UseChecksum — detection is always size+mtime — so this flag silently did nothing
	// while promising "guaranteed accuracy". An integrity option that quietly no-ops is
	// worse than one that refuses, so setting it is now a usage error. Kept registered
	// rather than deleted so the failure names the reason instead of "unknown flag".
	cmd.Flags().BoolVar(&useChecksum, "checksum", false,
		"NOT IMPLEMENTED (#678): rejected if set. Change detection is size+mtime; use --force for a full re-upload")
	cmd.Flags().BoolVar(&trackDeletes, "track-deletes", false, "Track deleted files in manifest")
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext) // #1629: the version it builds on
	addTrustManifestKeyFlag(cmd, &trustKeys)            // #2363: and an encrypted one
	cmd.Flags().BoolVar(&allowEmptySource, "allow-empty-source", false,
		"Sync a source directory that holds no files (refused by default: an unmounted share looks empty)")
	cmd.Flags().IntVar(&maxDeletePercent, "max-delete-percent", manifest.DefaultMaxDeletePercent,
		"Refuse a sync that records more than this share (1-100) of the previous version's files deleted, or a --force "+
			"version that drops more than this share of the dataset's files. It is also the largest share of the source's "+
			"files a sync may leave out because they vanished, were replaced or changed while it read them. 100 turns these caps off")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be synced without uploading")
	cmd.Flags().BoolVar(&force, "force", false, "Upload every file again as a full version of the same dataset (reuses nothing stored before)")
	// #725: parity with `upload`. Previously sync had no such flag AND no checksums,
	// so fleet users got the no-checksum trade silently, with no way to decline it.
	cmd.Flags().BoolVar(&noFileChecksums, "no-file-checksums", false,
		"Disable per-file content checksums (faster, but 'verify --deep' can't confirm per-file integrity, "+
			"and a resume takes a stored file as unchanged on its size and modification time alone)")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Quiet mode (minimal output)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, uploadJSONFlagHelp) // #1279
	// Issue #520: writer isolation (fleet).
	cmd.Flags().StringVar(&writerID, "writer-id", "", "Writer identity for fleet isolation: objects go under writers/<id>/. 'auto' derives a stable per-host id; empty = single-writer layout. "+
		"Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused")
	// #1784: a ghostship watch path's exclude_patterns, so the full version a
	// fleet refusal names backs up what the agent's cycles do.
	cmd.Flags().StringArrayVar(&excludes, "exclude", nil,
		"Don't scan or back up paths matching this pattern, as a ghostship watch path's exclude_patterns: matched relative to "+
			"SOURCE_DIR, a pattern without / matches any path segment (a directory and all under it). Repeatable")

	return cmd
}

// syncPipelineParams carries the already-resolved inputs for a sync upload.
type syncPipelineParams struct {
	bucket           string
	prefix           string
	region           string
	writerID         string
	storageClass     string
	tagChunks        bool // #1077: opt-in lifecycle tag on data objects
	shardStrategy    string
	sourcePath       string
	previousUploadID string
	syncType         string
	shardCount       int
	compressionLevel int
	includeFiles     []string
	excludePatterns  []string // #710: watch_paths[].exclude_patterns
	// #725: record a per-file SHA-256 in the manifest. Defaults ON for every caller
	// (CSH-SEC-002); only `sync --no-file-checksums` turns it off.
	fileChecksums  bool
	deletedPaths   []string
	trackDeletes   bool
	datasetID      string // #521: inherited dataset chain identity ("" = new dataset)
	versionOrdinal int    // #521: this version's position in the chain
	replaces       string // #1890 review rounds 3, 4: the version a full version continues (Manifest.ReplacesManifestID); "" for any other version, or when it isn't known
	s3Client       *s3.Client
	notBefore      time.Time      // #3053: the time a read by date counts replaces from, which the full version records when it is later than its own (Manifest.NotBefore); zero for any other version
	enc            syncEncryption // #990
	// sourceLink is the symbolic link the source was given as, when the sync
	// followed it to sourcePath (#1359); "" for a directory.
	sourceLink string
	// cleanupOnFailure deletes what a failed run stored (#1563). An
	// interrupted sync keeps what it stored, and `cargoship resume` finishes
	// it (#1773), but one that failed otherwise leaves no state to resume
	// from, so nothing else finds those objects. A ghostship writer's role
	// grants no s3:DeleteObject by design
	// (fleet.WriterIAMPolicy), so its cycles leave them for the operator's
	// `cargoship delete`.
	cleanupOnFailure bool
	// partialManifest saves the run's partial manifest beside its chunks, as
	// upload does (#2314), so `cargoship resume` of an interrupted sync skips
	// what it stored. Without one, the resume found "no saved progress" and
	// uploaded everything again. The run deletes it once the version is
	// recorded, so a ghostship cycle, whose writer's role can't delete
	// (fleet.WriterIAMPolicy), saves none, nor does a `cargoship sync
	// --writer-id`, the fleet's layout, which the operator runs in the
	// agent's container with that role (a refused cycle names such a sync).
	partialManifest bool
	// ghostship is set for a `cargoship ghostship run` agent's cycle, which
	// its resume state records (#1625 review round 3).
	ghostship bool
	// chunkFlags are the chunk-only flags set on the command line
	// (chunkShapingFlags). Any packs the tree into chunks (#1647): automatic
	// direct mode makes none, and dropped them without a word.
	chunkFlags []string
	// parentMode is how the dataset an incremental builds on stores its
	// files (parentTransferMode), which the incremental keeps; "" for a full
	// version, which chooses afresh (#1798 review round 1).
	parentMode string
	// allowEmptySource and maxDeletePercent are the deletion guard the sync
	// runs with (#1450), which its resume state saves so a resume that works
	// the deletions out again guards them the same way (#1959 review round 2).
	allowEmptySource bool
	maxDeletePercent int
	// projectID is the project the cycle's cost is recorded under, which its
	// resume state records (#1897), so `cargoship resume` of an interrupted
	// cycle gates and records the upload under it: sync's --project, and a
	// ghostship cycle's writer id. "" records none.
	projectID string
}

// syncEncryption is how a sync stores a version (#990): data objects SSE-KMS
// under kmsKeyID ("" = the bucket default), and with encryptManifest the
// manifest envelope-encrypted under the same key. kmsClient encrypts that
// manifest.
type syncEncryption struct {
	kmsKeyID        string
	encryptManifest bool
	kmsClient       *kms.Client
}

// apply sets the encryption fields of cfg, through the same KMSKeyID path
// upload uses (#946), so every data object and manifest gets SSE-KMS.
func (e syncEncryption) apply(cfg *pipeline.PipelineConfig) {
	cfg.KMSKeyID = e.kmsKeyID
	cfg.EncryptManifest = e.encryptManifest
	if e.kmsClient != nil {
		cfg.KMSClient = e.kmsClient
	}
	// #1037: the direct fast path names each object after its file, which an
	// encrypted manifest exists to hide.
	if e.encryptManifest {
		pipeline.RequireChunkedUpload(cfg)
	}
}

// manifestKMS returns the KMS client as an encryption.KMSClient: a nil
// interface when there is none, never a typed nil.
func (e syncEncryption) manifestKMS() encryption.KMSClient {
	if e.kmsClient == nil {
		return nil
	}
	return e.kmsClient
}

// refuseEncryptionDowngrade fails a sync that would write the next version of
// an encrypted dataset with weaker encryption than prev's: under the bucket's
// default encryption, or with a plaintext manifest listing the changed files
// (#990). A different key is allowed (rotation), but not the AWS managed key
// aws/s3 (#2936). --force starts a new full version instead, which is how to
// drop encryption deliberately. shown is as for refuseWeakerEncryption.
func refuseEncryptionDowngrade(prev *manifest.Manifest, kmsKeyID string, encryptManifest bool, shown func() string) error {
	if prev == nil {
		return nil
	}
	return refuseWeakerEncryption(prev, "the previous version (upload "+prev.UploadID+")",
		passOr("--force to start a new full version"), kmsKeyID, encryptManifest, shown)
}

// refuseWeakerEncryption fails a write of the next version of an encrypted
// dataset with weaker encryption than prev's: its data under the bucket's
// default encryption, or a plaintext manifest listing the changed files
// (#990; `upload --incremental` too since #1652). A different key is
// allowed (rotation), but not the AWS managed key aws/s3, when prev's data
// is under another (#2936). version names prev in the usage error, and way says
// how past it, given pass, the flag that keeps the encryption, and keep,
// what it keeps (passOr; #1652 review round 3: a resumed upload can't pass
// it).
//
// #2844: the refusal names the key prev's manifest records its data under
// only when shown, the KMS key a guard found that data stored under, is that
// key; nil, or "", shows none. A guard trusts a plaintext manifest stored
// under a KMS key without comparing that key with the one its content
// records, so the key named as the one to pass was one whoever stored the
// manifest chose, and an operator who passed it stored the next version's
// data under it. Otherwise the refusal says to pass the key the data is
// stored under, and names none. shown is called only for that refusal: it
// may make a request.
func refuseWeakerEncryption(prev *manifest.Manifest, version string, way func(pass, keep string) string,
	kmsKeyID string, encryptManifest bool, shown func() string) error {
	if prev == nil || prev.Encryption == nil {
		return nil
	}
	if recorded := prev.Encryption.DataKMSKeyID; recorded != "" && kmsKeyID == "" {
		keep := way("--kms-key-id", "to keep encrypting this dataset")
		if shown != nil && encryption.SameKey(recorded, shown()) {
			return fmt.Errorf("%w: %s stored its data under KMS key %s; %s", ErrUsage, version, recorded, keep)
		}
		return fmt.Errorf("%w: %s records that its data is under a KMS key; %s. %s", ErrUsage, version, keep,
			unshownKeyAdvice("The key to give is", "its manifest", "nothing this run read shows its data stored under it"))
	}
	// #2936: so is a move from a key of the dataset's own to the AWS managed
	// key aws/s3, which was taken as a rotation. Every principal in the
	// account may use aws/s3 through S3, so s3:GetObject alone reads data
	// stored under it. An agent with no saved baseline checks a pulled config
	// against none (#2884), so this is the check that stops the move there.
	// The key ARN of aws/s3 can't be told from another key's without KMS, so a
	// dataset recorded under it by that ARN is refused too.
	if recorded, k := prev.Encryption.DataKMSKeyID, strings.TrimSpace(kmsKeyID); recorded != "" &&
		!encryption.IsAWSManagedS3Key(recorded) && encryption.IsAWSManagedS3Key(k) {
		managed := fmt.Sprintf("this write would store it under %s, the AWS managed key, which every principal in the "+
			"account may use through S3, so s3:GetObject alone would read it", k)
		keep := way("--kms-key-id", "with a customer managed key, to keep this dataset's data out of the AWS managed key")
		if shown != nil && encryption.SameKey(recorded, shown()) {
			return fmt.Errorf("%w: %s stored its data under KMS key %s, and %s; %s", ErrUsage, version, recorded, managed, keep)
		}
		return fmt.Errorf("%w: %s records that its data is under a KMS key other than the AWS managed key, and %s; "+
			"%s. %s", ErrUsage, version, managed, keep,
			unshownKeyAdvice("The key to give is", "its manifest", "nothing this run read shows its data stored under it"))
	}
	if prev.Encryption.ManifestEncrypted && !encryptManifest {
		return fmt.Errorf("%w: %s has an encrypted manifest; %s",
			ErrUsage, version, way("--encrypt-manifest", "to keep its file names encrypted"))
	}
	return nil
}

// unshownKeyAdvice is what a refusal that names no KMS key says of the one to
// give (#2844): give leads up to the key the data is stored under, and the
// key the manifest named records isn't named, for the reason unshown gives.
func unshownKeyAdvice(give, manifest, unshown string) string {
	return fmt.Sprintf("%s the key its data is stored under, which a HEAD of one of its data objects shows (aws s3api "+
		"head-object reports it as SSEKMSKeyId). The key %s records isn't named: %s, and whoever stored that "+
		"manifest chose it", give, manifest, unshown)
}

// passOr is refuseWeakerEncryption's way past for a writer that may pass the
// flag: pass it, or remedy, the way to write a version without that
// encryption deliberately, one that doesn't build on the version refused.
func passOr(remedy string) func(pass, keep string) string {
	return func(pass, keep string) string {
		return fmt.Sprintf("pass %s %s, or %s without it", pass, keep, remedy)
	}
}

// syncSourceCaseProbe, when set, is the pipeline's ProbeSourceCase for each
// sync and ghostship cycle: a hook for tests, which make a source on a
// filesystem that keeps case read as one that ignores it (#2297 review). A
// run leaves it nil, and the pipeline probes the source.
var syncSourceCaseProbe func(dir string) *bool

// newSyncPipelineConfig builds the pipeline config for `cargoship sync`.
//
// #425: this MUST set UseRealS3 + S3Client. Without them NewPipeline defaults
// UseRealS3 to false, which silently selects the simulated read-and-discard
// uploader and skips the manifest — so sync would report success while
// transferring nothing. Extracted from the command closure so a test can assert
// the real-upload fields are set (the closure itself is not unit-testable).
//
// #1038: it starts from pipeline.DefaultUploadConfig, which sets UseRealS3, the
// manifest and the archive format, including the frame index sync never had.
// Partial manifests and cleanup on failure are the caller's (partialManifest,
// cleanupOnFailure): `cargoship sync` has both since #1563 and #2314, and a
// ghostship cycle neither. Ghostship agents run with write-only credentials
// (pkg/fleet's policy grants no s3:DeleteObject), and both need deletes.
func newSyncPipelineConfig(p syncPipelineParams) *pipeline.PipelineConfig {
	cfg := pipeline.DefaultUploadConfig()
	cfg.S3Bucket = p.bucket
	cfg.S3Prefix = manifest.NormalizePrefix(p.prefix) // #1012: one form for every key
	cfg.S3Region = p.region
	cfg.WriterID = p.writerID
	cfg.S3StorageClass = p.storageClass
	cfg.TagChunks = p.tagChunks // #1077
	cfg.ShardCount = p.shardCount
	cfg.SourcePath = p.sourcePath
	cfg.SourceLink = p.sourceLink // #1359
	// #2297 review: nil but in tests.
	cfg.ProbeSourceCase = syncSourceCaseProbe

	// Real S3 upload — see the #425 note above.
	cfg.S3Client = p.s3Client

	// #316: forwarded sync flags.
	cfg.ShardStrategy = p.shardStrategy
	cfg.CompressionLevel = p.compressionLevel

	// #725: per-file content checksums. This MUST be set here: it was previously
	// left at Go's zero value on this path, so `cargoship sync` and every
	// ghostship fleet agent silently recorded NO per-file checksums, while
	// upload.go set it from --no-file-checksums and the field documented itself as
	// "on by default". The unattended write-only path — where nobody is watching
	// and the operator cannot read objects back — had the weaker guarantee.
	cfg.FileChecksums = p.fileChecksums

	// #148: incremental sync configuration.
	cfg.IncludeOnlyFiles = p.includeFiles
	cfg.ExcludePatterns = p.excludePatterns
	cfg.SyncType = p.syncType
	cfg.PreviousUploadID = p.previousUploadID
	cfg.DeletedPaths = p.deletedPaths
	cfg.TrackDeletes = &p.trackDeletes // #1757
	// #1959 review round 2: the guard, for a resume that plans again.
	cfg.AllowEmptySource, cfg.MaxDeletePercent = p.allowEmptySource, p.maxDeletePercent

	// #521: dataset-versioning identity, inherited from the predecessor.
	cfg.DatasetID = p.datasetID
	cfg.VersionOrdinal = p.versionOrdinal
	cfg.Replaces = p.replaces // #1890 review round 3
	// #3053: and the time a read counts it from.
	cfg.NotBefore = p.notBefore
	// #1625 review: so a resume of the cycle says what it is, and whose
	// (round 3).
	cfg.SyncCycle = resume.CycleSync
	if p.ghostship {
		cfg.SyncCycle = resume.CycleGhostship
	}
	// #1897: a cycle's state recorded no project, so a resume of an
	// interrupted one gated on the global ceiling alone, and recorded the
	// upload under no project.
	cfg.ProjectID = p.projectID

	// #990: sync used to set no KMS field, so every sync and ghostship version
	// was stored under the bucket's default encryption.
	p.enc.apply(cfg)

	// #1563: a failed run deletes what it stored, as upload's does (#158). The
	// objects of a failed sync had nothing to find them by: delete said
	// NoSuchKey, and the next sync uploaded them again under a new ID. An
	// interrupted run is not cleaned up (its deletes would be cancelled too);
	// delete removes it.
	cfg.CleanupOnFailure = p.cleanupOnFailure
	cfg.EnablePartialManifest = p.partialManifest // #2314

	// #1647: a chunk-only flag packs the tree into chunks. #1798 review
	// round 1: but an incremental keeps the transfer mode of the dataset it
	// builds on, so a dataset's mode changes only at a full version. A
	// chunk-only flag on a small tree mixed a direct dataset, and prune
	// refuses a mixed one. On a direct dataset the flags apply from its next
	// full version.
	switch p.parentMode {
	case resume.TransferModeChunked:
		pipeline.DisableAutoDirectUpload(cfg)
	case resume.TransferModeDirect:
		pipeline.KeepDirectUpload(cfg)
	default:
		if len(p.chunkFlags) > 0 {
			pipeline.DisableAutoDirectUpload(cfg)
		}
	}
	return cfg
}

// parentTransferMode is how m, the dataset an incremental sync builds on with
// its chain merged, stores its files (#1798 review round 1):
// resume.TransferModeDirect when each file is its own object, and
// resume.TransferModeChunked when it has chunks, as a mixed one does too,
// since chunks store any file. It is "" when m is nil, as for a full
// version, or stores neither, as a dataset of deletions only.
func parentTransferMode(m *manifest.Manifest) string {
	switch {
	case m == nil:
		return ""
	case m.IsDirectUpload():
		return resume.TransferModeDirect
	case len(m.Chunks) > 0:
		return resume.TransferModeChunked
	}
	return ""
}

// syncModeNotice is the line sync (and a ghostship run cycle) prints about the
// transfer mode a version takes, or "" for none: a version with chunk-only
// flags packs into chunks (chunkFlagsNotice), but an incremental of a dataset
// whose versions are direct objects (parentMode) keeps that, and the flags
// wait for a full version, which how says how to write (#1798 review round
// 1), unless --encrypt-manifest packs it into chunks anyway, which mixes the
// dataset (round 2). mixes reports that last case: the line is then a
// warning, which --quiet doesn't hide, and a cycle logs at WARN and puts in
// its heartbeat (#1854).
func syncModeNotice(chunkFlags []string, parentMode string, encryptManifest bool, how string) (line string, mixes bool) {
	switch {
	case parentMode == resume.TransferModeDirect && encryptManifest:
		return encryptManifestModeNotice(), true
	case len(chunkFlags) == 0:
		return "", false
	case parentMode == resume.TransferModeDirect:
		return chunkFlagsDeferredNotice(chunkFlags, how), false
	}
	return chunkFlagsNotice(chunkFlags), false
}

// completedCost is one finished upload or sync to record against a budget.
type completedCost struct {
	projectID    string
	storageClass string
	region       string
	uploadID     string
	bytes        int64
	// stored is what S3 stores of it, which its storage is priced on
	// (#1702): pipeline.Result.StoredBytes, or, for an upload recorded from
	// its manifest, manifest.UploadStoredBytes. 0 is not known, priced on
	// bytes.
	stored  int64
	objects int64 // data objects stored (pipeline.Result.StoredObjects); 0 = not known (#1294)
	// usage is what it stored in each storage class (uploadClassUsage), for
	// one whose objects can be in several (--auto-tier, #1497, #1607); nil
	// records bytes and objects in storageClass.
	usage []cost.ClassUsage
	tags  map[string]string // the upload's --tag values
	// location is where the upload is stored, cost.UploadLocation(bucket,
	// prefix), which each class's accrual entry records (#1472), so a delete
	// there closes it and reconcile checks it unasked.
	location string
	// resumed is, for a resume's record of the whole upload, what the
	// upload's interrupted runs stored before it, which each class's
	// accrual entry books from the first run's start (#2199); nil for any
	// other record.
	resumed *resumedRun
	// gate is the context the budget gate's manager, which records c, was
	// loaded under, which the record bounds (gateContext); nil when the
	// record loads its own.
	gate *gateContext
	// hold is the budget gate's reservation for the run c records (#2880
	// review): a record that is saved marks it counted, so the command
	// releases it; nil for none.
	hold *cost.BudgetHold
	// started is when the run c records started storing, as early as is
	// known, by this host's clock: its pipeline's start
	// (pipeline.Result.Started), or zero for a record of no run of this
	// command's, which stored nothing. The record books the run's storage
	// from it, or from when hold's gate let the run through, whichever is
	// earlier (storedFrom, #3011).
	started time.Time
	// completed is set when c records a run that completed (#2880 review,
	// round 3): a record that fails, retried, marks hold as a completed
	// upload's that no record counts (unrecordedBudgetHold), whose way on
	// is `budget reconcile --adopt`, not a resume. A refused version's
	// leftovers aren't a completed run's.
	completed bool
	// listed is set when c records what a listing found of the upload, a
	// refused version's leftovers (heldRecorder): a write its run sent that
	// S3 never answered may be stored after that listing, so the record
	// doesn't release hold then (BudgetHold.RecordedListed, #2880 review,
	// round 8).
	listed bool
	// swept is what a resume's sweep deleted, which the record books once
	// it saves c, before it marks hold (recordResumeCost, #2043 review M1):
	// the record's end is once both are booked (#2989 review, round 4).
	// Booked after the mark, the deletion took from the bound the mark's
	// end gave the hold's release (cost.BudgetHold.EndBy).
	swept []cost.AccrualDeletion
}

// costRecordBound bounds a record of an upload's cost (#2754 review, round
// 2): the load of the budget store and the saves to it, as an s3:// store
// makes them. The record ran on the command's context, which nothing times
// out, so a budget store or a Price List that took the request and never
// answered held the run, and a signal the run's handler held (#2710) didn't
// stop it: a supervisor that escalated to SIGKILL lost the record. A var, so
// a test can shorten it.
var costRecordBound = 2 * time.Minute

// costPricingBound bounds the live prices a cost record asks for, within
// costRecordBound. A price not had by then is the dated built-in table's,
// which the record warns of, as it does when the Price List fails: the
// record is made, never skipped for a price. A var, so a test can shorten it.
var costPricingBound = pricingpkg.FetchTimeout

// costRecordContexts returns the contexts a cost record runs under, from ctx,
// the caller's, and done, which ends them. store, which the budget store is
// loaded under, an s3:// store reads and writes under, and the record's
// budget alerts are sent under (#2754 review, round 3, 3), has ctx's values,
// and costRecordBound, but not ctx's cancellation, so a signal that cancels
// ctx doesn't lose the record. price, which the record's live prices are
// asked under, ends with ctx, as the signal a run's handler holds through the
// record cancels its context, or at costPricingBound: the record then takes
// the table's prices.
func costRecordContexts(ctx context.Context) (store, price context.Context, done func()) {
	store, cancelStore := context.WithTimeout(context.WithoutCancel(ctx), costRecordBound)
	price, cancelPrice := context.WithTimeout(ctx, costPricingBound)
	return store, price, func() {
		cancelPrice()
		cancelStore()
	}
}

// gateContext is the context a budget gate's manager is loaded under, which
// its s3:// store reads and writes under for as long as it is used, the
// run's cost record among them (#2754 review, round 3). The store kept the
// command's context, which nothing times out, so a store that took the
// record's save and never answered held the run past the signal its handler
// held. It has the command's values, and its cancellation until the record
// starts, which then bounds it by costRecordBound, as the store a record
// loads itself is (costRecordContexts). The signal a run's handler holds
// cancels the run's context, never this one.
type gateContext struct {
	ctx    context.Context
	cancel context.CancelFunc
	unlink func() bool
	once   sync.Once
}

// newGateContext returns a gateContext of parent, the command's context. The
// caller defers its stop.
func newGateContext(parent context.Context) *gateContext {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	return &gateContext{ctx: ctx, cancel: cancel, unlink: context.AfterFunc(parent, cancel)}
}

// record starts the bound of the cost record, the first time it is called:
// from then on the command's cancellation doesn't reach g, and costRecordBound
// ends it. A nil g, a record with no gate's manager, does nothing.
func (g *gateContext) record() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		g.unlink()
		time.AfterFunc(costRecordBound, g.cancel)
	})
}

// stop ends g's context.
func (g *gateContext) stop() {
	g.unlink()
	g.cancel()
}

// costOutcome is what a cost record came to (recordCompletedCost), which
// the warning of a signal that stopped a run once the record was made says
// (warnStoppedAfterRecord, #2754 review, round 3, 2).
type costOutcome int

const (
	// costRecorded is a record made and saved.
	costRecorded costOutcome = iota
	// costUntracked is no record: the upload names no project, and no budget
	// store exists, so no budget tracks it.
	costUntracked
	// costFailed is a record that failed, or wasn't saved, which its warning
	// says.
	costFailed
)

// said is what o was, as warnStoppedAfterRecord says it of a completed
// upload.
func (o costOutcome) said() string {
	switch o {
	case costRecorded:
		return "the upload is complete, and its cost is recorded"
	case costUntracked:
		return "the upload is complete, and no budget tracks its cost: it names no project, and there is no budget store"
	}
	return "the upload is complete, but its cost isn't recorded, as the warning above says"
}

// recordCompletedCost records c against its project and the global ceiling
// (#991), so `budget status` and the next pre-write gate see it, one record
// per storage class (#1607). It records when c names a project, as upload
// does, or when a budget store exists, so the global ceiling fills too; an
// unbudgeted sync never creates a store. mgr is the manager the gate loaded,
// nil when the gate was skipped; one is loaded if needed. Best-effort: a
// failure is a warning on warn, since the bytes are already in S3. It
// returns what the record came to: costRecorded once it recorded c, and
// saved it.
func recordCompletedCost(ctx context.Context, warn io.Writer, mgr *cost.Manager, c completedCost) costOutcome {
	if c.projectID == "" && !budgetStoreExists() {
		c.unrecorded(warn)
		return costUntracked
	}
	// #2754 review, round 2: bounded, and priced from the table once ctx
	// ends (costRecordContexts).
	store, price, done := costRecordContexts(ctx)
	defer done()
	if mgr == nil {
		var err error
		if mgr, err = loadCostManager(store); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v\n", err)
			c.outOfTime(store)
			c.unrecorded(warn)
			return costFailed
		}
	} else {
		c.gate.record() // #2754 review, round 3: the gate's store is bounded too
	}
	usage := c.usage
	if len(usage) == 0 {
		usage = []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(c.storageClass), SizeBytes: c.bytes, StoredBytes: c.stored,
			Objects: c.objects}}
	}
	usage = c.resumed.from(c.hold).usage(locatedUsage(usage, c.location)) // #2199, #3011 review, round 2
	usage = storedFromUsage(usage, storedFrom(c.hold, c.started))         // #3011
	// #2754 review, round 3, 3: its budget alerts under store, which the
	// signal and the prices' bound don't end.
	if err := mgr.RecordCompletedUploadPriced(store, price, c.uploadID, usage, c.region, c.uploadID, c.projectID, c.tags); err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  cost tracking failed: %v\n", err)
		c.outOfTime(store)
		c.unrecorded(warn)
		return costFailed
	}
	if len(c.swept) > 0 {
		reps := recordEach(price, mgr, warn, c.swept)
		printDeletions(warn, warn, reps, "the objects the resume removed", "the resumed upload")
		printOverruns(warn, mgr.BudgetOverruns(earlyDeletionBookings(reps)), "the early deletion it booked")
	}
	if c.listed {
		c.hold.RecordedListed() // #2880 review, round 8: unless a write it sent may land after the listing
	} else {
		c.hold.Recorded() // #2880 review: the run's reservation may go
	}
	return costRecorded
}

// outOfTime bounds c's hold's final writes by the deadline of store, the
// context a record of c that failed ran under (costRecordContexts), once
// the record ran out of it (#2991): the hold's unrecorded mark, and its
// leave, then share costEndBound from the record's end (cost.BudgetHold.EndBy,
// #2989 review, round 3), where the store that held the record to its
// bound would hold each for its own 30 s. They are tried, as the store may
// answer them: one cut at once left the store holding the reservation as a
// running upload's, not a completed one's. A record that failed in time
// bounds nothing.
func (c completedCost) outOfTime(store context.Context) {
	if store.Err() == nil {
		return
	}
	if deadline, ok := store.Deadline(); ok {
		endBudgetHoldBy(c.hold, deadline)
	}
}

// unrecorded marks c's hold, when c records a run that completed, as one
// whose upload no record counts (#2880 review, round 3).
func (c completedCost) unrecorded(warn io.Writer) {
	if c.completed {
		unrecordedBudgetHold(warn, c.hold, c.location)
	}
}

// locatedUsage is a copy of usage with each class's Location set to
// location, where the upload is stored (#1472).
func locatedUsage(usage []cost.ClassUsage, location string) []cost.ClassUsage {
	out := slices.Clone(usage)
	for i := range out {
		out[i].Location = location
	}
	return out
}

// storedFrom is when a run began storing, as early as is known (#3011):
// when hold's gate let it through, or started, its pipeline's start,
// whichever is earlier; zero when neither is known. Its run stores nothing
// before either, so a record of it books its storage from then, and not
// from the record's time, which left what it stored until its record
// booked nowhere once the record released hold's reservation. Not when the
// data hold's reservation took in from an earlier run was stored: a
// resume's earlier runs are booked from their own start (#2199). The gate's
// time is the store's clock's, which the gate counted the run's reservation
// from, so from it the record's entry counts what the reservation did; the
// earlier of the two errs high, by at most this host's clock's skew from
// the store's.
func storedFrom(hold *cost.BudgetHold, started time.Time) time.Time {
	gated := hold.Gated()
	switch {
	case gated.IsZero():
		return started
	case started.IsZero() || gated.Before(started):
		return gated
	}
	return started
}

// storedFromUsage is a copy of usage with each class's StoredFrom set to
// from where it sets none (#3011).
func storedFromUsage(usage []cost.ClassUsage, from time.Time) []cost.ClassUsage {
	out := slices.Clone(usage)
	for i := range out {
		if out[i].StoredFrom.IsZero() {
			out[i].StoredFrom = from
		}
	}
	return out
}

// syncParent is the version a sync builds on as it was stored when the sync
// read it (#1506): every object under its uploads/<id>/, its manifest and its
// own data objects, by key and ETag. Nothing leases that version, so a delete
// or a dataset prune can remove or rewrite it while the sync uploads, and the
// version the sync then records chains to a manifest that is gone. guard makes
// the sync look at it again just before it writes its own manifest.
type syncParent struct {
	client   *s3.Client
	bucket   string
	prefix   string
	uploadID string
	objects  map[string]string // key -> ETag
	// modified is when S3 listed each of objects as written, S3's time and
	// not this machine's (#1847 review round 2), and nil when the snapshot
	// wasn't listed with times.
	modified map[string]time.Time
	// sizes are the sizes S3 listed each of objects with, and nil when the
	// snapshot wasn't listed with them (#2005 review F2).
	sizes map[string]int64
	// unlisted is the ETag, by key, of each manifest object a read parsed
	// and judged that objects holds with the "" of a listing that gave no
	// ETag, as an S3-compatible store's may while its reads give one
	// (#2026). A listing can't show such an object rewritten, so the check
	// at the write reads it again by a HEAD (headUnlisted).
	unlisted map[string]string
	// heads are the ETags a HEAD after the listing gave of the final
	// manifests it listed with none, by key, and headless says, by key, why
	// one of those has none (headManifests, #2070). headed is set once the
	// HEADs were made. A write-only writer's cycle, which reads no
	// manifest, records them of a version it found rewritten, as unlisted
	// holds a read's. #2075: and the check at the write HEADs a key of heads
	// again (headUnlisted), and compares the size of one of headless
	// (sizeHeadless).
	heads, headless map[string]string
	headed          bool
	// warn is where the check at the write warns of each final manifest of
	// headless that a manifest of its size written over it can't be told
	// from, as a listing gives no time it was last modified (untoldUnlisted,
	// #2111), naming p's version as version; a nil warn drops the warning.
	// told holds the keys warned of, each once, as a resume warns of them
	// before the write.
	warn    io.Writer
	version string
	told    map[string]bool
}

// snapshotSyncParent records the stored state of upload uploadID, the version
// a sync just resolved as its predecessor. A manifest already gone is the
// error verify would return.
func snapshotSyncParent(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string) (*syncParent, error) {
	p := &syncParent{client: client, bucket: bucket, prefix: prefix, uploadID: uploadID}
	objects, modified, sizes, err := uploadRootListingSized(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		return nil, fmt.Errorf("record the previous version (upload %s) this sync builds on: %w", uploadID, err)
	}
	if !hasFinalManifest(objects) {
		return nil, &parentChangedError{uploadID: uploadID, what: "was deleted"}
	}
	p.objects, p.modified, p.sizes = objects, modified, sizes
	return p, nil
}

// snapshotReadParent is snapshotSyncParent of upload uploadID, the version a
// sync read at read, the manifest object it parsed, and resolved as its
// predecessor (#1978). The listing comes after the read, so a rewrite of the
// manifest between the two, as a `cargoship balance --execute` or a `dataset
// prune` makes, was in the snapshot, and the check at the write didn't see
// it: the new version was recorded on a manifest nothing judged. The
// snapshot holds the ETag of the object read instead (holdRead), as #1796
// has an incremental upload's.
func snapshotReadParent(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string,
	read manifest.ManifestSource) (*syncParent, error) {
	p, err := snapshotSyncParent(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		return nil, err
	}
	if err := p.holdRead(ctx, read); err != nil {
		return nil, err
	}
	return p, nil
}

// holdRead sets the snapshot's entry for read, the manifest object a read
// before the snapshot's listing parsed, to the ETag the read reported
// (readETag), and leaves out of it each final manifest at a key a read tries
// before read's (dropStoredSinceTheRead): the read found none there, so one
// the listing holds was stored since, and a reader resolves the version by
// it now (#1971 review). The check at the write then sees either as a
// rewrite (compare). A read that reports no ETag, as from a proxy or an
// S3-compatible store that drops the header, is refused: a rewrite after it
// can't be told (#1796 review). So is a version no read was recorded of
// (#2014 review N1). A listing that gives no ETag for read's key is checked
// by a HEAD (holdUnlisted).
func (p *syncParent) holdRead(ctx context.Context, read manifest.ManifestSource) error {
	if read.Key == "" {
		return fmt.Errorf("no read was recorded for upload %s, %s, so a rewrite of its manifest between that "+
			"read and the listing of the version's objects after it can't be told (#1978), and nothing was stored",
			p.uploadID, syncBuildsOn.name)
	}
	if read.ETag == "" {
		return fmt.Errorf("no ETag was reported for s3://%s/%s, the manifest of upload %s, %s, when it was read, so "+
			"a rewrite of it between that read and the listing of the version's objects after it can't be told "+
			"(#1978), and nothing was stored. S3 reports one for every read; an endpoint in front of it that drops "+
			"the ETag header, as a proxy or an S3-compatible store may, has to pass it on",
			read.Bucket, read.Key, p.uploadID, syncBuildsOn.name)
	}
	switch listed, ok := p.objects[read.Key]; {
	case ok && listed == "":
		if err := p.holdUnlisted(ctx, read, fmt.Sprintf("upload %s, %s", p.uploadID, syncBuildsOn.name)); err != nil {
			return err
		}
	default:
		p.objects[read.Key] = readETag(listed, read.ETag)
	}
	dropStoredSinceTheRead(p.objects, nil, manifest.ManifestReadOrder(p.prefix, p.uploadID), read.Key)
	return nil
}

// holdUnlisted is holdRead's hold of read when the snapshot's listing gave
// no ETag for its key (#2014 review L1), as an S3-compatible store's listing
// may while its reads give one. Held as the listing's "", against the
// read's ETag, every sync was refused as a rewrite. A HEAD after the
// listing reads the key's ETag instead, one request, made only on such a
// store. The read's ETag, quotes aside, is the object read: it stays held
// as listed, which the listing at the write compares with. Another is a
// rewrite since the read, and a key gone by the HEAD is gone since the
// listing: either is held as read, which the check at the write sees. A
// HEAD that gives no ETag either is a store that reports none, where a
// rewrite can't be told, so the sync is refused, as that, not as a rewrite.
// version names the version read, for those errors.
//
// #2026: the read's ETag is kept in unlisted too, so the check at the
// write sees a rewrite after the HEAD, which a listing that gives no ETag
// can't show. An incremental upload's check holds the manifest it read the
// same way, after its first listing of its version (holdIncrementalRead,
// #2026 review M) or a second one.
func (p *syncParent) holdUnlisted(ctx context.Context, read manifest.ManifestSource, version string) error {
	head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.bucket), Key: aws.String(read.Key)})
	switch {
	case manifest.IsNotFound(err):
		p.objects[read.Key] = read.ETag
	case err != nil:
		return fmt.Errorf("read the ETag of s3://%s/%s, the manifest of %s, which its listing gave none for: %w",
			p.bucket, read.Key, version, err)
	case aws.ToString(head.ETag) == "":
		// #2026 review M: "between its read and that listing" was a sync's
		// window; an incremental upload lists before it reads.
		return fmt.Errorf("the store reports no ETags: neither the listing of the objects of %s, nor a HEAD of "+
			"s3://%s/%s, its manifest, gave one, so a rewrite of the manifest since its read can't be detected "+
			"(#1978), and this run stored nothing. S3 reports one for every object; an endpoint in front of it "+
			"that drops ETags, as a proxy or an S3-compatible store may, has to pass them on",
			version, p.bucket, read.Key)
	case strings.Trim(aws.ToString(head.ETag), `"`) != strings.Trim(read.ETag, `"`):
		p.objects[read.Key] = read.ETag
	default:
		p.holdUnlistedRead(read)
	}
	return nil
}

// holdUnlistedRead keeps read's ETag in unlisted when the snapshot holds
// its key with the "" of a listing that gave none (#2026), for headUnlisted.
// A read that reported none either is left out: there is nothing to
// compare a HEAD with.
func (p *syncParent) holdUnlistedRead(read manifest.ManifestSource) {
	if listed, ok := p.objects[read.Key]; !ok || listed != "" || read.ETag == "" {
		return
	}
	if p.unlisted == nil {
		p.unlisted = make(map[string]string)
	}
	p.unlisted[read.Key] = read.ETag
}

// headUnlisted reads again by a HEAD each key of unlisted that now, the
// listing at the write, gives no ETag for either (#2026), as an S3-compatible
// store's listing may: one request a key, on such a store only. An ETag
// other than the one held, quotes aside, is a rewrite since the read, as a
// `dataset prune` compaction makes in place, and goes into now, so compare
// sees it; a key gone by the HEAD is left out of now, as gone. A HEAD that
// fails, or gives no ETag where one did before, can't show the manifest
// unchanged, so it is an error.
//
// #2075 (#2073 review, I5): so is each key a HEAD after the snapshot's
// listing gave an ETag of (heads, headManifests), as a write-only writer's
// cycle, which reads no manifest, holds its cached parent's
// (checkCachedParent). Both listings gave "", so a `dataset prune` that
// compacted the parent while the cycle stored its chunks wasn't seen.
func (p *syncParent) headUnlisted(ctx context.Context, now map[string]string) error {
	held := p.heldUnlisted()
	for _, k := range slices.Sorted(maps.Keys(held)) {
		if cur, ok := now[k]; !ok || cur != "" {
			continue
		}
		head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.bucket), Key: aws.String(k)})
		switch {
		case manifest.IsNotFound(err):
			delete(now, k)
		case err != nil:
			return fmt.Errorf("read the ETag of s3://%s/%s, its manifest, which its listing gave none for: %w",
				p.bucket, k, err)
		case aws.ToString(head.ETag) == "":
			return fmt.Errorf("a HEAD of s3://%s/%s, its manifest, which its listing gave no ETag for, gave none "+
				"either, so a rewrite of it since it was read can't be detected (#2026)", p.bucket, k)
		case strings.Trim(aws.ToString(head.ETag), `"`) != strings.Trim(held[k], `"`):
			now[k] = aws.ToString(head.ETag)
		}
	}
	return nil
}

// heldUnlisted returns the ETag held, by key, of each manifest object the
// snapshot holds with the "" of a listing that gave none: a read's
// (unlisted), or else a HEAD's after the listing (heads, #2075).
func (p *syncParent) heldUnlisted() map[string]string {
	held := maps.Clone(p.unlisted)
	for k, etag := range p.heads {
		if _, ok := held[k]; ok {
			continue
		}
		if held == nil {
			held = make(map[string]string)
		}
		held[k] = etag
	}
	return held
}

// sizeHeadless notes in now, the listing at the write, a rewrite of each
// final manifest the snapshot's listing gave no ETag for and a HEAD after it
// gave none of either (headless, #2075), as when the role may not HEAD its
// manifest objects, that sizes, the sizes listed at the write, show: one
// listed with "" at another size than the snapshot's is held in now as that
// size, which no listing gives as an ETag, so compare sees a rewrite. One of
// the same size can't be told from the one the snapshot listed.
func (p *syncParent) sizeHeadless(now map[string]string, sizes map[string]int64) {
	for k := range p.headless {
		was, sized := p.sizes[k]
		cur, ok := now[k]
		if !ok || cur != "" || !sized || sizes[k] == was {
			continue
		}
		now[k] = fmt.Sprintf("(no ETag; %d bytes, not %d)", sizes[k], was)
	}
}

// untimedListing reports whether at, the time a listing gives an object as
// last modified, tells nothing of it: none, the zero time, or one at or
// before the Unix epoch, which a store or a gateway that doesn't know the
// time lists for every object (#2101 re-review). Such a store lists a
// manifest written over another at the same time, so the two can't be told
// by it, and a snapshot that holds it records no time.
func untimedListing(at time.Time) bool {
	return !at.After(time.Unix(0, 0))
}

// modifiedHeadless notes in now, a listing at the resume or the write, a
// change to each final manifest of headless that modified, the times that
// listing gave, show (#2101 review): one listed with "" as last modified at
// another time than the snapshot's listing gave is held in now as that time,
// which no listing gives as an ETag, so compare sees a rewrite, of its size
// too. A later time is a manifest written over it. So is an earlier one
// (re-review): in a versioned bucket, deleting the current version makes the
// one before it current again, listed at its own time, so the manifest the
// upload judged is gone and an older one, which can be of its size, is back.
// Both times are a listing's, of one precision, and two listings of an
// unchanged object give the same one, so none is allowed for, as
// rewrittenSinceListing allows for a HEAD's. One a listing or the snapshot
// gives no time of (untimedListing) is left (untoldUnlisted), and so, on a
// store that lists times to the second, is a rewrite in the second the
// manifest listed was written in.
func (p *syncParent) modifiedHeadless(now map[string]string, modified map[string]time.Time) {
	for k := range p.headless {
		was, at := p.modified[k], modified[k]
		if cur, ok := now[k]; !ok || cur != "" || untimedListing(was) || untimedListing(at) || at.Equal(was) {
			continue
		}
		now[k] = fmt.Sprintf("(no ETag; listed as last modified at %s, not at the %s the snapshot holds)",
			at.UTC().Format(time.RFC3339Nano), was.UTC().Format(time.RFC3339Nano))
	}
}

// etagsListedSince leaves "" in now, a listing at the resume or the write,
// for each object the snapshot holds with the "" of a listing that gave no
// ETag and that now lists with one, as a store does once the proxy in front
// of it passes them on (#2101 review): the "" held can't be compared with
// it, and was taken for a rewrite. Each is judged as before: a final
// manifest the snapshot holds the ETag a read or a HEAD gave of
// (heldUnlisted) by that ETag, so another one, quotes aside, is left for
// compare to see as a rewrite; one it holds none of by its size and the
// time it is listed as last modified (sizeHeadless, modifiedHeadless); and
// any other object as a listing that gives no ETag lists it. Call it after
// headUnlisted, which HEADs a manifest held only when it is listed with "".
func (p *syncParent) etagsListedSince(now map[string]string) {
	held := p.heldUnlisted()
	for k, cur := range now {
		if was, ok := p.objects[k]; !ok || was != "" || cur == "" {
			continue
		}
		if etag, ok := held[k]; ok && strings.Trim(cur, `"`) != strings.Trim(etag, `"`) {
			continue
		}
		now[k] = ""
	}
}

// etagsDroppedSince judges each object the snapshot holds an ETag of that
// now, a listing at the resume or the write, gives none for, as a store's
// listing does once a proxy that drops them is put in front of it (#2111).
// compare took each for a rewrite, and refused the version as one a
// `dataset prune` compacted, though nothing was rewritten, and a resume so
// on every run. A final manifest is read again by a HEAD, one request a
// key, made only on such a store: the ETag held, quotes aside, is it
// unchanged, and another is a rewrite since the snapshot, which goes into
// now for compare to see. A key gone by the HEAD is left as listed, which
// compare sees as a change, as it did. A HEAD that fails, or that gives no
// ETag either, can't show it unchanged, so it is an error, which for the
// second says that the store stopped reporting them. Any other object is
// judged as a listing that gives no ETags lists it, unchanged, as
// etagsListedSince judges one listed the other way. Call it after
// headUnlisted, which HEADs only a manifest the snapshot holds with "". The
// snapshot holds a read's ETag of one its listing gave "" for when a HEAD
// after the read found it rewritten or gone (holdUnlisted); a HEAD now
// judges that one by the read's.
func (p *syncParent) etagsDroppedSince(ctx context.Context, now map[string]string) error {
	order := manifest.ManifestReadOrder(p.prefix, p.uploadID)
	for _, k := range slices.Sorted(maps.Keys(p.objects)) {
		was := p.objects[k]
		if cur, ok := now[k]; !ok || cur != "" || was == "" {
			continue
		}
		if !slices.Contains(order, k) {
			now[k] = was
			continue
		}
		head, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.bucket), Key: aws.String(k)})
		switch {
		case manifest.IsNotFound(err): // left as listed
		case err != nil:
			return fmt.Errorf("read the ETag of s3://%s/%s, its manifest, which its listing gave none for, though one "+
				"was given of it when the snapshot of it was taken: %w", p.bucket, k, err)
		case aws.ToString(head.ETag) == "":
			return fmt.Errorf("the store reports no ETags now: the listing of the objects of upload %s gave none, nor did "+
				"a HEAD of s3://%s/%s, its manifest, though one was given of it when the snapshot of it was taken, so a "+
				"rewrite of the manifest since can't be detected. S3 reports one for every object; an endpoint in front "+
				"of it that drops ETags, as a proxy or an S3-compatible store may, has to pass them on",
				p.uploadID, p.bucket, k)
		case strings.Trim(aws.ToString(head.ETag), `"`) == strings.Trim(was, `"`):
			now[k] = was
		default:
			now[k] = aws.ToString(head.ETag)
		}
	}
	return nil
}

// unshownUnchangedError is headUnlisted's failure, as verify returns it: the
// manifest was listed at the write, but a HEAD couldn't show it unchanged
// since it was read (#2026 review nit). A refusal says that, not that it
// can't be shown to be there, as for a listing that failed.
type unshownUnchangedError struct{ err error }

func (e *unshownUnchangedError) Error() string { return e.err.Error() }

func (e *unshownUnchangedError) Unwrap() error { return e.err }

// newest returns the latest time S3 listed an object of the snapshot as
// written, and zero when it wasn't listed with times (#1847 review round 2).
func (p *syncParent) newest() time.Time {
	var newest time.Time
	for _, at := range p.modified {
		if at.After(newest) {
			newest = at
		}
	}
	return newest
}

// balancedSince reports whether the snapshot holds a chunk named as
// `cargoship balance --execute` names the chunks it stores (balanceChunk)
// that named doesn't hold, and that S3 listed as written at since or after
// (#1847 review round 2). S3 lists times to the second, so a chunk written in
// since's second counts: a tie is taken for a balance since. A zero since
// counts every such chunk.
func (p *syncParent) balancedSince(named map[string]bool, since time.Time) bool {
	for k, at := range p.modified {
		if named[k] {
			continue
		}
		if _, _, ok := p.balanceChunk(k); ok && !at.Before(since) {
			return true
		}
	}
	return false
}

// balanceProof returns, of the chunks the snapshot holds named as `cargoship
// balance --execute` names the chunks it stores (balanceChunk), the first by
// key that named doesn't hold, that S3 listed as written at since or after,
// and that a final manifest of the snapshot's version, listed as written at
// the chunk's time or after, follows (#1976 review M1). A balance stores its
// manifest after its chunks, so a chunk of one that was interrupted, or that
// is still running, has none after it. It returns "" for none.
//
// #1976 review round 3: and that S3 lists after the newest backup a `dataset
// prune` keeps beside the version's manifest (isCompactionBackup), of any in
// the version's roots, when they hold one. A compaction stores that backup
// before it writes the manifest, and records its check on it after, so a
// chunk an interrupted balance left before a compaction has the compaction's
// manifest after it, not a balance's, and the backup after it too. A prune
// that finds a backup beside a version doesn't compact it (#1905). A chunk
// listed in the backup's second is taken for one before it: a needless full
// version, not a delete taken for a balance. A compaction whose check isn't
// recorded, as one that failed it, one whose record of it failed
// (markCompactionChecked only warns), or a prune stopped before it leaves,
// has its manifest write after its backup, so a chunk stored between the two
// is still taken for a balance's.
func (p *syncParent) balanceProof(named map[string]bool, since time.Time) string {
	var manifestAt, backupAt time.Time
	for k, at := range p.modified {
		switch {
		case isFinalManifestName(k[strings.LastIndex(k, "/")+1:]):
			if at.After(manifestAt) {
				manifestAt = at
			}
		case p.isCompactionBackup(k):
			if at.After(backupAt) {
				backupAt = at
			}
		}
	}
	proof := ""
	for k, at := range p.modified {
		if named[k] || at.Before(since) || manifestAt.Before(at) || (!backupAt.IsZero() && !at.After(backupAt)) {
			continue
		}
		if _, _, ok := p.balanceChunk(k); ok && (proof == "" || k < proof) {
			proof = k
		}
	}
	return proof
}

// holdsCompactionBackup reports whether the snapshot holds the backup a
// `dataset prune` keeps of a manifest it compacts (preCompactBackupSuffix),
// as it does once it removed the manifests of the versions before (#1976
// review M1).
func (p *syncParent) holdsCompactionBackup() bool {
	for k := range p.objects {
		if p.isCompactionBackup(k) {
			return true
		}
	}
	return false
}

// isCompactionBackup reports whether k is the backup a `dataset prune` keeps
// of a manifest it compacts: a final manifest's name and
// preCompactBackupSuffix, directly under one of the version's roots (#1976
// review round 3, N2). A direct upload stores a user's files under files/ in
// its root, by their own names.
func (p *syncParent) isCompactionBackup(k string) bool {
	for _, root := range uploadRoots(p.prefix, p.uploadID) {
		if rel, under := strings.CutPrefix(k, root); under {
			base, bak := strings.CutSuffix(rel, preCompactBackupSuffix)
			return bak && isFinalManifestName(base)
		}
	}
	return false
}

// finalManifestSizes returns the sizes S3 listed finalManifests with, by key,
// and nil when it holds none or wasn't listed with sizes (#2005 review F2).
func (p *syncParent) finalManifestSizes() map[string]int64 {
	if p.sizes == nil {
		return nil
	}
	var out map[string]int64
	for k := range p.finalManifests() {
		if out == nil {
			out = make(map[string]int64)
		}
		out[k] = p.sizes[k]
	}
	return out
}

// manifestMatch is how a final manifest listed compares with the one a
// record of its version lists at its key (#2070).
type manifestMatch int

const (
	// sameManifest is the one recorded: both have an ETag, and it is the
	// same, quotes aside.
	sameManifest manifestMatch = iota
	// otherManifest is another object: their ETags differ, or, where either
	// has none, their sizes do, or the record lists none at its key.
	otherManifest
	// untoldManifest can't be told from the one recorded: either has no
	// ETag, and their sizes are the same, or one isn't known. A store whose
	// listings give no ETags, as an S3-compatible store's or a proxy's in
	// front of S3 may, lists "" for each, and a record made from such a
	// listing holds "". Two "" are never the same object: a manifest put
	// over the one recorded, of another version's, is listed "" too.
	untoldManifest
)

// matchManifest compares a manifest listed with etag, and with size when
// sized, with the one a record lists with rec, and with recSize when
// recSized (#2070).
func matchManifest(etag string, size int64, sized bool, rec string, recSize int64, recSized bool) manifestMatch {
	etag, rec = strings.Trim(etag, `"`), strings.Trim(rec, `"`)
	switch {
	case etag != "" && rec != "":
		if etag == rec {
			return sameManifest
		}
		return otherManifest
	case sized && recSized && size != recSize:
		return otherManifest
	}
	return untoldManifest
}

// matchRecorded compares final manifest k of the snapshot with the one r, a
// record of its version, lists at k (matchManifest, #2070): by the ETag the
// listing gave, or a HEAD after it (manifestETag), and by size.
func (p *syncParent) matchRecorded(k string, r manifestcache.Rewrite) manifestMatch {
	rec, ok := r.Manifests[k]
	if !ok {
		return otherManifest
	}
	size, sized := p.sizes[k]
	recSize, recSized := r.ManifestSizes[k]
	return matchManifest(p.manifestETag(k), size, sized, rec, recSize, recSized)
}

// manifestETag returns the ETag of k, a final manifest the snapshot holds:
// the one S3 listed it with, or, when the listing gave none, the one a HEAD
// after it gave (headManifests, #2070), and "" when neither did.
func (p *syncParent) manifestETag(k string) string {
	if etag := p.objects[k]; etag != "" {
		return etag
	}
	return p.heads[k]
}

// headManifests reads, with a HEAD, the ETag of each final manifest the
// snapshot's listing gave none for (#2070), as a store's listing may that
// isn't S3's, or a proxy's in front of S3, while its HEADs give one: a
// record of the version holds it (finalManifests), and a later cycle's HEAD
// is compared with it. It makes no request on a store whose listings give
// ETags, and HEADs each key once. A HEAD S3 denies, as a role may that the
// write-only policy doesn't let read its manifest objects, of a key gone
// since the listing, or that gives no ETag either, leaves the key with
// none, and says why (headless): it is then told from the one recorded by
// size alone. Any other failure is returned.
//
// #2079 review L1: a HEAD that shows the manifest rewritten since the
// listing (rewrittenSinceListing) is refused, as the check at the write
// refuses one: the HEAD's ETag was taken for the manifest listed, so a
// rewrite between the two, as a `dataset prune` compaction makes, was held
// as the snapshot's, and the write's HEAD matched it.
func (p *syncParent) headManifests(ctx context.Context) error {
	if p.headed {
		return nil
	}
	for _, k := range manifest.ManifestReadOrder(p.prefix, p.uploadID) {
		if listed, ok := p.objects[k]; !ok || listed != "" {
			continue
		}
		head, why, err := headManifest(ctx, p.client, p.bucket, k, p.uploadID)
		switch {
		case err != nil:
			return err
		case why == "":
			if since := p.rewrittenSinceListing(k, head); since != "" {
				return &parentChangedError{uploadID: p.uploadID, what: "was rewritten", err: errors.New(since)}
			}
			if p.heads == nil {
				p.heads = make(map[string]string)
			}
			p.heads[k] = aws.ToString(head.ETag)
		default:
			if p.headless == nil {
				p.headless = make(map[string]string)
			}
			p.headless[k] = why
		}
	}
	p.headed = true
	return nil
}

// rewrittenSinceListing says how head, a HEAD of k, a final manifest the
// snapshot's listing gave no ETag for, shows it rewritten since the listing,
// and "" when it doesn't (#2079 review L1): another size than the one
// listed, or a time last modified more than a second after the one listed,
// so a store whose HEAD gives a time to the second, and its listing to the
// millisecond, or rounds one of them, isn't taken for a rewrite. The HEAD
// was made after the listing, so a rewrite between the two is written then,
// long after the manifest the listing found. A HEAD that gives neither shows
// nothing.
func (p *syncParent) rewrittenSinceListing(k string, head *s3.HeadObjectOutput) string {
	size, sized := p.sizes[k]
	return rewrittenSince(p.bucket, k, size, sized, p.modified[k], head)
}

// rewrittenSince is rewrittenSinceListing's rule for head, a HEAD of k, a
// final manifest in bucket a listing gave no ETag for, which listed it of
// size, when sized, and last modified at listed, when that isn't zero. The
// chain check's listing and an expiry's hold their HEADs to the same rule
// (expiredListing.headSinceListing, #2083 review L1).
func rewrittenSince(bucket, k string, size int64, sized bool, listed time.Time, head *s3.HeadObjectOutput) string {
	if sized && head.ContentLength != nil && *head.ContentLength != size {
		return fmt.Sprintf("a HEAD of s3://%s/%s, its manifest, which its listing gave no ETag for, found %d bytes, "+
			"not the %d listed", bucket, k, *head.ContentLength, size)
	}
	if !listed.IsZero() && head.LastModified != nil && head.LastModified.Sub(listed) > time.Second {
		return fmt.Sprintf("a HEAD of s3://%s/%s, its manifest, which its listing gave no ETag for, found it last "+
			"modified at %s, after the %s listed", bucket, k, head.LastModified.UTC().Format(time.RFC3339),
			listed.UTC().Format(time.RFC3339))
	}
	return ""
}

// headManifest reads, with a HEAD, key, a final manifest of upload id a
// listing gave no ETag for (#2070). When the HEAD gives none, why says why,
// for a warning: S3 denied the HEAD, the key was gone by it, or it gave no
// ETag either. Any other failure is returned.
func headManifest(ctx context.Context, client objectHeader, bucket, key, id string) (head *s3.HeadObjectOutput,
	why string, err error) {
	head, err = client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case isAccessDenied(err):
		return nil, fmt.Sprintf("a HEAD of it was denied (%v)", err), nil
	case manifest.IsNotFound(err):
		return nil, "it was gone by a HEAD after the listing", nil
	case err != nil:
		return nil, "", fmt.Errorf("read the ETag of s3://%s/%s, a manifest of upload %s, which its listing gave none "+
			"for: %w", bucket, key, id, err)
	case aws.ToString(head.ETag) == "":
		return nil, "a HEAD of it gave none either", nil
	}
	return head, "", nil
}

// unrecordedManifest returns the first final manifest the snapshot holds, in
// the order a read tries them, that isn't one r, a record of the version,
// lists, by key and ETag (manifestcache.Rewrite.Manifests), and "" when there
// is none (#1859). #2070: one that can't be told from the one recorded
// (untoldManifest) is returned too: a "" ETag is no ETag.
func (p *syncParent) unrecordedManifest(r manifestcache.Rewrite) string {
	for _, k := range manifest.ManifestReadOrder(p.prefix, p.uploadID) {
		if _, ok := p.objects[k]; ok && p.matchRecorded(k, r) != sameManifest {
			return k
		}
	}
	return ""
}

// compactionOf reports whether every final manifest the snapshot holds that
// isn't one r, a record of the version, lists is at a key r lists, beside the
// backup a `dataset prune` that compacts the version stores of the manifest
// it replaces (preCompactBackupSuffix), and that backup is the manifest r
// lists there: of its size (r.ManifestSizes), or of its ETag when r records
// no size (#2005 review F2). A compaction rewrites the manifest a balance
// stored, so its own isn't the one recorded, and it isn't one written over
// it. A manifest listed at the backup's size is a copy of the backup, as
// expiredListing.rewrittenByCompaction judges one, and no compaction (#2057):
// the backup put back with the backup kept has a new ETag under SSE-KMS or
// as a multipart write. A manifest written over the compaction's otherwise
// isn't told from it, as #1830 doesn't tell one written over a compaction
// from the entry's stamp. A snapshot with no final manifest r doesn't list
// reports false.
//
// #2070: a backup with no ETag, as a store's listing that gives none lists
// it, isn't of the ETag recorded, which may be "" too. A manifest that can't
// be told from the one recorded is judged as one that isn't it: of the size
// recorded, it is of the backup's, so no compaction.
func (p *syncParent) compactionOf(r manifestcache.Rewrite) bool {
	compacted := false
	for k := range p.finalManifests() {
		rec, ok := r.Manifests[k]
		if ok && p.matchRecorded(k, r) == sameManifest {
			continue
		}
		bak, backed := p.objects[k+preCompactBackupSuffix]
		if !ok || !backed {
			return false
		}
		listed, listedSized := p.sizes[k]
		if bakSize, bakSized := p.sizes[k+preCompactBackupSuffix]; listedSized && bakSized && listed == bakSize {
			return false
		}
		if size, sized := r.ManifestSizes[k]; sized {
			if p.sizes == nil || p.sizes[k+preCompactBackupSuffix] != size {
				return false
			}
		} else if bak := strings.Trim(bak, `"`); bak == "" || bak != strings.Trim(rec, `"`) {
			return false
		}
		compacted = true
	}
	return compacted
}

// finalManifests returns the final manifests the snapshot holds, at the keys
// a read of the version tries (manifest.ManifestReadOrder), with the ETag S3
// listed each with, and nil when it holds none (#1859). #2070: or, of one it
// listed with none, the ETag a HEAD after the listing gave (manifestETag),
// which a record of the version then holds.
func (p *syncParent) finalManifests() map[string]string {
	var out map[string]string
	for _, k := range manifest.ManifestReadOrder(p.prefix, p.uploadID) {
		if _, ok := p.objects[k]; ok {
			if out == nil {
				out = make(map[string]string)
			}
			out[k] = p.manifestETag(k)
		}
	}
	return out
}

// manifestReplacedSince reports whether a final manifest of the snapshot's
// version was written over the ones r, a record of it, lists, with no
// balance since (#1859). A final manifest the snapshot holds that isn't one
// r lists (r.Manifests), by key and ETag, was written since, and it is a
// balance's only when a chunk named as a balance names its chunks, that
// named doesn't hold, is listed as written at r's S3 time (r.Listed) or
// after (balancedSince, #1847's rule: a tie is taken for a balance since).
// For a record that lists no manifest, as a v0.52.0 build before #1859
// writes it, it judges none replaced: revalidateExpired checks such a
// version's manifest against the entry's stamp instead. #2070: a manifest
// that can't be told from the one recorded (untoldManifest) is taken for
// written over.
func (p *syncParent) manifestReplacedSince(r manifestcache.Rewrite, named map[string]bool) bool {
	if len(r.Manifests) == 0 || p.unrecordedManifest(r) == "" {
		return false
	}
	return !p.balancedSince(named, r.Listed)
}

// checkData returns a *parentDataLostError when m, the dataset as of the
// parent as the sync read it, names data objects under the parent's own
// uploads/<id>/ that the snapshot holds at none of the keys a read of m finds
// them at (#1638), and nil otherwise. A delete removes an upload's data
// objects before its manifest, so one interrupted between them leaves a
// manifest whose files are gone, and a sync that built on it recorded them
// as stored and never uploaded them again. The objects m names under its
// ancestors' roots aren't checked: a delete of one of those is refused while a
// version depends on it (#592, #1022).
func (p *syncParent) checkData(m *manifest.Manifest) error {
	own := p.owns
	at := manifest.NewObjectKeys(m, p.prefix)
	var named int
	var lost []string
	for _, k := range manifest.OwnObjectKeys(m, p.prefix) {
		if !own(k) {
			continue
		}
		named++
		if _, ok := p.objects[k]; ok {
			continue
		}
		// An alternate outside the parent's roots isn't in the listing, so
		// an object that may be there isn't counted lost.
		found, listed := false, true
		for _, alt := range at.Alternates(k) {
			_, ok := p.objects[alt]
			found = found || ok
			listed = listed && own(alt)
		}
		if !found && listed {
			lost = append(lost, k)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	sort.Strings(lost)
	return &parentDataLostError{bucket: p.bucket, prefix: p.prefix, uploadID: p.uploadID, lost: lost, named: named}
}

// checkChainData returns a *chainDataLostError when m, the dataset as of the
// parent as the sync read it, names data objects outside the parent's own
// roots that aren't stored at any of the keys a read of m finds them at
// (#2196), and nil when every one is. checkData judges the parent's own
// roots only, since a delete of a version others build on is refused (#592,
// #1022). But `cargoship delete --allow-dependents` deletes one anyway, and
// one interrupted between its data and its manifest leaves the manifest
// naming objects that are gone, as removing them outside CargoShip, by hand
// or by a lifecycle rule, does. A sync on such a chain reported no changes,
// and a sync with a change recorded those files as unchanged, so they were
// never uploaded again, and a restore of HEAD failed. The objects are found
// as an `upload --incremental` finds those of the files it skips on the word
// of the versions before its parent (chainSkipsStored, #1805): one listing
// of each upload root they are under. A dataset whose files are all the
// parent's own lists nothing. full is the way to a full version the refusal
// names.
func (p *syncParent) checkChainData(ctx context.Context, m *manifest.Manifest, full string) error {
	at := manifest.NewObjectKeys(m, p.prefix)
	var outside []manifest.FileEntry
	for _, f := range m.Files {
		if f.S3Key != "" && !p.owns(at.Key(f.S3Key)) {
			outside = append(outside, f)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	err := chainSkipsStored(ctx, p.client, p.bucket, p.prefix,
		&incrementalPlan{effective: m, fromChain: outside, prevUploadID: p.uploadID})
	var missing *chainObjectsMissingError
	switch {
	case errors.As(err, &missing):
		return &chainDataLostError{uploadID: p.uploadID, missing: missing, full: full}
	case err != nil:
		return fmt.Errorf("upload %s, the version this sync builds on, reads files from the versions before it, and %w",
			p.uploadID, err)
	}
	return nil
}

// chainDataLostError is a sync refusing to build on a version whose dataset
// reads files from data objects of other uploads that aren't stored (#2196),
// as it refuses one missing its own (parentDataLostError, #1638). full is the
// way to a full version it names, a clause.
type chainDataLostError struct {
	uploadID string
	missing  *chainObjectsMissingError
	full     string
}

// Error names the version, the first object that isn't stored, the files no
// stored copy of remains, the causes and the way on. A file is named once,
// though a split file has an entry for each part, and an object once, though
// a chunk holds many files.
func (e *chainDataLostError) Error() string {
	m := e.missing
	objects := make(map[string]bool, len(m.keys))
	for _, k := range m.keys {
		objects[k] = true
	}
	var files []string
	for _, f := range m.files {
		if !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return fmt.Sprintf("upload %s, the version this sync builds on, reads files from data objects that other uploads "+
		"stored, and %d of those objects are missing (s3://%s/%s among them), so %d file(s) of the dataset don't "+
		"restore: %s. A `cargoship delete --allow-dependents` interrupted before it removed a version's manifest "+
		"leaves it so, as does removing a version's objects outside CargoShip, by hand or by a lifecycle rule. A "+
		"version built on it would record those files as stored, so nothing was recorded. %s",
		e.uploadID, len(objects), m.bucket, m.keys[0], len(files), namedLostPaths(files), sentence(e.full))
}

// owns reports whether k is under one of the parent's own roots
// (uploadRoots): its uploads/<id>/, or that key's pre-#1012 twin.
func (p *syncParent) owns(k string) bool {
	for _, r := range uploadRoots(p.prefix, p.uploadID) {
		if strings.HasPrefix(k, r) {
			return true
		}
	}
	return false
}

// dataObjects returns, sorted, the data objects the snapshot holds under the
// parent's roots: every object listed but its manifests.
func (p *syncParent) dataObjects() []string {
	var keys []string
	for k := range p.objects {
		if !isManifestObjectKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// unnamedData returns, sorted, the data objects the snapshot holds under the
// parent's own uploads/<id>/ that m names at none of the keys a read of m
// finds them at (#1751). A version's writer names every data object it
// stores, and a delete only removes objects, so one that m, the writer's own
// record of the version, doesn't name was stored since, under a manifest
// written after m: `cargoship balance --execute` packs the files it moves
// into new chunks, stores a manifest naming them, and then deletes the chunks
// it vacated. Manifest objects aren't data.
func (p *syncParent) unnamedData(m *manifest.Manifest) []string {
	named := namedObjects(m, p.prefix)
	var unnamed []string
	for k := range p.objects {
		if !named[k] && !isManifestObjectKey(k) {
			unnamed = append(unnamed, k)
		}
	}
	sort.Strings(unnamed)
	return unnamed
}

// namedObjects returns the data objects m, a manifest of a version under
// prefix, names, at each of the keys a read of m finds them at.
func namedObjects(m *manifest.Manifest, prefix string) map[string]bool {
	at := manifest.NewObjectKeys(m, prefix)
	named := make(map[string]bool)
	for _, k := range manifest.OwnObjectKeys(m, prefix) {
		named[k] = true
		for _, alt := range at.Alternates(k) {
			named[alt] = true
		}
	}
	return named
}

// lostCachedParent is what a write-only writer's cycle finds about parent
// when lost, checkData's error, says data objects cached, the writer's own
// record of the version, names are gone (checkCachedParent).
//
// #1751: when a balance's chunks are stored in their place, the version was
// rewritten since it was cached, as `cargoship balance --execute` rewrites
// one. The writer can't read the stored manifest to check its data, so the
// cycle builds on the version as stored, as a restore reads it, and says so.
// It used to upload every file again, warning that a delete had left the
// version without its data. Only what a balance leaves counts (balanced): a
// direct upload's lost file, or lost data beside a stray .DS_Store, a folder
// marker, another tool's leftover or a chunk numbered as no balance numbers
// it, is lost data (#1758 review). Otherwise the version is gone as far as
// the dataset goes (#1638).
//
// An interrupted delete, or a removal outside CargoShip, can leave that
// shape too, when it leaves a balance chunk: the cycle can't tell a loss
// between the balance and itself from the balance (#1758 round 4). What it
// built on is recorded (checkRewrites), so a later loss is seen.
func lostCachedParent(parent *syncParent, cached *manifest.Manifest, lost *parentDataLostError) cachedParentCheck {
	if unnamed := parent.unnamedData(cached); parent.balanced(cached, lost.lost, unnamed, nil) {
		return cachedParentCheck{parent: parent, warning: lost.rewrittenWarning(unnamed, cacheBuildsOn), rewritten: true}
	}
	return cachedParentCheck{gone: true, warning: lost.cacheWarning(), cause: lost.cacheCause()}
}

// balanced reports whether lost, the data objects m names that are gone
// (checkData), and unnamed, the data objects stored under the parent's roots
// that m doesn't name (unnamedData), are what `cargoship balance --execute`
// leaves of the version m records (#1751, #1758 review). A balance vacates
// only chunks, and stores only chunks under its own names in their place, so
// every lost key must be one of m's chunks, and every unnamed one a balance
// chunk, and there must be at least one.
//
// A balance chunk is also numbered as a balance numbers it (#1758 round 4):
// pipeline's executeRebalancing gives each new chunk an ID above every chunk
// of the version, and puts it in one of the version's shards. So its M must
// be above the ID of every chunk m names under the parent's roots, and its N
// one of m's shards, or the shard of one of those chunks.
//
// #1843 review round 3: own, when it isn't nil, says which of the other
// unnamed objects the version itself stored (supersededChunk). They are no
// evidence either way: when m is the dataset as of a later version, as an
// expired entry is, it names only the chunks a file it keeps is in, so a
// version's own chunks whose files a later version replaced are unnamed,
// balance or not. Such a chunk numbers and shards the balance chunks as one
// m names does. There must still be a balance chunk. One is evidence even
// when a record lists it: m keeps naming the chunks a balance vacated, so
// each later expiry judges the version again, and the balance's chunks are
// still what stands in for them.
func (p *syncParent) balanced(m *manifest.Manifest, lost, unnamed []string, own func(string) bool) bool {
	at := manifest.NewObjectKeys(m, p.prefix)
	chunks := make(map[string]bool, len(m.Chunks))
	shards := make(map[int]bool, len(m.Shards))
	for _, s := range m.Shards {
		shards[s.ID] = true
	}
	maxID := -1
	for i := range m.Chunks {
		c := &m.Chunks[i]
		if c.S3Key == "" {
			continue
		}
		k := at.Key(c.S3Key)
		chunks[k] = true
		if p.owns(k) {
			maxID = max(maxID, c.ID)
			shards[c.ShardID] = true
		}
	}
	for _, k := range lost {
		if !chunks[k] {
			return false
		}
	}
	var stored []string
	for _, k := range unnamed {
		switch {
		case p.isBalanceChunk(k):
			stored = append(stored, k)
		case own != nil && own(k):
			if shard, id, ok := p.plainChunk(k); ok {
				maxID = max(maxID, id)
				shards[shard] = true
			}
		default:
			return false
		}
	}
	if len(stored) == 0 {
		return false
	}
	for _, k := range stored {
		shard, id, _ := p.balanceChunk(k)
		if !shards[shard] || id <= maxID {
			return false
		}
	}
	return true
}

// supersededChunk returns what balanced takes for an object the version
// itself stored (#1843 review round 3). recorded, the objects checkRewrites
// recorded under the version's roots when it last found the version
// rewritten, says so when there is a record: the version's own chunks were
// all stored before it, and a balance stores none but its own since, so any
// other object stored since is suspect. With none, an object named as the
// pipeline names the chunks of a version's own upload is (plainChunk).
func (p *syncParent) supersededChunk(recorded []string) func(string) bool {
	if len(recorded) > 0 {
		set := make(map[string]bool, len(recorded))
		for _, k := range recorded {
			set[k] = true
		}
		return func(k string) bool { return set[k] }
	}
	return func(k string) bool {
		_, _, ok := p.plainChunk(k)
		return ok
	}
}

// balanceChunk returns the shard N and the chunk ID M of k, a key under the
// parent's roots, when it is named as `cargoship balance --execute` names
// the chunks it stores: pipeline's executeRebalancing writes
// uploads/<id>/shard-N/chunk-rebalance-M.tar.zst, or .tar uncompressed.
func (p *syncParent) balanceChunk(k string) (shard, id int, ok bool) {
	return p.chunkNamed(k, parseBalanceChunkName)
}

// isBalanceChunk reports whether k is named as balanceChunk finds.
func (p *syncParent) isBalanceChunk(k string) bool {
	_, _, ok := p.balanceChunk(k)
	return ok
}

// plainChunk returns the shard N and the chunk ID M of k, a key under the
// parent's roots, when it is named as the pipeline's archiver names the
// chunks of an upload: uploads/<id>/shard-N/chunk-M.tar.zst, or .tar
// uncompressed (#1843 review round 3).
func (p *syncParent) plainChunk(k string) (shard, id int, ok bool) {
	return p.chunkNamed(k, parsePlainChunkName)
}

// chunkNamed returns what parse finds of k relative to the parent's root it
// is under.
func (p *syncParent) chunkNamed(k string, parse func(rel string) (shard, id int, ok bool)) (shard, id int, ok bool) {
	for _, root := range uploadRoots(p.prefix, p.uploadID) {
		if rel, under := strings.CutPrefix(k, root); under {
			return parse(rel)
		}
	}
	return 0, 0, false
}

// parseBalanceChunkName returns N and M when rel, a key relative to a
// version's root, is shard-N/chunk-rebalance-M.tar.zst or
// shard-N/chunk-rebalance-M.tar.
func parseBalanceChunkName(rel string) (shard, id int, ok bool) {
	return parseChunkName(rel, "chunk-rebalance-")
}

// parsePlainChunkName returns N and M when rel, a key relative to a
// version's root, is shard-N/chunk-M.tar.zst or shard-N/chunk-M.tar.
func parsePlainChunkName(rel string) (shard, id int, ok bool) {
	return parseChunkName(rel, "chunk-")
}

// parseChunkName returns N and M when rel is shard-N/<name>M.tar.zst or
// shard-N/<name>M.tar, N and M decimal.
func parseChunkName(rel, name string) (shard, id int, ok bool) {
	dir, base, found := strings.Cut(rel, "/")
	if !found {
		return 0, 0, false
	}
	n, found := strings.CutPrefix(dir, "shard-")
	if !found {
		return 0, 0, false
	}
	if shard, ok = decimal(n); !ok {
		return 0, 0, false
	}
	if base, found = strings.CutPrefix(base, name); !found {
		return 0, 0, false
	}
	for _, ext := range []string{".tar.zst", ".tar"} {
		if m, cut := strings.CutSuffix(base, ext); cut {
			if id, ok = decimal(m); ok {
				return shard, id, true
			}
		}
	}
	return 0, 0, false
}

// decimal returns s as a number when it is one or more ASCII digits that fit
// an int.
func decimal(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// parentDataLostError is a sync refusing to build on a version whose
// manifest is stored but whose own data objects aren't all (#1638).
type parentDataLostError struct {
	bucket, prefix, uploadID string
	lost                     []string // sorted
	named                    int      // the data objects its manifest names under its own root
	// fleetWay is set for an agent cycle's refusal (fleetDataLost): the
	// fleetForceSync that uploads a full version as the watch path is
	// configured. "" for a plain sync, whose own --force does.
	fleetWay string
}

func (e *parentDataLostError) Error() string {
	again := " and sync again, which builds on the version before it"
	full := "run `cargoship sync --force` to upload every file as a full version of the dataset"
	if e.fleetWay != "" {
		// #1828 review: a bare `cargoship sync --force` scans with no
		// excludes, so its full version backed up what the watch path's
		// exclude_patterns keep out, without its encryption (#1784).
		again, full = "; the next cycle builds on the version before it", e.fleetWay
	}
	return fmt.Sprintf("upload %s, the version this sync builds on, %s. %s A version built on it would record its "+
		"files as stored, and they wouldn't restore, so nothing was recorded. %s%s. Or %s",
		e.uploadID, e.what(), lostDataCauses, sentence(e.ifInterrupted()), again, full)
}

// cacheWarning is the heartbeat warning of a cycle that builds a full
// version instead, as a write-only writer does (checkCachedParent).
func (e *parentDataLostError) cacheWarning() string {
	return fmt.Sprintf("%s, so this cycle uploads every file again as a full version of the dataset instead of "+
		"chaining to it. %s %s", e.cacheCause(), lostDataCauses, sentence(e.ifInterrupted()))
}

// cacheCause is what cacheWarning says of the version before what the cycle
// does, for cachedParentCheck.cause (#1929 review).
func (e *parentDataLostError) cacheCause() string {
	return fmt.Sprintf("upload %s, the version this source's manifest cache builds on, %s, and what is stored there "+
		"isn't what `cargoship balance --execute` leaves", e.uploadID, e.what())
}

// rewrittenWarning is the heartbeat warning of a cycle that builds on a
// version rewritten since its writer cached it (#1751), named by its role:
// cacheBuildsOn or datasetReadsFrom. unnamed, sorted and not empty, are the
// data objects stored under the version's own root that the cache doesn't
// name (syncParent.unnamedData).
func (e *parentDataLostError) rewrittenWarning(unnamed []string, role string) string {
	return fmt.Sprintf("upload %s, %s, was rewritten since this writer cached it, as `cargoship balance --execute` "+
		"rewrites one: %d of the %d data objects the cache names "+
		"under its uploads/%s/ are gone (%s among them), and %d it doesn't name are stored there (%s among them). "+
		"This writer can't read the stored manifest, so it can't check the version's data; it builds on the version "+
		"as stored, which is what a restore reads", e.uploadID, role, len(e.lost), e.named, e.uploadID, e.lost[0],
		len(unnamed), unnamed[0])
}

// The roles rewrittenWarning names a rewritten version by: the version the
// cycle builds on (lostCachedParent), and one the dataset it builds on reads
// files from, found when the writer re-validated its expired entry (#1757
// round 2, checkRewrites).
const (
	cacheBuildsOn    = "the version this source's manifest cache builds on"
	datasetReadsFrom = "a version the dataset this source's manifest cache builds on reads files from"
)

// what says what is missing.
func (e *parentDataLostError) what() string {
	return fmt.Sprintf("is missing %d of the %d data objects its manifest names under its own uploads/%s/ (%s "+
		"among them)", len(e.lost), e.named, e.uploadID, e.lost[0])
}

// lostDataCauses says why a version's manifest may name data objects that
// are gone. A balance doesn't leave one so: it stores the manifest that no
// longer names the chunks it vacated before it deletes them (#903). Every
// refusal and warning about such a version, sync's, the manifest cache's, an
// incremental upload's and a resume's, says it, and then ifInterrupted
// (#1751 review, #1796).
const lostDataCauses = "A `cargoship delete` interrupted before it removed the manifest leaves a version so, as " +
	"does removing its objects outside CargoShip."

// ifInterrupted is what every refusal and warning about the version says to
// run for the cause of lostDataCauses CargoShip can finish: a delete of the
// version, only if one was interrupted (#1761 review round 3), since the
// objects that aren't stored don't show which cause it was. The version is
// named by its ID, as a resume's refusal, which names two uploads, needs.
// It is a clause; sentence starts a sentence with it.
func (e *parentDataLostError) ifInterrupted() string {
	return fmt.Sprintf("if a delete of upload %s was interrupted, finish it with `cargoship delete %s`", e.uploadID,
		shellArg(e.url()))
}

// sentence is s with its first letter upper-cased, to start a sentence. s is
// ASCII.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// url is the upload's own S3 URL, as `cargoship delete` takes it.
func (e *parentDataLostError) url() string {
	return "s3://" + e.bucket + "/" + manifest.UploadsPrefix(e.prefix) + e.uploadID
}

// uploadRootObjects returns every object under upload uploadID's own
// uploads/<id>/, current and pre-#1012 forms (uploadRoots), with its ETag.
func uploadRootObjects(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string) (map[string]string, error) {
	objects, _, err := uploadRootListing(ctx, client, bucket, prefix, uploadID)
	return objects, err
}

// uploadRootListing is uploadRootObjects, with when S3 listed each object as
// written (#1847 review round 2).
func uploadRootListing(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string) (
	objects map[string]string, modified map[string]time.Time, err error) {
	objects, modified, _, err = uploadRootListingSized(ctx, client, bucket, prefix, uploadID)
	return objects, modified, err
}

// uploadRootListingSized is uploadRootListing, with the size S3 listed each
// object with (#2005 review F2).
func uploadRootListingSized(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string) (
	objects map[string]string, modified map[string]time.Time, sizes map[string]int64, err error) {
	objects, modified, sizes = make(map[string]string), make(map[string]time.Time), make(map[string]int64)
	for _, root := range uploadRoots(prefix, uploadID) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				k := aws.ToString(o.Key)
				objects[k] = aws.ToString(o.ETag)
				modified[k] = aws.ToTime(o.LastModified)
				sizes[k] = aws.ToInt64(o.Size)
			}
		}
	}
	return objects, modified, sizes, nil
}

// hasFinalManifest reports whether objects, listed under one upload, hold a
// final manifest.
func hasFinalManifest(objects map[string]string) bool {
	for k := range objects {
		if isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
			return true
		}
	}
	return false
}

// verify returns nil when every object the snapshot recorded is still stored,
// unchanged, and a *parentChangedError otherwise. A listing that fails is a
// refusal too: the parent can't be shown to be there. On a store whose
// listing gives no ETag for a manifest read, a HEAD reads it again
// (headUnlisted, #2026), and one that fails can't show it unchanged either.
// #2075: so does one a HEAD after the snapshot's listing read, and one with
// no ETag at all is compared by size (sizeHeadless). #2101 review: and by
// the time it is listed as last modified (modifiedHeadless), and a store that
// lists ETags since the snapshot's listing gave none isn't taken for a
// rewrite (etagsListedSince). #2111: nor one that lists none since it gave
// them (etagsDroppedSince), and a manifest a rewrite of at its size can't be
// told of is warned of (tell), as a resume warns of it.
func (p *syncParent) verify(ctx context.Context) error {
	now, modified, sizes, err := uploadRootListingSized(ctx, p.client, p.bucket, p.prefix, p.uploadID)
	if err != nil {
		return &parentChangedError{uploadID: p.uploadID, what: "couldn't be checked", err: err}
	}
	err = p.headUnlisted(ctx, now) // #2026
	if err == nil {
		err = p.etagsDroppedSince(ctx, now)
	}
	if err != nil {
		return &parentChangedError{uploadID: p.uploadID, what: "couldn't be checked", err: &unshownUnchangedError{err}}
	}
	p.etagsListedSince(now)
	untold := p.untoldUnlisted(now, sizes, modified)
	p.sizeHeadless(now, sizes)
	p.modifiedHeadless(now, modified)
	if changed := p.compare(now); changed != nil {
		return changed
	}
	p.tell(untold, modified)
	return nil
}

// compare returns nil when now, the parent's objects as listed again, holds
// every object the snapshot recorded, unchanged, and what changed otherwise.
//
// #1967: and no final manifest at a key a read tries before every one the
// snapshot holds (manifest.ManifestReadOrder), as one a rewrite stored at the
// current key beside the legacy one judged, when its RemoveLegacyManifests
// failed, or under an encrypted name beside the plaintext one judged. Only
// the snapshot's keys were compared, so the write went ahead though a reader
// resolves the version by that one now. It is a rewrite. The order is a
// restore's, the encrypted form first: a plaintext manifest stored beside an
// encrypted one judged isn't seen, though a read of the plaintext form first
// (readVersion) would take it. The guard refuses a plaintext manifest beside
// KMS-encrypted data, which bounds that (#1971 review).
//
// #1971 review: a final manifest gone from a key a read tries after the one
// stored since, as a balance or a prune of a version at its legacy key
// leaves it, is the rewrite, not a loss of data.
//
// #1848 item 3: a `cargoship balance --execute` of the parent stores new
// chunks under its root, rewrites its manifest, and deletes the chunks it
// vacated, which read as a delete. A balance chunk the snapshot doesn't hold
// says it was a balance: a delete stores nothing.
func (p *syncParent) compare(now map[string]string) *parentChangedError {
	if !hasFinalManifest(now) {
		return &parentChangedError{uploadID: p.uploadID, what: "was deleted"}
	}
	order := manifest.ManifestReadOrder(p.prefix, p.uploadID)
	var gone, goneManifests, rewritten int
	for k, etag := range p.objects {
		switch cur, ok := now[k]; {
		case !ok:
			gone++
			if slices.Contains(order, k) {
				goneManifests++
			}
		case cur != etag:
			rewritten++
		}
	}
	superseded := false
	for _, k := range order {
		if _, ok := p.objects[k]; ok {
			break
		}
		if _, ok := now[k]; ok {
			rewritten++
			superseded = true
		}
	}
	balanced := false
	for k := range now {
		if _, held := p.objects[k]; !held && p.isBalanceChunk(k) {
			balanced = true
			break
		}
	}
	// #1976 review L3: a delete removes the data objects and then the
	// manifest, and never rewrites it. Round 3: a manifest stored since at a
	// key a read tries first (superseded) is a rewrite of it too, and the
	// manifests a rewrite removed are its own, not data it lost or moved:
	// this is #1971's rule for a superseded manifest with no data gone.
	manifestRewritten := superseded
	for k, etag := range p.objects {
		if cur, ok := now[k]; ok && cur != etag && isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
			manifestRewritten = true
		}
	}
	lost := gone
	if manifestRewritten {
		lost = gone - goneManifests
	}
	const balance = "was rewritten by a `cargoship balance --execute`, which "
	switch {
	case lost > 0 && balanced:
		return &parentChangedError{uploadID: p.uploadID,
			what: fmt.Sprintf(balance+"moved the files of %d of its %d objects into new chunks", lost, len(p.objects))}
	case lost > 0 && manifestRewritten:
		return &parentChangedError{uploadID: p.uploadID,
			what: fmt.Sprintf("was rewritten (its manifest replaced, as a `cargoship balance --execute` or a dataset "+
				"prune replaces it), and %d of its %d objects %s gone", lost, len(p.objects), isAre(lost))}
	case lost > 0:
		return &parentChangedError{uploadID: p.uploadID,
			what: fmt.Sprintf("lost %d of its %d objects (a delete removes them before the manifest)", lost, len(p.objects))}
	case rewritten > 0 && balanced:
		return &parentChangedError{uploadID: p.uploadID, what: balance + "stored new chunks under it"}
	case rewritten > 0:
		return &parentChangedError{uploadID: p.uploadID, what: "was rewritten (as a dataset prune compacts a version)"}
	}
	return nil
}

// guard returns c with verify run before each write of a final manifest under
// the prefix, other than the parent's own: the new version's. A parent that
// changed fails that write, so the version is never recorded. The pipeline
// and the deletion-only path write the manifest themselves; this puts the
// check at the write, after every data object is stored. A nil p returns c.
func (p *syncParent) guard(c *s3.Client) *s3.Client {
	if p == nil || c == nil {
		return c
	}
	check := middleware.InitializeMiddlewareFunc("CargoShipSyncParentCheck", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if put, ok := in.Parameters.(*s3.PutObjectInput); ok && p.isNewVersionManifest(aws.ToString(put.Key)) {
			if err := p.verify(ctx); err != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, err
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(check, middleware.After)
		})
	})
}

// isNewVersionManifest reports whether key is a final manifest of an upload
// under the parent's prefix other than the parent.
func (p *syncParent) isNewVersionManifest(key string) bool {
	for _, lp := range manifest.UploadsPrefixes(p.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok {
			return id != p.uploadID && isFinalManifestName(name)
		}
	}
	return false
}

// parentChangedError is a sync refusing to record its version because the
// version it builds on changed while it ran (#1506).
type parentChangedError struct {
	uploadID string
	what     string
	err      error
}

func (e *parentChangedError) Error() string {
	msg := fmt.Sprintf("the previous version this sync builds on (upload %s) %s while the sync ran", e.uploadID, e.what)
	if e.err != nil {
		msg += ": " + e.err.Error()
	}
	return msg + "; the new version would chain to it and might not restore, so it was not recorded. " +
		"Run sync again: it builds on the dataset as it is now"
}

func (e *parentChangedError) Unwrap() error { return e.err }

// refusedChange returns the *parentChangedError among errs, the parent
// check's refusal of the version (#1506), or nil when there is none.
func refusedChange(errs []error) *parentChangedError {
	var changed *parentChangedError
	for _, err := range errs {
		if errors.As(err, &changed) {
			return changed
		}
	}
	return nil
}

// refusedVersion returns the sync's failure when its parent check refused
// the version (one of errs is a *parentChangedError), after deleting what the
// sync stored under its own uploads/<uploadID>/: no manifest names those
// objects, so nothing else can need them. It returns nil for any other failure.
//
// #2039: what a delete that fails leaves stays billed, and nothing else
// counts it, so it is listed again and given to record, which records it in
// the budget ledger and reports whether it did (heldRecorder). record is nil
// when no budget records it.
//
// #2880 review, round 4: hold, the sync's budget hold (nil for none), is
// marked refused (BudgetHold.Refused), so a reservation it leaves, as when
// the delete fails and what is left can't be listed or recorded, names delete
// and release as the ways on, not a resume.
func refusedVersion(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string, errs []error,
	record func([]rootObject) bool, hold *cost.BudgetHold) error {
	changed := refusedChange(errs)
	if changed == nil {
		return nil
	}
	hold.Refused(cost.UploadLocation(bucket, prefix))
	if uploadID == "" {
		return fmt.Errorf("sync failed: %w", changed)
	}
	if err := deleteUploadRoot(ctx, client, bucket, prefix, uploadID); err != nil {
		said, _ := leftCounted(ctx, client, bucket, prefix, uploadID, record)
		// #3155 review, round 3: with the way on the reservation names.
		return fmt.Errorf("sync failed: %w. The objects this sync stored are left under s3://%s/%s%s/%s, and nothing names "+
			"them: %v. With a role that may list and delete them, %s", changed, bucket, manifest.UploadsPrefix(prefix),
			uploadID, said, err, refusedDeleteWay(bucket, prefix, uploadID))
	}
	nothingLeft(record) // #2880 review
	return fmt.Errorf("sync failed: %w. The objects this sync stored were deleted%s", changed,
		unansweredLeft(hold, bucket, prefix, uploadID))
}

// printSyncUpload says what a sync uploads: the changed files, changed of
// them, skipping the unchanged ones, or, with none to upload by name, the
// whole source, as its first sync does.
func printSyncUpload(changed, unchanged int) {
	if changed > 0 {
		termsafe.Printf("📤 Uploading %d changed files (skipping %d unchanged)\n\n", changed, unchanged)
		return
	}
	termsafe.Println("📤 Performing full upload (first sync)")
}

// unansweredLeft is what a refused run's failure adds once its delete
// removed what a listing found (#2880 review, round 8): when the run sent a
// write S3 never answered as stored (BudgetHold.Unanswered), S3 may store
// it after that, so the run's budget reservation stays; "" otherwise.
// #3155 review, round 3: with the way on that reservation names, the dry
// run of the delete of upload uploadID, stored under s3://bucket/prefix.
func unansweredLeft(hold *cost.BudgetHold, bucket, prefix, uploadID string) string {
	if !hold.Unanswered() {
		return ""
	}
	return ", but S3 never answered a write it sent, which it may store after the delete, so its budget reservation " +
		"stays. If it stores it, " + refusedDeleteWay(bucket, prefix, uploadID)
}

// nothingLeft tells record, a refused version's (heldRecorder), that none
// of what its upload stored is left, so its budget reservation can go
// (#2880 review): the delete removed it all, or a listing found nothing. A
// nil record does nothing.
func nothingLeft(record func([]rootObject) bool) {
	if record != nil {
		record(nil)
	}
}

// leftCounted is what a sync's failure says of what upload uploadID left
// once its delete failed (refusedVersion), which record records: their count
// and bytes once the budget counts them, and whether it does. #2050 review
// round 1: a record that failed said they were counted, and a listing that
// failed said nothing of the budget; either says the budget doesn't count
// them now. "" when no budget records them (record nil), or nothing is left.
func leftCounted(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string,
	record func([]rootObject) bool) (said string, counted bool) {
	if record == nil {
		return "", false
	}
	left, err := uploadRootHeld(ctx, client, bucket, prefix, uploadID)
	switch {
	case err != nil:
		return fmt.Sprintf(" (they couldn't be listed again, so the budget doesn't count them: %v)", err), false
	case len(left) == 0:
		nothingLeft(record) // #2880 review
		return "", false
	case !record(left):
		return fmt.Sprintf(" (%d, %s, which the budget doesn't count, as the warning above says)", len(left),
			humanize.IBytes(uint64(heldBytes(left)))), false
	}
	return fmt.Sprintf(" (%d, %s, which the budget counts)", len(left), humanize.IBytes(uint64(heldBytes(left)))), true
}

// heldRecorder is the record a refused version's failure gives the objects
// it leaves under its own uploads/<id>/ (#2039): it records them as c, with
// heldUsage's usage, and reports whether it did (recordCompletedCost, which
// warns on warn of a record that failed). It is nil when no budget records
// them: c names no project, and no budget store exists. Given none, as
// nothing is left (nothingLeft), it records nothing and marks c's hold
// cleared, so the run's reservation goes (#2880 review). #2880 review,
// round 8: neither a record of what is left nor nothing left releases it
// when the run sent a write S3 never answered as stored, which S3 may
// store after the listing (BudgetHold.SentUnanswered).
func heldRecorder(ctx context.Context, warn io.Writer, mgr *cost.Manager, c completedCost) func([]rootObject) bool {
	if c.projectID == "" && !budgetStoreExists() {
		return nil
	}
	return func(left []rootObject) bool {
		if len(left) == 0 {
			// #2880 review: nothing is left for a record to count, so the
			// run's reservation goes (nothingLeft).
			c.hold.Cleared()
			return true
		}
		c.usage = heldUsage(left, c.storageClass, c.location)
		c.listed = true
		return recordCompletedCost(ctx, warn, mgr, c) == costRecorded
	}
}

// rootObject is an object under an upload's own uploads/<id>/: its key, its
// bytes, and the storage class S3 lists it in.
type rootObject struct {
	key   string
	bytes int64
	class string
}

// uploadRootHeld lists the objects under upload uploadID's own roots,
// current and pre-#1012 (uploadRoots), sorted by key. #2050 review round 1:
// each once, as uploadRootListing lists them. A store that folds "//" lists
// the same objects under both roots, and each was counted, named and
// recorded twice.
func uploadRootHeld(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string) ([]rootObject, error) {
	var held []rootObject
	seen := map[string]bool{}
	for _, root := range uploadRoots(prefix, uploadID) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				k := aws.ToString(o.Key)
				if seen[k] {
					continue
				}
				seen[k] = true
				held = append(held, rootObject{key: k, bytes: aws.ToInt64(o.Size), class: string(o.StorageClass)})
			}
		}
	}
	sort.Slice(held, func(i, j int) bool { return held[i].key < held[j].key })
	return held, nil
}

// heldBytes is the bytes objects hold.
func heldBytes(objects []rootObject) int64 {
	var n int64
	for _, o := range objects {
		n += o.bytes
	}
	return n
}

// heldUsage is what the budget ledger records of objects, which no manifest
// names, stored under location: their bytes and count in each class S3 lists
// them in, storageClass for one it lists in none (#2039). Their bytes are
// what S3 stores, so they are the stored bytes too (#1702). #2198: with those
// under 128 KB, which the listing sizes each of.
func heldUsage(objects []rootObject, storageClass, location string) []cost.ClassUsage {
	byClass := map[cargoconfig.StorageClass]*cost.ClassUsage{}
	var classes []cargoconfig.StorageClass
	for _, o := range objects {
		class := cargoconfig.StorageClass(o.class)
		if class == "" {
			class = cargoconfig.StorageClass(storageClass)
		}
		if class == "" {
			class = cargoconfig.StorageClassStandard
		}
		u := byClass[class]
		if u == nil {
			u = &cost.ClassUsage{StorageClass: class, Location: location}
			byClass[class] = u
			classes = append(classes, class)
		}
		u.SizeBytes += o.bytes
		u.StoredBytes += o.bytes
		u.Objects++
		// #2198: the listing gives each object's size.
		if u.Small == nil {
			u.Small = &pricingfallback.SmallObjects{}
		}
		u.Small.Add(o.bytes)
	}
	slices.Sort(classes)
	usage := make([]cost.ClassUsage, 0, len(classes))
	for _, c := range classes {
		usage = append(usage, *byClass[c])
	}
	return usage
}

// deleteUploadRoot deletes every object under upload uploadID's own
// uploads/<id>/ prefixes.
func deleteUploadRoot(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string) error {
	objects, err := uploadRootObjects(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(objects))
	for k := range objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	_, err = deleteS3Objects(ctx, client, bucket, keys)
	return err
}

// errNoPreviousManifest means S3 was read and holds no manifest for the source.
// It is the only outcome that makes a sync a first, full sync (#992).
var errNoPreviousManifest = errors.New("no previous manifest for this source")

// syncManifestStore is where a sync's versions live: bucket/prefix, already
// writer-folded and normalized.
type syncManifestStore struct {
	s3     *s3.Client
	kms    *kms.Client // decrypts encrypted manifests (#990); nil = none available
	bucket string
	prefix string
	parent parentCheck // how the versions a sync builds on are judged (#1629)
}

func (s syncManifestStore) kmsClient() encryption.KMSClient {
	return syncEncryption{kmsClient: s.kms}.manifestKMS()
}

// fetcherFor returns the chain fetcher for the dataset whose newest version is
// head. A dataset with an encrypted manifest is read with decryption (#990);
// any other with the plaintext read, since the decrypting one tries the
// encrypted names first and so costs extra requests for every version.
func (s syncManifestStore) fetcherFor(head *manifest.Manifest) manifest.ChainFetcher {
	read := func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, s.s3, s.bucket, s.prefix, id)
	}
	if head != nil && head.Encryption != nil && head.Encryption.ManifestEncrypted {
		read = func(ctx context.Context, id string) (*manifest.Manifest, error) {
			return manifest.DownloadFromS3WithDecryption(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id)
		}
	}
	return func(ctx context.Context, id string) (*manifest.Manifest, error) {
		m, err := read(ctx, id)
		if err != nil && manifest.IsNotFound(err) {
			m, _, err = s.rootedVersionSource(ctx, id)
		}
		return m, err
	}
}

// rootedVersionSource reads upload id's manifest, for a chain read that
// found none at the current or the legacy location, where a release before
// v0.44.0 stored an upload to s3://b//p too, under /p/uploads/<id>/ (#2486),
// and reports the manifest object it read. A v0.44.0–v0.51.1 resume of a
// v0.43.1 child left the child's manifest at p/uploads/<id>/ and its
// parent's only there, so sync and upload --incremental couldn't read the
// chain, and upload's refusal advised a new dataset. Only a manifest that
// records "/p" is read there, as that release stored it (#2529 review, I1:
// the chain's judgment, refuseRootedChain, sees a version held rooted by the
// prefix it records, not by where it was read, so one that records "p",
// moved there by hand, was built on). The version read is held rooted, which
// that judgment sees: a full version continues the dataset in place of one
// built on it (#2141). Nothing builds on it.
//
// It is the not-found of the current location when there is none there
// either, worded as the chain read's was, and a
// *manifest.RootedReadRefusedError when S3 refuses the read there, as a role
// whose policy covers only p/* gets, so the refusal says where the manifest
// may be (rootedReadWays).
func (s syncManifestStore) rootedVersionSource(ctx context.Context, id string) (*manifest.Manifest,
	manifest.ManifestSource, error) {
	return manifest.DownloadFromS3WithOptions(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix, id,
		manifest.DownloadOptions{RootedLocation: true})
}

// rootedReadWays is how past a refusal of a chain read that S3 refused under
// /p/uploads/<id>/ (rr, #2486), or /p//uploads/<id>/, or both (#2545): the
// read allowed there, or the version moved to p/uploads/<id>/, where it is
// read as any other. The caller names the third way, a full version that
// continues the dataset (#2529 review, M1): an upload without --incremental
// starts a dataset of its own.
func rootedReadWays(rr *manifest.RootedReadRefusedError) string {
	cur := manifest.UploadsPrefixes(rr.Prefix)[0] + rr.UploadID + "/"
	var grants, moves []string
	for _, root := range rr.Roots() {
		grants = append(grants, fmt.Sprintf("arn:aws:s3:::%s/%s*", rr.Bucket, strings.TrimSuffix(root, rr.UploadID+"/")))
		moves = append(moves, fmt.Sprintf("`aws s3 mv --recursive s3://%s/%s s3://%s/%s`", rr.Bucket, root, rr.Bucket, cur))
	}
	from := ""
	if len(moves) > 1 {
		from = " from whichever of the two holds it"
	}
	return fmt.Sprintf("To read it, allow s3:GetObject on %s and retry; or, with a role that may, move that version to "+
		"s3://%s/%s%s, as %s moves it, and retry", strings.Join(grants, " and "), rr.Bucket, cur, from,
		strings.Join(moves, " or "))
}

// findSyncVersions lists the versions stored for root (Issue #148, #1359): the
// newest manifest of its resolved directory, and the newest one recorded under
// the path as given. Encrypted manifests are read too (#990). It also returns
// every manifest it listed, which a full version is numbered among
// (manifest.NextFullVersion, #1870 review round 2), and, by upload ID, the
// manifest object each was read from, with its ETag, for the snapshot of the
// version the sync builds on (snapshotReadParent, #1978). An error means the
// previous state couldn't be read.
func findSyncVersions(ctx context.Context, s syncManifestStore, root manifest.SourceRoot) (manifest.RootVersions,
	[]*manifest.Manifest, map[string]manifest.ManifestSource, error) {
	all, reads, err := manifest.ListAllManifestsWithSources(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix)
	if err != nil {
		// As manifest.FindRootVersionsWithDecryption words it.
		return manifest.RootVersions{}, nil, nil, fmt.Errorf("failed to find latest manifest: failed to list manifests: %w", err)
	}
	return manifest.LatestForRoot(all, root), all, reads, nil
}

// forcedPredecessor returns the version a --force sync of root replaces as
// HEAD, and every manifest under the prefix, for manifest.NextFullVersion: the
// full version continues that dataset (#1454). latest is nil when nothing is
// stored for root, and when the manifests can't be listed or read; the sync
// then starts a new dataset, as --force always did, and says why on stderr.
//
// #3166 review round 11: but not past a manifest the format floor refuses,
// which may be the dataset's newest version: a floor refusal is a refusal,
// and no "start afresh". It refuses the sync, before it stores anything,
// with the way on from it (unreadableManifestsWay), as every sync and cycle
// that lists the manifests is refused.
func forcedPredecessor(ctx context.Context, s syncManifestStore, root manifest.SourceRoot) (latest *manifest.Manifest,
	all []*manifest.Manifest, err error) {
	all, err = manifest.ListAllManifestsWithDecryption(ctx, s.s3, s.kmsClient(), s.bucket, s.prefix)
	if u := (*manifest.UnreadableManifestsError)(nil); errors.As(err, &u) &&
		slices.ContainsFunc(u.Manifests, func(m manifest.UnreadableManifest) bool { return floor.Refused(m.Err) }) {
		return nil, nil, fmt.Errorf("sync --force refused, so nothing was stored: the versions under s3://%s/%s it would "+
			"number this full version after can't all be read: %w. %s", s.bucket, s.prefix, err,
			unreadableManifestsWay(u, "sync to this prefix"))
	}
	if err != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  --force: the previous versions can't be read (%v), so this full version starts a new dataset\n", err)
		return nil, nil, nil
	}
	return manifest.LatestForRoot(all, root).Latest, all, nil
}

// forcedReplacement is what a --force sync of root replaces: the latest
// version of root among all the manifests stored (forcedPredecessor), and
// the dataset as of it (forcedDataset, #1639), which guardOff
// (--max-delete-percent 100) lets go uncounted.
func forcedReplacement(ctx context.Context, s syncManifestStore, root manifest.SourceRoot,
	guardOff bool) (latest *manifest.Manifest, all []*manifest.Manifest, dataset *manifest.Manifest, err error) {
	if latest, all, err = forcedPredecessor(ctx, s, root); err != nil {
		return nil, nil, nil, err
	}
	if dataset, err = forcedDataset(ctx, latest, all, guardOff); err != nil {
		return nil, nil, nil, err
	}
	return latest, all, dataset, nil
}

// forcedDataset returns the dataset as of latest, the HEAD a --force sync
// replaces, its chain resolved among all (forcedPredecessor), for the
// deletion guard (#1639). HEAD's own manifest lists only what it changed, so
// the guard counts the files the full version leaves out of the whole
// dataset. nil when there is no HEAD.
//
// --force is also how a sync gets past a chain it can't resolve (#992), such
// as one with a version deleted with --allow-dependents, and the full version
// still continues the dataset. The dataset is then what the versions of it
// that all holds record (datasetOfReadable), which it says on stderr. When
// latest's dataset can't be told either, the sync is refused, unless guardOff
// (--max-delete-percent 100) says not to count (#1639 review).
func forcedDataset(ctx context.Context, latest *manifest.Manifest, all []*manifest.Manifest, guardOff bool) (*manifest.Manifest, error) {
	if latest == nil {
		return nil, nil
	}
	eff, err := manifest.ResolveEffective(ctx, latest, inMemoryFetch(all))
	if err == nil {
		return eff, nil
	}
	if guardOff {
		return nil, nil
	}
	if eff, n := datasetOfReadable(ctx, latest, all); eff != nil {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  --force: the dataset as of upload %s can't be resolved through its version chain "+
			"(%v), so the files this full version leaves out are counted against the %d stored version(s) of it, "+
			"back to the newest full one\n", latest.UploadID, err, n)
		return eff, nil
	}
	return nil, fmt.Errorf("refusing to upload a full version in place of upload %s: its version chain can't be resolved "+
		"(%v), and the versions of its dataset can't be told among those stored, so the files the full version would "+
		"leave out of the dataset can't be counted against --max-delete-percent. A full version builds on no earlier "+
		"version, so those files drop out of the dataset from it on, and a later dataset prune deletes their data. "+
		"Check the source; to upload it anyway, pass --max-delete-percent 100", latest.UploadID, err)
}

// datasetOfReadable merges, newest-wins, the versions among all of latest's
// dataset numbered no later than latest, from latest back to the newest full
// version among them, and returns the merge and how many it merged (#1639
// review). It stands in for the dataset when latest's chain can't be
// resolved: a version that is gone takes what only it recorded with it. nil
// when latest's dataset can't be told (a legacy manifest whose chain is
// broken).
func datasetOfReadable(ctx context.Context, latest *manifest.Manifest, all []*manifest.Manifest) (*manifest.Manifest, int) {
	fetch := inMemoryFetch(all)
	id, err := manifest.DatasetIDOf(ctx, latest, fetch)
	if err != nil {
		return nil, 0
	}
	members := []*manifest.Manifest{latest}
	for _, m := range all {
		if m.UploadID == latest.UploadID || m.VersionOrdinal > latest.VersionOrdinal {
			continue
		}
		if mid, err := manifest.DatasetIDOf(ctx, m, fetch); err == nil && mid == id {
			members = append(members, m)
		}
	}
	sort.SliceStable(members[1:], func(i, j int) bool {
		a, b := members[1+i], members[1+j]
		if a.VersionOrdinal != b.VersionOrdinal {
			return a.VersionOrdinal > b.VersionOrdinal
		}
		return a.CreatedAt.After(b.CreatedAt)
	})
	for i, m := range members {
		if m.PreviousManifestID == "" {
			members = members[:i+1]
			break
		}
	}
	return manifest.MergeChain(members), len(members)
}

// syncPredecessor is what a sync of a source builds on (resolveSyncPredecessor).
type syncPredecessor struct {
	// dataset is the newest manifest for the source, resolved through its
	// version chain (#691): the dataset a sync diffs against.
	dataset *manifest.Manifest
	// chain is that version chain, newest first, for the source roots it
	// records (#1870).
	chain []*manifest.Manifest
	// listed is every manifest stored under the prefix, which a full version
	// in place of dataset is numbered among (#1870 review round 2).
	listed []*manifest.Manifest
	// read is the manifest object dataset's newest version was read from,
	// with its ETag, for the snapshot of that version (snapshotReadParent,
	// #1978).
	read manifest.ManifestSource
}

// resolveSyncPredecessor returns what a sync of sourcePath builds on
// (syncPredecessor). It returns errNoPreviousManifest when nothing is stored
// yet for sourcePath. A chain that can't be resolved is an error of its own,
// never errNoPreviousManifest, even when the missing ancestor reads as
// NoSuchKey. On an error, the syncPredecessor is empty, but for
// errNoPreviousManifest's listed, every manifest stored under the prefix: a
// dataset of the same directory under another spelling is among them
// (#1973, caseVariantWarning).
func resolveSyncPredecessor(ctx context.Context, s syncManifestStore, sourcePath string) (syncPredecessor, error) {
	root, err := manifest.DirectoryRoot(sourcePath)
	if err != nil {
		return syncPredecessor{}, err
	}
	v, listed, reads, err := findSyncVersions(ctx, s, root)
	if err != nil {
		return syncPredecessor{}, err
	}
	var read manifest.ManifestSource
	if v.Latest != nil {
		read = reads[v.Latest.UploadID]
	}
	dataset, chain, _, err := resolveSyncChain(ctx, s, v.Latest, read, sourcePath)
	if errors.Is(err, errNoPreviousManifest) && v.Latest == nil {
		return syncPredecessor{listed: listed}, err
	}
	if err != nil {
		return syncPredecessor{}, err
	}
	return syncPredecessor{dataset: dataset, chain: chain, listed: listed, read: reads[v.Latest.UploadID]}, nil
}

// resolveSyncChain resolves latest, the newest manifest of sourcePath, through
// its version chain into the dataset a sync diffs against (#691). It also
// returns the chain, newest first, which a sync judges for the source roots
// its versions record (#1870), and what the guard that judged the chain
// shows of how its data is stored (#2844). read is the manifest object the
// lister read latest from (guardedChainRead, #2363). A nil latest is
// errNoPreviousManifest.
func resolveSyncChain(ctx context.Context, s syncManifestStore, latest *manifest.Manifest, read manifest.ManifestSource,
	sourcePath string) (*manifest.Manifest, []*manifest.Manifest, chainShows, error) {
	if latest == nil {
		return nil, nil, chainShows{}, fmt.Errorf("%w: %s", errNoPreviousManifest, sourcePath)
	}
	chain, shows, err := s.guardedChainShown(ctx, latest, read, syncBuildsOn) // #1629: judged as a read judges it
	// #2141, option (c): a chain with a version held rooted is judged, and
	// returned with why a sync doesn't build on it.
	rooted := (*rootedChainError)(nil)
	if errors.As(err, &rooted) && chain != nil {
		err = nil
	}
	if err != nil {
		return nil, nil, chainShows{}, err
	}
	for _, m := range chain {
		if manifest.HasUnreachableLegacyChunks(m) {
			legacy := &legacyChunksError{uploadID: m.UploadID, prefix: m.Prefix, chain: chain, dataset: mergedDataset(chain)}
			if manifest.IsRootedPrefix(m.Prefix) {
				// #2132: where its chunks are, for what it says.
				legacy.bucket, legacy.readPrefix = s.bucket, s.prefix
				legacy.held, legacy.listErr = manifest.HeldRooted(ctx, s.s3, s.bucket, s.prefix, m)
			}
			return nil, nil, chainShows{}, legacy
		}
	}
	if rooted != nil {
		// #2141, option (c): a version built on the chain wouldn't restore
		// the files of the version held rooted, so the sync stores a full
		// version, as it does for #1012's chunks, which continues the dataset
		// and is guarded as one is (#1642).
		return nil, nil, chainShows{}, &legacyChunksError{uploadID: rooted.uploadID, prefix: rooted.prefix, chain: chain,
			dataset: mergedDataset(chain), bucket: s.bucket, readPrefix: s.prefix, held: rooted.listErr == nil,
			listErr: rooted.listErr, rooted: rooted}
	}
	return mergedDataset(chain), chain, shows, nil
}

// withChain returns listed, the manifests a sync listed, with each version of
// chain, a chain it read, that listed doesn't hold by upload ID (#2726
// review). A chain read finds a version no lister walks, as a parent held
// rooted (#2486), and a chain from before #521, which records no dataset, is
// told its dataset by its root (manifest.DatasetIDOf).
func withChain(listed, chain []*manifest.Manifest) []*manifest.Manifest {
	held := make(map[string]bool, len(listed))
	for _, m := range listed {
		held[m.UploadID] = true
	}
	out := slices.Clip(listed)
	for _, m := range chain {
		if !held[m.UploadID] {
			held[m.UploadID] = true
			out = append(out, m)
		}
	}
	return out
}

// mergedDataset merges chain, newest first, into the dataset it describes,
// as a view the sync builds on (manifest.MergeView, #2728 review round 6):
// a fleet writer's manifest cache saves its merge over it.
func mergedDataset(chain []*manifest.Manifest) *manifest.Manifest {
	merged := manifest.MergeView(chain)
	// #1455: a chain written before #521 records no dataset ID; it is its
	// root's upload ID (manifest.DatasetIDOf). NextVersion derived it by
	// fetching the chain again, and when a fetch failed it fell back to the
	// head's own ID, so the new version split off a dataset of its own. The
	// chain is resolved here, so its root is known. (MergeChain copies when
	// the chain has more than one version.)
	if merged.DatasetID == "" && len(chain) > 1 {
		merged.DatasetID = chain[len(chain)-1].UploadID
	}
	return merged
}

// ownRootOfReplaced is the dataset a full version takes the place of,
// dataset (a --force one's, or one of a chain with pre-#1012 "//" chunks),
// with only the files of the source root it records (splitByRoot), for the
// deletion guard (#1870 review round 2). A scan of the root never holds the
// files of another, as a chain of two roots does (#1713), so a guard that
// counted them refused the full version; warning names them instead (dryRun
// for a dry run), "" when there are none. nil for a nil dataset. #1923: the
// caller prints the warning once the guards pass; it was printed before
// them, so a sync they refused said what its full version left out.
func ownRootOfReplaced(dataset *manifest.Manifest, dryRun bool) (own *manifest.Manifest, warning string) {
	return ownRootOfReplacedBy("sync", dataset, dryRun)
}

// ownRootOfReplacedBy is ownRootOfReplaced for who, the command that
// uploads the full version: "sync", or "upload" for the full version
// `upload --incremental` stores in place of a chain with a version held
// rooted (#2483 review, I1).
func ownRootOfReplacedBy(who string, dataset *manifest.Manifest, dryRun bool) (own *manifest.Manifest, warning string) {
	if dataset == nil {
		return nil, ""
	}
	s := splitByRoot(dataset)
	if len(s.other) > 0 {
		leaves := "This full version leaves out"
		if dryRun {
			leaves = "This full version would leave out"
		}
		warning = fmt.Sprintf("The dataset as of upload %s holds files of another directory than its source root, %s "+
			"(#1713).%s", dataset.UploadID, dataset.SourcePath, otherRootsLeftOut(leaves, who, dataset, s))
	}
	return s.own, warning
}

// refuseEmptyForce refuses a full version of root whose scan, local, is
// empty, in place of a dataset that holds files (#1642): the one a --force
// sync asks for, and, since #1757 round 2, the one a sync of a chain with
// pre-#1012 "//" chunks gets (legacyChunksError). A full version of no files
// has no changes, so nothing was recorded: the dataset's newest version
// still held every file, and the sync reported it unchanged. replaced is
// the version the full version replaces as HEAD, nil when there is none,
// and dataset the dataset as of replaced, nil when it couldn't be resolved.
// --allow-empty-source --track-deletes without --force records the files
// deleted, except on a legacy chain, which a sync doesn't build on, and on a
// chain of two roots, which it refuses (refuseEmptyOnMixedRoots; #1884
// review round 3: a --force sync advised it). all is the versions stored,
// replaced's chain among them. legacyClause is, on a legacy chain, what of it
// a sync doesn't build on (legacyChunksError.chainClause), "" for the "//"
// chunks.
func refuseEmptyForce(ctx context.Context, force bool, root string, local []manifest.FileInfo, replaced *manifest.Manifest,
	all []*manifest.Manifest, dataset *manifest.Manifest, legacyClause string) error {
	if dataset == nil {
		dataset = replaced
	}
	if replaced == nil || len(local) > 0 || len(dataset.Files) == 0 {
		return nil
	}
	refusal := fmt.Sprintf("refusing to upload a full version of %s in place of upload %s: the source holds no files, and "+
		"a full version of none records nothing, so the dataset would still hold every file it holds now", root,
		replaced.UploadID)
	if force {
		chain, _ := manifest.ResolveChain(ctx, replaced, inMemoryFetch(all)) // a chain that can't be resolved is one root's
		if mixed := mixedRootsOf(chain, dataset); mixed.any() {
			return fmt.Errorf("%s. Upload %s %s, so a sync without --force refuses to record the files deleted too: a "+
				"restore refuses a version built on it without --allow-mixed-roots. Check that the source is mounted%s",
				refusal, replaced.UploadID, mixed.ofChain(), deleteVersionsAdvice(dataset))
		}
		return fmt.Errorf("%s. To record them deleted, run sync without --force, with --allow-empty-source "+
			"--track-deletes", refusal)
	}
	if legacyClause == "" {
		legacyClause = legacyChunksClause
	}
	return fmt.Errorf("%s. The dataset's chain %s, which a sync doesn't build on, so a sync can't record the files "+
		"deleted either. Check that the source is mounted. If the files are really gone and the backup shouldn't hold "+
		"them, delete the dataset's versions with `cargoship delete`", refusal, legacyClause)
}

// refuseEmptyOnMixedRoots refuses a sync of root whose scan, local, is
// empty, on dataset, whose version chain records two source roots or holds
// files outside its root (mixed, #1870). Only --allow-empty-source
// --track-deletes gets here: the sync would record every file deleted. A
// version built on the chain wouldn't restore, and the full version a sync
// uploads in its place records nothing when the source holds no files, so
// the dataset would still hold every file while the sync said it was
// unchanged, as refuseEmptyForce says of a --force one. Deleting the
// dataset's versions would delete the backup of the other root's files too,
// so it says that rather than advise it (#1870 review round 2).
func refuseEmptyOnMixedRoots(root string, local []manifest.FileInfo, dataset *manifest.Manifest, mixed mixedRoots) error {
	if len(local) > 0 {
		return nil
	}
	return fmt.Errorf("refusing to record the files of %s deleted on upload %s, which %s. A restore refuses that, "+
		"and a version built on it, without --allow-mixed-roots, and the full version a sync uploads in its place "+
		"records nothing when the source holds no files, so the dataset would still hold every file it holds now. "+
		"Check that the source is mounted%s", root, dataset.UploadID, mixed.ofChain(), deleteVersionsAdvice(dataset))
}

// deleteVersionsAdvice says, after a refusal to record the files of a sync's
// root deleted on dataset, of a chain of two roots, what deleting the
// dataset's versions does: it deletes the backup of the other root's files
// too, when the dataset holds any, so it says that rather than advise it
// (#1870 review round 2).
func deleteVersionsAdvice(dataset *manifest.Manifest) string {
	if other := splitByRoot(dataset).other; len(other) > 0 {
		return fmt.Sprintf(". The dataset's versions also hold %s outside %s, such as %s, which uploads of another "+
			"directory recorded, so deleting them with `cargoship delete` deletes the backup of those files too",
			filesCount(len(other)), dataset.SourcePath, other[0])
	}
	return ". If the files are really gone and the backup shouldn't hold them, delete the dataset's versions with " +
		"`cargoship delete`"
}

// legacyChunksError means a version in the chain stored its chunks at the
// "//" keys cargoship wrote before #1012 (manifest.HasUnreachableLegacyChunks).
// A restore reads them there since #1113, but a sync doesn't extend that
// chain, which would leave every unchanged file in the new version pointing
// at them: it uploads a full version instead, which stores every file at the
// keys cargoship writes now. It wraps errNoPreviousManifest for that reason.
// A chunked version that records the prefix "/p" is one too, though its
// chunks aren't at "//" keys (rootedChunks, #2132). So, since #2141 (option
// (c)), is a chain with a version held rooted, direct or chunked (rooted):
// a version built on it wouldn't restore that version's files.
type legacyChunksError struct {
	uploadID, prefix string
	// chain is the chain, newest first, and dataset the dataset it
	// describes, which the full version continues and is guarded against
	// (#1642).
	chain   []*manifest.Manifest
	dataset *manifest.Manifest
	// For a prefix "/p" (manifest.IsRootedPrefix, #2132): bucket and
	// readPrefix are where the version was read, and held and listErr are
	// manifest.HeldRooted's answer for it, which say where its chunks are.
	bucket, readPrefix string
	held               bool
	listErr            error
	// rooted is set for a chain with a version held rooted that a sync would
	// otherwise build on (#2141, option (c)): guardedChain's refusal, which
	// says where that version's objects are.
	rooted *rootedChainError
}

// fullVersionOnce is what a full version in place of a chain a sync doesn't
// build on costs (#2141): the dataset is uploaded again once, and the
// versions after the full one build on it.
const fullVersionOnce = "; that uploads the dataset once more, and later versions build on it as on any other"

// Error is written so it can't act on the terminal (terminalSafe, #2779):
// the IDs and the prefix it names are a manifest's.
func (e *legacyChunksError) Error() string {
	return terminalSafe(e.unescaped())
}

// unescaped is Error as it is, unescaped.
func (e *legacyChunksError) unescaped() string {
	// #2139 review of 413e2134: it may be an older version of the chain
	// than the previous one.
	which := "previous version " + e.uploadID
	if len(e.chain) > 0 && e.chain[0].UploadID != e.uploadID {
		which = fmt.Sprintf("version %s, which previous version %s chains to,", e.uploadID, e.chain[0].UploadID)
	}
	if e.rooted != nil {
		return fmt.Sprintf("%s %s. A version built on its chain wouldn't restore the files they hold: the chain is "+
			"merged under the new version's prefix, where they aren't (#2141). So this uploads a full version, which "+
			"builds on nothing and stores every file at the keys cargoship writes now%s%s", which,
			heldRootedClauseAt(e.rooted.bucket, e.rooted.recorded, e.rooted.prefix, e.rooted.uploadID, e.rooted.root,
				e.rooted.listErr), fullVersionOnce, rootedVersionsKept)
	}
	if manifest.IsRootedPrefix(e.prefix) {
		return fmt.Sprintf("%s %s; a sync doesn't build on a chunked version that records that prefix, so this "+
			"uploads a full version, which stores every file at the keys cargoship writes now%s", which, e.rootedChunks(),
			fullVersionOnce)
	}
	return fmt.Sprintf("previous version %s was written under the prefix %q, before #1012, so its chunks sit at \"//\" "+
		"keys; a restore reads them there (#1113), but a sync doesn't build on them, so this uploads a full version, "+
		"which stores every file at the keys cargoship writes now", e.uploadID, e.prefix)
}

// rootedChunks says, of a version that records the prefix "/p", where its
// chunks are (#2139 review): not at "//" keys, but under /p/uploads/<id>/,
// where the listing there failed, or, when nothing of it is there, with its
// manifest, which was moved or is a copy read from another prefix.
func (e *legacyChunksError) rootedChunks() string {
	recorded := e.recordedBucket()
	switch {
	case e.listErr != nil:
		return heldRootedClauseAt(e.bucket, recorded, e.prefix, e.uploadID, "", e.listErr) +
			", where a restore looks for its chunks first"
	case e.held:
		return heldRootedClauseAt(e.bucket, recorded, e.prefix, e.uploadID, "", nil) + ", where a restore reads its chunks"
	}
	return fmt.Sprintf("%s, and a restore reads its chunks under s3://%s/%s%s/, with its manifest",
		rootedPrefixClause(e.bucket, recorded, e.prefix), e.bucket, manifest.UploadsPrefix(e.readPrefix), e.uploadID)
}

// recordedBucket is the bucket the manifest of the version records
// (rootedPrefixClause), "" when the chain doesn't hold it.
func (e *legacyChunksError) recordedBucket() string {
	for _, m := range e.chain {
		if m.UploadID == e.uploadID {
			return m.Bucket
		}
	}
	return ""
}

// chainClause says what of the chain a sync or a cycle doesn't build on, for
// the refusal of a full version of an empty source in its place
// (refuseEmptyForce, emptyFullCause).
func (e *legacyChunksError) chainClause() string {
	return terminalSafe(e.unescapedChainClause()) // #2779
}

// unescapedChainClause is chainClause as it is, unescaped.
func (e *legacyChunksError) unescapedChainClause() string {
	if e.rooted != nil { // #2141
		return fmt.Sprintf("has a version, upload %s, that %s", e.uploadID, heldRootedClauseAt(e.rooted.bucket,
			e.rooted.recorded, e.rooted.prefix, e.rooted.uploadID, e.rooted.root, e.rooted.listErr))
	}
	if manifest.IsRootedPrefix(e.prefix) {
		return fmt.Sprintf("has a chunked version, upload %s, that %s", e.uploadID,
			rootedPrefixClause(e.bucket, e.recordedBucket(), e.prefix))
	}
	return legacyChunksClause
}

// legacyChunksClause is chainClause for a chain with chunks at the "//" keys.
const legacyChunksClause = "has chunks at the \"//\" keys cargoship wrote before #1012"

func (e *legacyChunksError) Unwrap() error { return errNoPreviousManifest }

// warnSkipped names, on w, the entries a delta scan skipped, as the upload
// scanner does (#1010, #1239): the first manifest.MaxNamedSkipped one by one,
// then a count. #1864: kept are the delta's paths that are now one of those
// entries where the previous version holds a file, or under which it holds
// files, as at a directory that is now a link. Each is named once, as
// `upload --incremental` names a file (#1818), since the copies stand,
// rather than as a new link: "Skipping …" didn't say that a sync keeps the
// previous version's files there, and with --track-deletes it recorded each
// of them deleted. #2660: then each of the restore's temporary files the
// scan left out.
func warnSkipped(w io.Writer, tree *manifest.LocalTree, kept []manifest.NotRegularPath) {
	notes := make(map[string]string, len(kept))
	for _, p := range kept {
		at := tree.Abs(p.At)
		notes[at] = p.Note(at)
	}
	for _, e := range tree.Skipped {
		if note, ok := notes[e.Path]; ok {
			_, _ = fmt.Fprint(w, note)
			continue
		}
		_, _ = fmt.Fprintf(w, "⚠️  Skipping %q: %s\n", e.Path, e.Reason())
	}
	if total := tree.Symlinks + tree.NonRegular; total > int64(len(tree.Skipped)) {
		_, _ = fmt.Fprintf(w, "⚠️  Skipped %d entries in all: %d symbolic links (not followed) and %d "+
			"other files that are not regular files (FIFOs, sockets, devices)", total, tree.Symlinks, tree.NonRegular)
		if len(kept) > 0 {
			_, _ = fmt.Fprintf(w, "; at or under %d of them the previous version has files, and its stored copies stand",
				len(kept))
		}
		_, _ = fmt.Fprintln(w)
	}
	noteRestoreTemps(w, tree.RestoreTemps)
}

// maxNamedKeptPaths caps how many paths notRegularWarning names.
const maxNamedKeptPaths = 5

// notRegularWarning says, for a ghostship cycle's heartbeat, which paths of
// tree are now symbolic links or special files where the version it builds
// on holds files, or under which it holds them, whose copies stand (#1864):
// the first maxNamedKeptPaths, each once, with how many files are under one
// that was a directory, then a count. "" for none. The agent names no
// skipped entry otherwise.
func notRegularWarning(tree *manifest.LocalTree, kept []manifest.NotRegularPath) string {
	if len(kept) == 0 {
		return ""
	}
	named := make([]string, 0, min(len(kept), maxNamedKeptPaths))
	for _, p := range kept[:min(len(kept), maxNamedKeptPaths)] {
		s := strconv.Quote(tree.Abs(p.At))
		switch {
		case p.Dir && p.Unstored > 0:
			s += fmt.Sprintf(" (%s, %d never stored)", filesCount(p.Files), p.Unstored)
		case p.Dir:
			s += fmt.Sprintf(" (%s)", filesCount(p.Files))
		case p.Unstored > 0:
			s += " (never stored)"
		}
		named = append(named, s)
	}
	list := strings.Join(named, ", ")
	if n := len(kept) - len(named); n > 0 {
		list += fmt.Sprintf(", and %d more", n)
	}
	lead := "1 path where the previous version holds files is now a symbolic link or a special file, which isn't stored"
	if len(kept) > 1 {
		lead = fmt.Sprintf("%d paths where the previous version holds files are now symbolic links or special files, "+
			"which aren't stored", len(kept))
	}
	return fmt.Sprintf("%s, so no deletion is recorded and the previous version's stored copies stand: %s", lead, list)
}

// restoreTempWarning says, for a ghostship cycle's heartbeat and log, which
// files of its source the scan left out for their names, those of a stopped
// restore's temporary files (#2660): each of paths, as sync names each on
// stderr. "" for none.
func restoreTempWarning(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	named := make([]string, len(paths))
	for i, p := range paths {
		named[i] = strconv.Quote(p)
	}
	lead := "1 file isn't backed up because its name is that of a temporary file a stopped restore or download left"
	if len(paths) > 1 {
		lead = fmt.Sprintf("%d files aren't backed up because their names are those of temporary files a stopped "+
			"restore or download left", len(paths))
	}
	return fmt.Sprintf("%s; rename one that is yours to back it up (#2660): %s", lead, strings.Join(named, ", "))
}

// retargetWarning tells a sync of root that its path resolved to another
// directory the last time it was synced, in viaGiven, and which dataset this
// sync attaches to (#1359). prev is the newest version of root's directory,
// at version ordinal version of datasetID; nil when there is none, so the sync
// starts a new dataset.
func retargetWarning(root manifest.SourceRoot, viaGiven, prev *manifest.Manifest, datasetID string, version int) string {
	var b strings.Builder
	if root.IsLink() {
		fmt.Fprintf(&b, "%s now points at %s", root.Given, root.Resolved)
	} else {
		fmt.Fprintf(&b, "%s is now a directory, not a symbolic link", root.Given)
	}
	if viaGiven.SourceLink != "" {
		fmt.Fprintf(&b, ", but the previous sync of it (upload %s) followed it to %s. ", viaGiven.UploadID, viaGiven.SourcePath)
	} else {
		fmt.Fprintf(&b, ", but the previous sync of it (upload %s) backed up the directory that was there. ", viaGiven.UploadID)
	}
	b.WriteString("A dataset belongs to the directory, not to the link, so this sync ")
	if prev != nil {
		fmt.Fprintf(&b, "attaches to dataset %s, the dataset of %s (its newest version is upload %s, version %d)",
			datasetID, root.Resolved, prev.UploadID, version)
	} else {
		fmt.Fprintf(&b, "starts a new dataset for %s and uploads it in full", root.Resolved)
	}
	fmt.Fprintf(&b, "; the dataset of %s is left as it is", viaGiven.SourcePath)
	return b.String()
}

// previousManifestReadError is the error sync fails with when the previous state
// exists but can't be read (#992).
func previousManifestReadError(bucket, prefix string, err error) error {
	if re := (*rootedChainError)(nil); errors.As(err, &re) { // #2139 review H1; #2483 review, I2
		return fmt.Errorf("sync refused: %w. Run the sync again once that listing succeeds; to back up this source "+
			"now, rerun with --force to upload every file as a full version of the dataset", err)
	}
	if rr := (*manifest.RootedReadRefusedError)(nil); errors.As(err, &rr) { // #2529 review, M1
		return fmt.Errorf("sync refused: %w. %s; or, to back up this source now, rerun with --force to upload every "+
			"file as a full version of the dataset", err, rootedReadWays(rr))
	}
	if ue := (*manifest.UnauthenticatedManifestError)(nil); errors.As(err, &ue) { // #1629
		return fmt.Errorf("sync refused: %w; %s, or rerun with --force to upload every file as a full version "+
			"that doesn't build on it", err, trustPlaintextHint)
	}
	if errors.As(err, new(*manifest.ManifestKeyError)) { // #2363 review: its text names --trust-manifest-key
		return fmt.Errorf("sync refused: %w, or rerun with --force to upload every file as a full version that doesn't "+
			"build on it", err)
	}
	if errors.As(err, new(*unclaimedSealError)) { // #2363 review
		return fmt.Errorf("sync refused: %w. Rerun with --force to upload every file as a full version that doesn't "+
			"build on it", err)
	}
	way := " Fix the access or the damaged manifest, or rerun with --force to upload everything as a new full version"
	if u := (*manifest.UnreadableManifestsError)(nil); errors.As(err, &u) { // #1849
		way = " " + unreadableManifestsWay(u, "sync to this prefix")
	} else if floor.Refused(err) {
		// #3166 review round 10, rule H: the format floor's refusal gives
		// its way on, and the access is not at fault.
		way = ""
	}
	return fmt.Errorf("cannot read the previous sync state under s3://%s/%s: %w. "+
		"Refusing to treat it as a first sync: that would re-upload everything as a new chain and hide the problem.%s",
		bucket, prefix, err, way)
}

// unreadableManifestsWay is what a refusal says to do about manifests under
// a prefix that exist but can't be read (u); every names the runs that list
// them (#1849). A full version doesn't get past them: `sync --force` goes through once,
// starting a new dataset, but the next run lists the manifests again and is
// refused the same way, since an unreadable one may be the newest version.
// Both sync and a ghostship cycle named that full version.
//
// The way is to make each manifest readable. One a newer cargoship wrote
// (floor.ErrNewer, a later format's included since #3166 review round 10,
// rule G) isn't damaged, so its way is that
// cargoship, not its removal (#1849 review). One that can't be repaired can
// be removed by hand. That gives up its version and, as the review found,
// every later version that builds on it, since none of them restores
// without it. Those are named from the manifests that could be read, the
// furthest down the chain first, so none builds on one before it. The next
// run is then refused on their broken chain and names a full version, which
// clears it. `cargoship delete` finds the rest of an upload's objects by
// listing (#1563), and refuses one that a later version builds on, so the
// versions given up go first, in that order.
//
// #1849 review round 3: a version whose chain runs into another manifest
// that can't be read was left out, as were the versions of the others. While
// another can't be read, whether a version builds on the one removed is
// unknown, as `cargoship delete` words it for #919, so those are named as
// what the removal may also give up. A newer cargoship reads its own
// manifests, so beside a damaged one it is to be run first: it names every
// version a removal gives up, or, beside another damaged one, more of them
// (round 4). And delete refuses the objects that another upload uses (a
// compacted version, a copy, an interrupted upload), which are to stay.
//
// Round 4: each way named every other manifest that can't be read, so the
// text took O(unreadable²) to build, though it names at most
// manifest.MaxNamedSkipped uploads a way, and five ways. It builds only
// what it names now, and counts the rest.
func unreadableManifestsWay(u *manifest.UnreadableManifestsError, every string) string {
	var newer, below []string
	var others int
	var givesUp, mayGiveUp waysNamed
	for _, m := range u.Manifests {
		if errors.Is(m.Err, floor.ErrNewer) {
			newer = append(newer, m.UploadID)
			continue
		}
		if errors.Is(m.Err, floor.ErrBelow) { // #3166: not damaged, but no longer read
			below = append(below, m.UploadID)
			continue
		}
		others++
		if len(m.Dependents) > 0 {
			givesUp.add(func() string {
				return fmt.Sprintf("removing upload %s's gives up %s", m.UploadID, uploadsNamed(m.Dependents))
			})
		}
		if maybeGivenUpCount(u, m) > 0 {
			mayGiveUp.add(func() string {
				return fmt.Sprintf("removing upload %s's may also give up %s", m.UploadID,
					uploadsNamedOf(maybeGivenUp(u, m), maybeGivenUpCount(u, m)))
			})
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "A full version doesn't get past this: every %s lists the manifests under s3://%s/%s and is "+
		"refused while one can't be read, since it may be the newest version.", every, u.Bucket, u.ListPrefix)
	if len(newer) > 0 {
		// #3166 review round 9, rule F: the way on from such a manifest,
		// to upgrade cargoship, is its refusal's, which the listing states
		// once; this said it again, as "run that cargoship, or a later one",
		// and pointed to "the error above" for it. It gives sync's steps
		// alone: don't remove it, and remove a damaged one only after.
		it, its, isnt := "it", "manifest", "it isn't"
		if len(newer) > 1 {
			it, its, isnt = "them", "manifests", "they aren't"
		}
		fmt.Fprintf(&b, " A newer cargoship wrote the %s of %s. %s damaged, so don't remove %s.", its,
			uploadsNamed(newer), strings.ToUpper(isnt[:1])+isnt[1:], it)
		switch {
		case others == 1:
			b.WriteString(" Remove the damaged manifest here only after upgrading: the upgraded cargoship reads the " +
				"whole chain, so its refusal names every version the removal gives up.")
		case others > 1:
			// Round 4: it can't read the other damaged ones either.
			b.WriteString(" Remove a damaged manifest here only after upgrading: the upgraded cargoship reads the rest " +
				"of the chain, so its refusal names more of the versions the removal gives up, and, while another " +
				"damaged manifest can't be read, those it may also give up.")
		}
	}
	if len(below) > 0 {
		// #3166 review round 8, rule F: the way on from such a manifest is
		// its refusal's, which the error above states, once; the next sync
		// or cycle needs one step more, which no refusal states.
		its, upload := "manifest", "the upload"
		if len(below) > 1 {
			its, upload = "manifests", "each such upload"
		}
		fmt.Fprintf(&b, " A release before %s wrote the %s of %s: before the next %s, also remove %s with that "+
			"release's `cargoship delete`.", floor.Release, its, uploadsNamed(below), every, upload)
	}
	if others == 0 {
		return strings.TrimSuffix(b.String(), ".")
	}
	each := "each one"
	if len(newer) > 0 || len(below) > 0 {
		each = "each of the others"
	}
	fmt.Fprintf(&b, " Make %s readable: fix what refuses the read, as the error above says, or put back a readable "+
		"copy of a damaged one, such as an earlier object version if the bucket keeps them. A manifest that can't be "+
		"repaired can be removed by hand, which gives up its version", each)
	// #2046: a template, with <upload-id> to replace, so it is quoted only
	// when the prefix needs it, for the command to read as one word once
	// the ID is in.
	url := "s3://" + u.Bucket + "/" + u.ListPrefix
	if shellArg(url) != url {
		url = shellArg(url + "<upload-id>")
	} else {
		url += "<upload-id>"
	}
	del := "`cargoship delete " + url + "`"
	if givesUp.n == 0 {
		fmt.Fprintf(&b, "; %s then removes the rest of that upload's objects, found by listing them", del)
	} else {
		fmt.Fprintf(&b, " and every later version that builds on it, since none of them restores without it: %s. "+
			"The next %s is then refused on the broken chain of those versions, and names a full version, which "+
			"clears it. %s removes the rest of an upload's objects, found by listing them, and refuses one that a "+
			"later version builds on: delete the versions given up first, in the order named, or pass "+
			"--allow-dependents, which makes each upload its refusal names unrestorable", givesUp, every, del)
	}
	if mayGiveUp.n > 0 {
		fmt.Fprintf(&b, ". While another manifest here can't be read, whether it, or a version whose chain runs "+
			"through it, builds on the one removed is unknown, so the removal may also give those up: %s. Delete "+
			"refuses on the same grounds; pass --allow-unreadable only once you know none of them builds on the "+
			"upload", mayGiveUp)
	}
	b.WriteString(". If delete names other uploads that use the upload's objects (a compacted version or a copy " +
		"that names them, or an interrupted upload), leave those objects in place rather than pass --allow-dependents")
	return b.String()
}

// maybeGivenUp is what removing unreadable manifest m may also give up,
// since whether it builds on m can't be told (#1849 review round 3): the
// other manifests that can't be read, and the versions whose chain runs into
// one of them (manifest.UnreadableManifest.MaybeDependents). Round 4: at
// most manifest.MaxNamedSkipped of them, the most a way names;
// maybeGivenUpCount counts them all.
func maybeGivenUp(u *manifest.UnreadableManifestsError, m manifest.UnreadableManifest) []string {
	var ids []string
	for _, o := range u.Manifests {
		if len(ids) == manifest.MaxNamedSkipped {
			return ids
		}
		if o.UploadID != m.UploadID {
			ids = append(ids, o.UploadID)
		}
	}
	for _, id := range m.MaybeDependents {
		if len(ids) == manifest.MaxNamedSkipped {
			break
		}
		ids = append(ids, id)
	}
	return ids
}

// maybeGivenUpCount is how many uploads maybeGivenUp(u, m) stands for: m is
// one of u's manifests.
func maybeGivenUpCount(u *manifest.UnreadableManifestsError, m manifest.UnreadableManifest) int {
	return len(u.Manifests) - 1 + max(m.MaybeDependentCount, len(m.MaybeDependents))
}

// namedWaysShown is how many ways a refusal names before a count of the rest.
const namedWaysShown = 5

// waysNamed is a list of ways that builds only the first namedWaysShown of
// them, and counts them all (#1849 review round 4).
type waysNamed struct {
	ways []string
	n    int
}

// add counts a way, and builds it with way if it is among those named.
func (w *waysNamed) add(way func() string) {
	if len(w.ways) < namedWaysShown {
		w.ways = append(w.ways, way())
	}
	w.n++
}

// String joins the ways named, then a count of the rest.
func (w waysNamed) String() string {
	ways := w.ways
	if w.n > len(ways) {
		ways = append(ways[:len(ways):len(ways)], fmt.Sprintf("and %d more", w.n-len(ways)))
	}
	return strings.Join(ways, "; ")
}

// uploadsNamed is uploadList that names at most manifest.MaxNamedSkipped of
// ids, then a count of the rest.
func uploadsNamed(ids []string) string {
	return uploadsNamedOf(ids, len(ids))
}

// uploadsNamedOf is uploadsNamed of the first of total uploads, ids.
func uploadsNamedOf(ids []string, total int) string {
	if total == 1 {
		return "upload " + ids[0]
	}
	return "uploads " + namedListOf(ids, total)
}

// syncResultError turns a pipeline run that returned no error but did not succeed
// into one. `sync` used to check only Run's error, print "Sync complete!" and exit 0
// when a chunk had failed (#902), so the failure was invisible to the operator and to
// any scheduler running it.
func syncResultError(result *pipeline.Result) error {
	if result == nil {
		return fmt.Errorf("sync failed: no result from the upload pipeline")
	}
	if result.Success {
		return nil
	}
	if len(result.Errors) == 0 {
		return fmt.Errorf("sync failed: the upload did not complete; no manifest was written, so rerun sync to upload the remaining files")
	}
	// #1622: the manifest's write failed, and whether S3 stored it anyway
	// can't be told, so nothing was deleted. "No manifest was written" may be
	// false here.
	if u := unconfirmedManifest(result); u != nil {
		return fmt.Errorf("sync failed: %w. Run sync again: if the manifest is stored, it finds upload %s as the "+
			"newest version; if not, it uploads the changes again, and upload %s's objects stay in S3 with no manifest",
			u, result.UploadID, result.UploadID)
	}
	return fmt.Errorf("sync failed with %d error(s); no manifest was written, so rerun sync to upload the remaining files: %w",
		len(result.Errors), result.Errors[0])
}

// syncInterruptedError is a `cargoship sync` that SIGINT or SIGTERM stopped
// (#2314). It unwraps to the *InterruptedError, so it exits 130 or 143, and
// names the command that continues it: sync has no --resume. partial is set
// when the sync saves a partial manifest (syncPipelineParams.partialManifest),
// saved when it saved a resume state `cargoship resume` takes up, and started
// when the run stored anything in S3 (syncStored). #2627: started was set
// once the pipeline reached its stages, so a run stopped before its first
// store said it kept stored objects, which `cargoship delete` removes, when S3
// held nothing of it. trust is the trust flags the resume needs again
// (resumeTrustFlags, #2620).
type syncInterruptedError struct {
	*InterruptedError
	partial, saved, started bool
	trust                   string
}

// resumeTrustFlags are the flags `cargoship resume` needs again to resume a
// sync run with --trust-plaintext-manifest, trustPlaintext, or
// --trust-manifest-key, keys, that builds on the version previousUploadID
// (#2620), each with a leading space; "" for a sync that builds on none,
// whose resume judges no version, or was run with neither. The sync's
// message said to run `cargoship resume <id>`, which refused the version
// the sync was told to trust.
func resumeTrustFlags(previousUploadID string, trustPlaintext bool, keys []string) string {
	if previousUploadID == "" {
		return ""
	}
	var b strings.Builder
	if trustPlaintext {
		b.WriteString(" --trust-plaintext-manifest")
	}
	for _, k := range keys {
		b.WriteString(" --trust-manifest-key " + shellArg(k))
	}
	return b.String()
}

// syncStored reports whether an interrupted sync's run, result, stored
// anything in S3 (#2627): a chunk (Result.UploadedKeys, recorded as each is
// stored), a direct file (Result.StoredData) or its partial manifest
// (Result.PartialManifestStored). Its open multipart uploads are aborted.
func syncStored(result *pipeline.Result) bool {
	return result != nil && (len(result.UploadedKeys) > 0 || result.StoredData || result.PartialManifestStored)
}

// Error names the signal, what is kept, and the command that continues the
// sync. #2314 review: one that saved no resume state isn't called
// resumable: `cargoship resume` said "failed to load upload state".
func (e *syncInterruptedError) Error() string {
	name := signalName(e.Signal)
	if e.Manifest != "" {
		return e.manifestMayLand(name)
	}
	switch {
	case !e.saved && !e.started:
		return fmt.Sprintf("sync upload %s interrupted by %s before it stored anything: nothing is kept and no resume "+
			"state was saved, so running the sync again is all it takes", e.UploadID, name)
	case !e.started:
		// #2627: only the local state, which a resume starts over from. Its
		// resume judges the version the sync builds on, so it takes the trust
		// flags the sync was run with (#2620).
		return fmt.Sprintf("sync upload %s interrupted by %s before it stored anything in S3: only its local resume "+
			"state is kept, so `cargoship resume %s%s` starts the upload over, as running the sync again does. "+
			"`cargoship resume clean %s` removes the state", e.UploadID, name, shellArg(e.UploadID), e.trust,
			shellArg(e.UploadID))
	case !e.saved:
		return fmt.Sprintf("sync upload %s interrupted by %s: what it stored so far is kept, but no resume state was "+
			"saved, so `cargoship resume` can't continue it. Run the sync again, which uploads the changes as a new "+
			"upload, and `cargoship delete` upload %s to remove what this one stored", e.UploadID, name, e.UploadID)
	}
	kept, resume := "what it stored so far, its partial manifest and the resume state are kept", "continue it"
	if !e.partial {
		kept = "what it stored so far and the resume state are kept, but a sync with --writer-id saves no partial manifest"
		resume = "finish it, uploading its changes again"
	}
	return fmt.Sprintf("sync upload %s interrupted by %s: %s; run `cargoship resume %s%s` to %s. Running the sync "+
		"again instead uploads the changes as a new upload, and leaves this one's objects stored until "+
		"`cargoship delete` removes them", e.UploadID, name, kept, shellArg(e.UploadID), e.trust, resume)
}

// manifestMayLand is Error for a sync that the signal named name stopped as
// it wrote its final manifest, which S3 may yet store at e.Manifest (#3182).
// The manifest names what the sync stored, so the way on deletes none of it:
// `cargoship resume` writes the manifest if it isn't stored, and says the
// upload completed if it is, and a rerun of the sync, as a sync whose
// manifest can't be confirmed says (syncResultError), builds on the version
// if it is stored. The !saved case said to `cargoship delete` the upload,
// and the rerun that its objects stay until a delete removes them. With no
// resume state, the rerun waits until the write can't land (mayLandSettled).
func (e *syncInterruptedError) manifestMayLand(name string) string {
	head := fmt.Sprintf("sync upload %s interrupted by %s as it wrote its final manifest, which S3 may yet store at %s. "+
		"Nothing was deleted", e.UploadID, name, e.Manifest)
	if !e.saved {
		return fmt.Sprintf("%s: what it stored so far is kept, but no resume state was saved, so `cargoship resume` "+
			"can't continue it. %s", head, mayLandSettled(e.UploadID, e.Manifest, "running the sync again"))
	}
	kept := "what it stored so far, its partial manifest and the resume state are kept"
	if !e.partial {
		kept = "what it stored so far and the resume state are kept"
	}
	return fmt.Sprintf("%s: %s; run `cargoship resume %s%s`: %s. Running the sync again instead finds upload %s as "+
		"the newest version if its manifest is stored, and if it isn't, uploads the changes again as a new upload, "+
		"and upload %s's objects stay in S3 with no manifest", head, kept, shellArg(e.UploadID), e.trust, resumeFinishes,
		e.UploadID, e.UploadID)
}

// Unwrap returns the *InterruptedError, whose exit code is 130 for SIGINT and
// 143 for SIGTERM.
func (e *syncInterruptedError) Unwrap() error { return e.InterruptedError }

// unconfirmedManifest returns the error of a run whose final manifest may or
// may not be stored (#1622), or nil. The pipeline doesn't print it: each
// command reports it, with how that command finishes the upload.
func unconfirmedManifest(result *pipeline.Result) *pipeline.ManifestUnconfirmedError {
	if result == nil {
		return nil
	}
	for _, err := range result.Errors {
		var u *pipeline.ManifestUnconfirmedError
		if errors.As(err, &u) {
			return u
		}
	}
	return nil
}

// pendingManifest returns result's final manifest write that S3 may yet
// store, as a *pipeline.ManifestUnconfirmedError, or nil (#3182): one whose
// write couldn't be confirmed (unconfirmedManifest), or one a signal's
// cancel stopped with an attempt S3 didn't answer
// (*pipeline.ManifestWriteInterruptedError, #3160). A caller records either
// as a version that may be stored, and its advice never says to delete what
// the manifest would name. The second is still an interruption
// (interruptedRun), so a command it stopped exits 130 or 143.
func pendingManifest(result *pipeline.Result) *pipeline.ManifestUnconfirmedError {
	if u := unconfirmedManifest(result); u != nil || result == nil {
		return u
	}
	for _, err := range result.Errors {
		var stopped *pipeline.ManifestWriteInterruptedError
		if errors.As(err, &stopped) {
			return stopped.Unconfirmed()
		}
	}
	return nil
}

// manifestMayLandAt is the s3:// URL of result's final manifest, which S3
// may yet store (pendingManifest), or "" (#3182).
func manifestMayLandAt(result *pipeline.Result) string {
	if u := pendingManifest(result); u != nil {
		return "s3://" + u.Bucket + "/" + u.Key
	}
	return ""
}
