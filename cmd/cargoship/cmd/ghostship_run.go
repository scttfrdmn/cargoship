package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/floor"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// manifestCacheDirIgnored is the warning ghostship run logs at startup for a
// --manifest-cache-dir given with --no-manifest-cache (#2630).
const manifestCacheDirIgnored = "--manifest-cache-dir is ignored: --no-manifest-cache turns the manifest cache off, " +
	"so no directory is read or written (#2630)"

func newGhostshipRunCmd() *cobra.Command {
	var (
		configPath    string
		configURL     string
		publicKeyPath string
		interval      time.Duration
		minInterval   time.Duration // #1612 review: the floor; hidden, for tests
		once          bool
		flagWriterID  string
		region        string
		storageClass  string
		shardCount    int
		shardStrategy string
		compression   int
		trackDeletes  bool
		ignoreBudget  bool
		tagChunks     bool         // #1077: opt-in lifecycle tag
		kmsKeyID      string       // #990
		encryptMan    bool         // #990
		trustKeys     manifestKeys // #2363: --trust-manifest-key, for the chain a cycle builds on (SOURCE_DIR S3_URL only)

		// #1632: the #1450 opt-ins of a single source (SOURCE_DIR S3_URL).
		// A config sets them on each watch path.
		allowEmptySource bool
		maxDeletePercent int

		noManifestCache  bool
		manifestCacheDir string
		baselineDir      string // #1027
		strict           bool   // #1306: refuse a config with unknown keys
		dropEncryption   bool   // #1641: a single source's drop_encryption
	)
	cmd := &cobra.Command{
		Use:   "run [SOURCE_DIR S3_URL]",
		Short: "Run an unattended, writer-isolated incremental backup on a schedule",
		Long: `Continuously back up on an interval using CargoShip's real incremental sync engine
(chunked archives, manifests, dataset versioning) — the same engine as 'cargoship
sync', just scheduled and headless. Each cycle uploads only what changed since the
previous manifest.

Three forms:
  Single source (flags):  cargoship ghostship run SOURCE_DIR s3://BUCKET/PREFIX --writer-id ID
  Config file (fleet):    cargoship ghostship run --config box.yaml
  Signed config (pull):   cargoship ghostship run --config-url s3://BUCKET/BASE \
                            --public-key pub.pem --writer-id ID

The single-source form needs a writer id: --writer-id, 'auto', or
CARGOSHIP_WRITER_ID. Without one it exits 2 (#1448): it would write outside
writers/<id>/, where 'fleet status' and 'fleet monitor' never look.

With a config file, each entry in 'watch_paths' is backed up as its own source under
one writer prefix (writers/<id>/). 'archival_rules' are ignored in sync mode (they
belong to the legacy per-file model). A config file isn't signed or verified, so
--public-key and --config-baseline-dir, which only --config-url reads, are refused
with it (#2208), and --strict is refused with SOURCE_DIR S3_URL.

A watch path that is a symbolic link, or has one in a directory above it, is
refused unless the config sets 'follow_root_symlink: true' on it. The agent then
backs up the directory the path resolves to, pins it (in the baseline, with
--config-url), and refuses the path once it resolves anywhere else. A SOURCE_DIR
reached through a link is always refused. On Windows a junction or a volume
mount point is a link here too.

With --config-url, the config is PULLED from BASE/fleet/<id>/config.yaml and must
verify against the ed25519 --public-key (the agent bakes only the public key). An
unsigned, wrong-key, or tampered config is refused. Outbound-only: no inbound port.
Stops cleanly on SIGINT/SIGTERM; --once runs a single cycle (for cron).

With --config-url, one agent runs per writer and control prefix (#1614): it
holds a lock in --config-baseline-dir while it runs, and a second one, --once
included, exits 1 naming the host, pid and start time the first one recorded
in its lock file.

A cycle runs every scan_interval of the config (--config or --config-url), and a
pulled config that changes it applies from the cycle that adopts it. --interval
overrides it, with a warning in the log and in the heartbeat's config_warning;
without either, a cycle runs hourly. --interval must be positive, and --once,
which runs one cycle, refuses it, exit 2 (#2316). A --interval or
scan_interval below 1m runs every minute, and a
negative scan_interval is ignored, each with the same warning: validate-config
and sign-config refuse such a scan_interval, but an agent that already runs
one keeps backing up. For fleet monitor, which gives a writer twice its cycle
(at most 7 days) when that is longer than its --threshold, the heartbeat
reports the signed config's scan_interval (scan_interval_seconds) with
--config-url, so a local --interval can't widen it; without a signed config,
the cycle the agent runs (cycle_interval_seconds).

A config key that no config field reads (a misspelling, such as exclude_pattern
for exclude_patterns) is ignored, so each one is a warning naming its path and
line. So are include_patterns, min_age and recursive on a watch path, which
aren't implemented: every file under the path is backed up, whatever they say.
So are the settings only the legacy ghost-ship daemon reads, such as
s3_config.concurrency, optimization_config and max_concurrent_jobs (#1462).
With --strict the config is refused instead: a pulled one then falls back to
the last config this writer adopted, as any refused config does.

Examples:
  cargoship ghostship run /volume1/Documents s3://backups/nas --writer-id lab-nas-1
  cargoship ghostship run --config /etc/cargoship/box.yaml --interval 30m
  cargoship ghostship run --config-url s3://backups/nas --public-key /etc/cargoship/fleet.pub --writer-id lab-nas-1`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// #1170: sync's check (#1154, #1044). The help said 1-100 and nothing
			// checked it: 0 silently became the pipeline default, and a negative
			// count panicked building the manifest (makeslice).
			if shardCount < 1 || shardCount > 100 {
				return fmt.Errorf("%w: --shard-count must be 1-100, got %d", ErrUsage, shardCount)
			}
			// #1632: checked as sync checks it. With a config, which sets them
			// on each watch path, the flags are refused rather than dropped.
			if configURL != "" || configPath != "" {
				// #2708: an explicit --allow-empty-source=false asks for nothing.
				if err := flagsApplyOnly(cmd, "with SOURCE_DIR S3_URL: a config sets allow_empty_source and "+
					"max_delete_percent on each watch path", askingFlags(cmd, "allow-empty-source", "max-delete-percent")...); err != nil {
					return err
				}
				// #2430 review I1: nor may a flag on the agent host widen the
				// keys a config trusts. A --config-url config lists them where
				// it is signed, beside its kms_key_id.
				if err := flagsApplyOnly(cmd, "with SOURCE_DIR S3_URL: a config lists the keys its cycles trust in "+
					"trust_manifest_keys, as a --config-url config signs its kms_key_id (#2416)", "trust-manifest-key"); err != nil {
					return err
				}
			} else if maxDeletePercent < 1 || maxDeletePercent > 100 {
				return fmt.Errorf("%w: --max-delete-percent must be 1-100, got %d", ErrUsage, maxDeletePercent)
			}
			// #2208: only --config-url reads --public-key and
			// --config-baseline-dir, so `--config FILE --public-key X` ran the
			// file unverified, while whoever passed the key believed its
			// signature was checked. A local file isn't signed: a signature is
			// bound to the config's place under BASE/fleet/<id>/ (#1027), and a
			// file has none. Each is refused, not accepted and skipped. So is
			// --strict with SOURCE_DIR S3_URL: it checks a config's keys, and
			// there is no config.
			if configURL == "" {
				if err := flagsApplyOnly(cmd, "with --config-url, whose pulled config is verified against it: a --config "+
					"file isn't signed, so nothing would be verified (#2208)", askingFlags(cmd, "public-key")...); err != nil {
					return err
				}
				if err := flagsApplyOnly(cmd, "with --config-url: only a pulled config is checked against this writer's "+
					"baseline (#2208)", askingFlags(cmd, "config-baseline-dir")...); err != nil {
					return err
				}
				if configPath == "" {
					if err := flagsApplyOnly(cmd, "with --config or --config-url: SOURCE_DIR S3_URL has no config for it to "+
						"check (#2208)", askingFlags(cmd, "strict")...); err != nil {
						return err
					}
				}
			}
			// #2316: --once runs one cycle, so an --interval given with it was
			// accepted and never used. It's refused, as fleet monitor's is.
			if once {
				if err := flagsApplyOnly(cmd, "without --once: a --once run backs up once, and doesn't repeat it (#2316)",
					"interval"); err != nil {
					return err
				}
			}
			// #1650: time.NewTicker panicked on a non-positive --interval after
			// the first cycle. A positive one below minInterval is raised to it,
			// with a warning (cycleInterval, #1612 review): an agent deployed
			// with one must still start.
			if err := checkMinInterval(minInterval, minScanInterval); err != nil {
				return err
			}
			if !once && interval <= 0 {
				return fmt.Errorf("%w: --interval must be positive, got %s (#1650)", ErrUsage, interval)
			}
			// #692: fail here, naming the file, rather than letting the AWS SDK fall
			// through to EC2 IMDS and time out on an error that points nowhere near a
			// credentials file the container user cannot read.
			if err := credentialsPreflight(); err != nil {
				return err
			}
			if err := validateShardStrategy(&shardStrategy); err != nil { // #1348: exit 2
				return err
			}
			// #1651: sync's and migrate's check. 99 ran every cycle.
			if err := validateCompressionLevel(compression); err != nil {
				return err
			}
			// #1459: the config file's storage.kms_key_id and
			// security.require_encryption, which upload and sync apply (#989), used
			// to be ignored here, so a run wrote under the bucket's default
			// encryption whatever they said. The file's key is the weakest
			// default: --kms-key-id, then a ghostship config's
			// s3_config.kms_key_id, win over it.
			settings := userSettings()
			// #1532: the config file's storage.default_storage_class is the
			// --storage-class default, the weakest: the flag, then a ghostship
			// config's s3_config.storage_class and a watch path's storage_class,
			// win over it. It used to be ignored, and --storage-class went to S3
			// unchecked, so a typo failed every PutObject of every cycle.
			class, classErr := writerStorageClass(cmd, storageClass, settings)
			if classErr != nil {
				return classErr
			}
			storageClass = class
			var fileKMSKeyID string
			if !cmd.Flags().Changed("kms-key-id") {
				fileKMSKeyID = strings.TrimSpace(settings.KMSKeyID)
			}
			if settings.RequireEncryption && settings.SSEDisabled {
				return requireEncryption(settings, "", "ghostship run") // the file contradicts itself
			}
			singleSource := configURL == "" && configPath == ""
			if singleSource {
				if kmsKeyID == "" {
					kmsKeyID = fileKMSKeyID
				}
				if err := requireEncryption(settings, kmsKeyID, "ghostship run"); err != nil {
					return err
				}
			}
			if encryptMan && kmsKeyID == "" && singleSource {
				return fmt.Errorf("%w: --encrypt-manifest requires --kms-key-id (or storage.kms_key_id in the config file) to be set", ErrUsage)
			}
			// #1641: a config says so on each watch path, where it is signed.
			if dropEncryption && !singleSource {
				return fmt.Errorf("%w: --drop-encryption applies only with SOURCE_DIR S3_URL: a config sets drop_encryption: "+
					"true on each watch path, where it is signed", ErrUsage)
			}
			// #1647: these shape chunks, and automatic direct mode makes none,
			// so a small tree dropped them without a word. Setting one packs
			// every cycle into chunks, as upload does (#1461). #1798 review
			// round 1: except an incremental of a dataset whose versions are
			// direct objects, which keeps that until its next full version.
			chunkFlags := chunkFlagsSet(cmd)
			if len(chunkFlags) > 0 {
				_, _ = fmt.Fprint(cmd.OutOrStdout(), chunkFlagsFleetNotice(chunkFlags))
			}
			d := runDefaults{
				region: region, storageClass: storageClass, shardCount: shardCount,
				shardStrategy: shardStrategy, compression: compression, chunkFlags: chunkFlags, trackDeletes: trackDeletes,
				tagChunks: tagChunks, kmsKeyID: kmsKeyID, encryptManifest: encryptMan,
				fileKMSKeyID: fileKMSKeyID, settings: settings,
			}

			var (
				writerID      string
				sources       []syncRunParams
				configVersion int
				configError   string
				err           error

				// #1612: the cycle interval, and why it isn't the config's
				// scan_interval or --interval, for the log and the heartbeat.
				// This is the flag mode's; a config's replaces it below.
				effInterval, intervalWarning = cycleInterval(interval, cmd.Flags().Changed("interval"), 0, minInterval)

				// Set only in --config-url (pull) mode, so a per-cycle refresh can
				// re-pull + re-verify the config against the same key/prefix, and
				// check it against the last-good config the writer runs.
				puller  *configPuller
				running *adoptedConfig
				// The pulled config refused at startup in favour of the baseline;
				// --once reports it as the run's error (#1027).
				startupRefusal error
				// #1614: a save found a newer baseline, saved by another
				// process for this writer; the next refresh reloads it first.
				reloadBaseline bool
				// #1425: how the config adopted at startup widens the scope of
				// the one saved before it (allow_scope_expansion let it), logged
				// as a refresh logs its widenings. Under --once (cron) every
				// adoption happens at startup.
				startupWidenings []string

				// #1359: how a symlinked watch path is refused, and, outside
				// pull mode (where running.rootLinks holds them, saved in the
				// baseline), the pins of the followed ones, for this process.
				linkHints = argRootLinkHints
				memLinks  = rootLinks{}
			)

			// AWS client is built up front because --config-url pulls the config from S3
			// before sources are known. #986: --region, else AWS_REGION / the
			// profile, else the bucket's own region (the --config-url bucket, or
			// S3_URL's). The fleet base is checked first: loading AWS config
			// can look the bucket's region up, and a refused base exits 2
			// without a request (#1611).
			var regionBucket string
			switch {
			case configURL != "":
				b, _, perr := parseFleetBase(configURL)
				if perr != nil {
					return fleetURLUsage("--config-url", perr)
				}
				regionBucket = b
			case configPath == "" && len(args) == 2:
				b, _, perr := parseFleetBase(args[1])
				if perr != nil {
					return fleetURLUsage("S3 URL", perr)
				}
				regionBucket = b
			case len(args) == 2:
				regionBucket, _, _ = parseS3URL(args[1])
			}
			awsCfg, cerr := loadAWSConfig(cmd.Context(), region, regionBucket)
			if cerr != nil {
				return fmt.Errorf("failed to load AWS config: %w", cerr)
			}
			s3Client := newS3Client(awsCfg)

			switch {
			case configURL != "":
				linkHints = pullRootLinkHints
			case configPath != "":
				linkHints = fileRootLinkHints
			}

			if configURL != "" {
				// #1331: the command line's mistakes exit 2.
				if configPath != "" || len(args) != 0 {
					return fmt.Errorf("%w: --config-url cannot be combined with --config or positional args", ErrUsage)
				}
				if publicKeyPath == "" {
					return fmt.Errorf("%w: --public-key is required with --config-url (the trusted config-signing key)", ErrUsage)
				}
				bucket, base, perr := parseFleetBase(configURL) // #1309, #1424, #1611
				if perr != nil {
					return fleetURLUsage("--config-url", perr)
				}
				writerID, err = pipeline.ResolveWriterID(flagWriterID, cmd.Flags().Changed("writer-id"))
				if err != nil {
					return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err)
				}
				if writerID == "" {
					return fmt.Errorf("%w: --config-url requires a writer id (--writer-id or CARGOSHIP_WRITER_ID) to locate its config", ErrUsage)
				}
				pubPEM, rerr := os.ReadFile(publicKeyPath)
				if rerr != nil {
					return fmt.Errorf("read public key %s: %w", publicKeyPath, rerr)
				}
				pub, kerr := fleet.LoadConfigPublicKey(pubPEM)
				if kerr != nil {
					return fmt.Errorf("public key: %w", kerr)
				}
				store, sErr := fleet.NewBaselineStore(baselineDir)
				if sErr != nil {
					return fmt.Errorf("fleet config baseline: %w", sErr)
				}
				puller = &configPuller{s3: s3Client, bucket: bucket, controlPrefix: fleet.ControlPrefix(base, writerID),
					writerID: writerID, pub: pub, store: store, defaults: d, strict: strict}

				// #1614: one agent per writer, for as long as it runs. Two (a
				// cron --once beside a daemon) shared the writer's baseline, and
				// the one on an older config could save it over the newer one,
				// which a restart then accepted.
				lock, lErr := store.Lock(puller.control(), writerID)
				var held *fleet.BaselineLockedError
				switch {
				case errors.As(lErr, &held):
					return fmt.Errorf("%w, so another `ghostship run` for this writer is running. A writer runs one agent "+
						"at a time: two share its baseline, and the one on an older config could save it over the newer one "+
						"(#1614). Stop the other agent, or let it run the cycles; a --once beside a daemon isn't needed", lErr)
				case errors.Is(lErr, fleet.ErrBaselineDirUnwritable):
					// No agent can save a baseline there either, so none can
					// replace a newer one; a config this one can't save is
					// refused below (#1419).
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v; running without the lock that keeps a second agent "+
						"for this writer from running (#1614). Make %s writable by the agent's user\n", lErr, store.Dir())
				case lErr != nil:
					return fmt.Errorf("lock this writer's baseline: %w", lErr)
				default:
					defer func() { _ = lock.Close() }()
				}

				// #2630 area E: a config file that sets a security policy
				// nothing enforces refuses the run (#2318) before a config is
				// pulled, adopted and saved as the baseline. It was refused
				// after, so the pulled config became the baseline of a run
				// that never ran. The storage classes are checked once the
				// config is pulled (pulledConfigClassRefusal), and with the
				// sources' below.
				if err := refuseFilePolicies(settings, "run"); err != nil {
					return err
				}

				// #1027: check the pulled config against the last one this writer
				// adopted, persisted across restarts, not only against one held in
				// memory since this process started. If it is refused, run that
				// last-good config instead, as a refresh does. #1337: a saved config
				// that can't run still guards; one that can't be read refuses the
				// pulled config. Only a first start has nothing to check against.
				ref, lastGood, note, bErr := puller.baseline()
				if bErr != nil {
					return bErr
				}
				if note != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", note)
				}
				next, pErr := puller.pull(cmd.Context(), ref)
				// #2318 review round 4: a class the config file's old setup
				// list doesn't name is refused before the config is saved, as
				// on refresh. It was checked after: the refused config became
				// the baseline, and the start exited 2 with nothing to fall
				// back to, so every start after it did too.
				var classErr error
				if pErr == nil {
					if classErr = pulledConfigClassRefusal(settings, next.cfg.Version, sourceClasses(next.sources)...); classErr != nil {
						next, pErr = nil, classErr
					}
				}
				if pErr == nil {
					// #1419: adopt only a config the writer can save, or the
					// next start checks against an older one, or none at all.
					if reload, sErr := puller.adopt(next, lastGood, ref); sErr != nil {
						next, pErr = nil, sErr
						reloadBaseline = reload // #1614, #2408
					}
				}
				// The last-good config is checked too: it is what the run
				// falls back to.
				var lastGoodErr error
				if pErr != nil && lastGood != nil {
					if reason := oldDefaultClassReason(settings, sourceClasses(lastGood.sources)...); reason != "" {
						lastGoodErr = errors.New(reason)
					}
				}
				switch {
				case pErr == nil:
					running = next
					if ref != nil {
						startupWidenings = scopeWidenings(ref.cfg, next.cfg, next.fallbackKey)
					}
				case lastGood != nil && lastGoodErr == nil:
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v; running the last config this writer adopted (version %d)\n",
						pErr, lastGood.cfg.Version)
					configError, startupRefusal = pErr.Error(), pErr
					running = lastGood
				default:
					err := pErr
					switch {
					case lastGoodErr != nil:
						err = fmt.Errorf("%w; the last config this writer adopted (version %d) can't run either: %w",
							pErr, lastGood.cfg.Version, lastGoodErr)
					case ref != nil:
						err = fmt.Errorf("%w; the last config this writer adopted can't run either (see the warning above), "+
							"so there is none to fall back to", pErr)
					}
					if classErr != nil || lastGoodErr != nil { // with nothing to fall back to, the config file's list refuses the run
						err = fmt.Errorf("%w: %w", ErrUsage, err)
					}
					return err
				}
				sources = running.sources
				configVersion = running.cfg.Version
				for _, w := range running.warnings {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
				}
				effInterval, intervalWarning = cycleInterval(interval, cmd.Flags().Changed("interval"), running.cfg.ScanInterval, minInterval)
			} else if configPath != "" {
				if len(args) != 0 {
					return fmt.Errorf("%w: --config takes no positional args (got %d); use either --config or SOURCE_DIR S3_URL", ErrUsage, len(args))
				}
				raw, cfg, unknown, lerr := readGhostshipConfig(configPath)
				if lerr != nil {
					return fleetConfigFloorRefusal(lerr, fleetConfigFileWayOn)
				}
				if err := checkUnknownKeys(cmd.ErrOrStderr(), "config "+configPath, unknown, strict); err != nil {
					return err
				}
				// #710, #1462: keys that are read and then ignored; say so, as for
				// archival_rules, or refuse under --strict.
				inert, ierr := inertKeys(raw, configPath)
				if ierr != nil {
					return ierr
				}
				if err := checkInertKeys(cmd.ErrOrStderr(), "config "+configPath, inert, strict); err != nil {
					return err
				}
				issues := launch.ValidateConfig(cfg) // a bad scan_interval is a warning here (cycleInterval, #1612)
				if hasConfigErrors(issues) {
					for _, is := range issues {
						if is.Severity == launch.SeverityError {
							_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "config error: %s: %s\n", is.Field, is.Message)
						}
					}
					return fmt.Errorf("%w: invalid config %s", ErrUsage, configPath) // #1348
				}
				var warnings []string
				writerID, sources, warnings, err = buildRunPlan(cfg, flagWriterID, cmd.Flags().Changed("writer-id"), d)
				if err != nil {
					return err
				}
				configVersion = cfg.Version
				for _, w := range warnings {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
				}
				effInterval, intervalWarning = cycleInterval(interval, cmd.Flags().Changed("interval"), cfg.ScanInterval, minInterval)
			} else {
				if len(args) != 2 {
					return fmt.Errorf("%w: require SOURCE_DIR and S3_URL, or use --config", ErrUsage)
				}
				sourceDir, s3URL := args[0], args[1]
				info, serr := os.Stat(sourceDir)
				if serr != nil {
					return fmt.Errorf("source path error: %w", serr)
				}
				if !info.IsDir() {
					return fmt.Errorf("source path must be a directory: %s", sourceDir)
				}
				// #1611: S3_URL is the fleet base the writer's data prefix is
				// built under, so it is refused as --config-url's is (#1424).
				bucket, prefix, perr := parseFleetBase(s3URL)
				if perr != nil {
					return fleetURLUsage("S3 URL", perr) // #1309
				}
				writerID, err = pipeline.ResolveWriterID(flagWriterID, cmd.Flags().Changed("writer-id"))
				if err != nil {
					return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err)
				}
				// #1448: without a writer id the agent wrote to S3_URL itself,
				// outside writers/<id>/, where fleet status and fleet monitor
				// never look, and with no per-writer budget.
				if writerID == "" {
					return fmt.Errorf("%w: SOURCE_DIR S3_URL needs a writer id (--writer-id ID, --writer-id auto, or CARGOSHIP_WRITER_ID): "+
						"an agent writes under S3_URL/writers/<id>/, where fleet status and fleet monitor find it (#1448)", ErrUsage)
				}
				sources = []syncRunParams{{
					bucket: bucket, prefix: pipeline.WriterPrefix(prefix, writerID), sourcePath: sourceDir,
					region: region, writerID: writerID, projectID: writerID, storageClass: storageClass, shardCount: shardCount,
					shardStrategy: shardStrategy, compressionLevel: compression, chunkFlags: chunkFlags, trackDeletes: trackDeletes,
					tagChunks: tagChunks, enc: syncEncryption{kmsKeyID: kmsKeyID, encryptManifest: encryptMan},
					allowEmptySource: allowEmptySource, maxDeletePercent: maxDeletePercent, guardFlagOptIns: true, // #1632
					trustKeys: trustKeys, // #2363
				}}
			}

			if len(sources) == 0 {
				return fmt.Errorf("no sources to back up (config has no watch_paths)")
			}
			if dropEncryption { // #1641: the single source's; with a config it is refused above
				sources[0].dropEncryption = true
			}

			// #629: per-writer cap gate. Build the cost manager once, and again
			// only once the bound of a cycle's record ended its context
			// (#2956); nil = no budget to check or record into. #1078: a budget
			// store that exists but can't be loaded refuses the run: skipping
			// the gate silently left every budget unenforced. #2171:
			// --ignore-budget skips the check, as sync's does, not the record
			// of each cycle.
			if err := refuseFilePolicies(userSettings(), "run", sourceClasses(sources)...); err != nil { // #2318: --ignore-budget too
				return err
			}
			// #2956: under a context of the agent's, which each cycle's record
			// bounds, and the signal doesn't end (agentBudget).
			budget := newAgentBudget(cmd.Context())
			defer budget.stop()
			if err := budget.start(cmd.ErrOrStderr(), ignoreBudget); err != nil {
				return err
			}
			// P1: one manifest-cache store shared by every source; the per-source key keeps
			// their entries distinct. On by default -- a write-only writer cannot read its own
			// previous manifest, so without this every cycle re-uploads the whole source. A
			// store that cannot be constructed is not fatal: the cycle still runs, without the
			// incremental fallback.
			var mcStore *manifestcache.Store
			if !noManifestCache {
				if st, sErr := manifestcache.NewStore(manifestCacheDir); sErr == nil {
					mcStore = st
				} else {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: manifest cache unavailable (%v); cycles will re-upload everything\n", sErr)
				}
			}
			attachClients := func(srcs []syncRunParams) {
				for i := range srcs {
					if srcs[i].region == "" { // #986: no --region: the bucket's, after any redirect
						srcs[i].region = cargoconfig.ClientBucketRegion(s3Client, srcs[i].bucket)
					}
					srcs[i].s3Client = s3Client
					srcs[i].budget = budget             // #2956: the cycle loop sets costMgr from it
					srcs[i].ignoreBudget = ignoreBudget // #2171
					srcs[i].manifestCache = mcStore
					// #990: encrypts this source's manifests and decrypts an encrypted
					// predecessor. Building it makes no request.
					srcs[i].enc.kmsClient = newKMSClient(awsCfg, s3Client, srcs[i].bucket)
				}
			}
			attachClients(sources)

			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil)).With(
				"component", "ghostship", "writer_id", displayWriterID(writerID))
			// #2630: --no-manifest-cache turns the cache off, so a
			// --manifest-cache-dir given with it was accepted and never read,
			// with nothing said. It is said, once. It isn't refused: an agent
			// whose operator added one flag beside the other must still start,
			// as a refusal under `restart: unless-stopped` is a crash loop that
			// stops its backups (the #1612 review's round E).
			if noManifestCache && len(askingFlags(cmd, "manifest-cache-dir")) > 0 {
				logger.Warn(manifestCacheDirIgnored, "manifest_cache_dir", manifestCacheDir)
			}
			if len(startupWidenings) > 0 {
				logger.Warn("adopted config that widens scope (allow_scope_expansion=true)", "version", configVersion,
					"widenings", strings.Join(startupWidenings, "; "))
			}

			// #614 slice 2b: in pull mode, re-pull + re-verify + re-validate the config
			// each cycle and swap only if it is a valid signed config. On any failure
			// (unreachable, unsigned, bad signature, invalid, refused by
			// refusePulledConfig) keep running the last-good config and surface the error
			// in the heartbeat — a fleet stays up on the last config it trusted rather
			// than stopping or adopting a bad one. nil in the file/flag modes (config is
			// static there).
			var refreshConfig func(context.Context)
			if puller != nil {
				refreshConfig = func(ctx context.Context) {
					// #1614: once a save found a newer baseline, saved by another
					// process for this writer, the pulled config is checked against
					// that baseline, and a refused one falls back to its config,
					// not to the older one running.
					ref, fallback := running.reference(), running
					if reloadBaseline {
						r, lg, note, bErr := puller.baseline()
						if bErr != nil {
							configError = bErr.Error()
							logger.Warn("could not reload this writer's baseline; keeping the running config", "err", bErr, "running_version", configVersion)
							return
						}
						reloadBaseline = false
						if note != "" {
							logger.Warn("reloaded baseline", "note", note)
						}
						if r != nil {
							ref = r
							logger.Info("reloaded this writer's baseline", "baseline_version", r.cfg.Version, "running_version", configVersion)
						}
						if lg != nil {
							fallback = lg
						}
					}
					next, rErr := puller.pull(ctx, ref)
					if pullStopped(ctx, rErr) { // #3161: the stop is no config error
						logger.Info(stoppedPullNote, "running_version", configVersion)
						return
					}
					if rErr == nil {
						// #2318 review round 3: a class the config file's old
						// setup list doesn't name is refused, as at startup,
						// before the config is saved. Not a usage error: it
						// is the writer's config error.
						rErr = pulledConfigClassRefusal(settings, next.cfg.Version, sourceClasses(next.sources)...)
					}
					if rErr == nil {
						// #1419: as at startup, a config that can't be saved isn't adopted.
						if reload, sErr := puller.adopt(next, fallback, ref); sErr != nil {
							rErr = sErr
							reloadBaseline = reload // #1614, #2408
						}
					}
					refusal := ""
					if rErr != nil {
						// A reloaded baseline another process saved is checked
						// too, and why it can't run is said with why the pulled
						// config can't (#2318 review round 4).
						var fallbackErr error
						if fallback != running {
							if reason := oldDefaultClassReason(settings, sourceClasses(fallback.sources)...); reason != "" {
								fallbackErr = errors.New(reason)
								rErr = fmt.Errorf("%w; the reloaded baseline (version %d) can't run either: %w",
									rErr, fallback.cfg.Version, fallbackErr)
							}
						}
						refusal = rErr.Error()
						if fallback == running || fallbackErr != nil {
							configError = refusal
							logger.Warn("config refresh refused; keeping last-good", "err", rErr, "running_version", configVersion)
							return
						}
						logger.Warn("config refresh refused; running the config in this writer's reloaded baseline", "err", rErr,
							"version", fallback.cfg.Version, "running_version", configVersion)
						next = fallback
					}
					attachClients(next.sources)
					logAdoptedConfig(logger, running, next, configVersion)
					// #1612: the loop re-arms its timer when this changes it.
					prevInterval, prevWarning := effInterval, intervalWarning
					effInterval, intervalWarning = cycleInterval(interval, cmd.Flags().Changed("interval"), next.cfg.ScanInterval, minInterval)
					if effInterval != prevInterval {
						logger.Info("adopted a new scan_interval", "interval", effInterval.String(), "previous_interval", prevInterval.String())
					}
					if intervalWarning != "" && intervalWarning != prevWarning && !once {
						logger.Warn(intervalWarning)
					}
					sources = next.sources
					configVersion = next.cfg.Version
					running = next
					configError = refusal
				}
			}

			// Outbound-only daemon; stop cleanly on SIGINT/SIGTERM, and at
			// once on a second one (#2314 review).
			ctx, caught, stop := notifyContext(cmd.Context())
			defer stop()

			// #615: heartbeat identity + in-memory per-source accumulator (so LastSuccess
			// persists across cycles without reading S3 — stays write-only). InstanceID is
			// per-boot so two live instances under one writer id (a cloned VM) are visible.
			instanceID := uuid.New().String()
			host, herr := os.Hostname()
			if herr != nil || host == "" {
				host = "unknown"
			}
			statusBySource := make(map[string]*fleet.SourceStatus, len(sources))
			firstCycle := true
			var sweep orphanSnapshotSweep // #1848 item 4
			// #1907: the uploads of failed cycles whose states the agent
			// retired, for the heartbeat. One that can't be loaded is
			// reported, and the agent keeps the list in memory only.
			unfinished, unfinishedNote, uErr := loadUnfinishedUploads(writerID)
			if uErr != nil {
				logger.Warn("unfinished uploads", "err", uErr)
				unfinished = &unfinishedUploads{writer: writerID}
			}
			if unfinishedNote != "" {
				logger.Warn("unfinished uploads", "note", unfinishedNote)
			}
			unfinished.warn = func(msg string) { logger.Warn("unfinished uploads", "note", msg) } // #1440

			// #1359: what a cycle backs up for watch path p. A symbolic link is
			// refused unless the config sets follow_root_symlink on it; then the
			// first cycle pins the directory it points to (saved in the baseline in
			// pull mode), and a later cycle refuses it once it points anywhere else.
			// #2758 review round 2: the relative followed watch paths this
			// process has warned aren't pinned to themselves, once each.
			relativeWarned := map[string]bool{}
			followRoot := func(p syncRunParams) (syncRunParams, error) {
				links := memLinks
				if running != nil {
					if running.rootLinks == nil {
						running.rootLinks = rootLinks{}
					}
					links = running.rootLinks
				}
				pinned := links[p.sourcePath]
				if pinned == "" && running != nil {
					pinned = running.dirPins[p.sourcePath] // #2731 review round 3
				}
				dir, pin, wErr := watchRoot(p.sourcePath, p.followRootSymlink, pinned, linkHints)
				if wErr != nil {
					return p, wErr
				}
				if pin {
					links[p.sourcePath] = dir
					// #2712: the pin a widening config dropped, if any, is
					// resolved with this one's save, and kept if it fails.
					from, moved, repin, undo := running.takeRepin(p.sourcePath, dir, false, time.Now())
					if puller != nil {
						// #1419: a pin that isn't saved is lost on restart, which
						// then pins the link afresh wherever it points, so the
						// path isn't backed up until the pin can be saved.
						if reload, sErr := puller.savePin(running, p.sourcePath, dir, false); sErr != nil {
							delete(links, p.sourcePath)
							undo()
							if reload { // #1614, #2408
								reloadBaseline = true
							}
							return p, sErr
						}
					}
					switch {
					case repin && moved: // #2731 review round 2: a relative pin as it resolves
						// #2712: a link repointed on the box is followed once a
						// config widens the scope, whatever it widens, so the
						// move is named, not logged as a first pin.
						logger.Warn("re-pinned a symbolic-link watch path to another directory",
							"source", p.sourcePath, "directory", dir, "previous_directory", from)
					case repin:
						logger.Info("re-pinned a symbolic-link watch path to the directory it was pinned to before",
							"source", p.sourcePath, "directory", dir)
					default:
						logger.Info("pinned a symbolic-link watch path to its directory", "source", p.sourcePath, "directory", dir)
					}
				} else if dir == p.sourcePath && running != nil {
					// #2712 review: a followed link that is a directory once a
					// widening config dropped its pin is backed up as one, as
					// for a path that never was a link. That is a move too, so
					// it is named, and the dropped pin is resolved: kept, it
					// made the path's next pin, maybe months on, a move.
					// #2731 review round 2: resolved and unpinned, a link made
					// there later, to /etc say, was pinned as a first pin and
					// backed up under a config without allow_scope_expansion.
					// The directory is pinned to itself, so that link is a
					// move, refused until a config with it.
					// Round 3: in dirPins, not the links' pins, which an
					// agent rolled back to v0.54.0 reads, and refuses a path
					// pinned there that no link reaches on every cycle.
					// #2740: and a followed path that always was a directory,
					// on the first cycle that backs it up. Unpinned, a link
					// made there later was pinned as a first pin, wherever it
					// pointed, and backed up under a config without
					// allow_scope_expansion.
					// #2758 review: pinned as it is, made absolute (selfPin),
					// not resolved again: a link swapped in since watchRoot's
					// check was followed, and pinned.
					// Round 2, finding 1: but not a relative path written so in
					// a config signed before #1614's check. Made absolute, its
					// pin named the working directory's, and after a restart
					// from another one no cycle matched it, where v0.54.0
					// backed the path up. It is backed up unpinned, as then,
					// with a warning, once.
					_, dropped := running.repinFrom[p.sourcePath]
					first := !dropped && p.followRootSymlink && pinned == ""
					self := ""
					switch {
					case first && !filepath.IsAbs(p.sourcePath):
						if !relativeWarned[p.sourcePath] {
							relativeWarned[p.sourcePath] = true
							logger.Warn("a relative directory watch path is not pinned to itself", "source", p.sourcePath,
								"note", "the directory it names depends on the agent's working directory, so a link made there "+
									"later is pinned as a first pin, wherever it points (#2740): give the path as an absolute "+
									"one in the config, as sign-config requires since #1614")
						}
					case dropped || first:
						var sErr error
						if self, sErr = selfPin(p.sourcePath); sErr != nil {
							return p, sErr
						}
					}
					if self != "" {
						from, moved, _, undo := running.takeRepin(p.sourcePath, self, true, time.Now())
						if running.dirPins == nil {
							running.dirPins = rootLinks{}
						}
						running.dirPins[p.sourcePath] = self
						switch {
						case puller == nil:
						case first:
							// #2758 review round 2, finding 3: a first pin of a
							// directory that can't be saved is warned of, and the
							// directory backed up unpinned, as v0.54.0 did. Refused
							// as a link's is (#1419), a writer whose baseline can't
							// be saved went from backed up to refused on every
							// cycle. Unsaved, the pin is lost on restart, so it isn't
							// kept for this process either: the next cycle tries
							// again. Round 3, finding 1: but a save refused because
							// another process for this writer saved a baseline this
							// one hasn't checked against (#1614, #2408) refuses the
							// cycle, as a link's does: backed up, the directory was
							// under a config that may be stale.
							if sErr := puller.savePins(running); sErr != nil {
								delete(running.dirPins, p.sourcePath)
								undo()
								if baselineTaken(sErr) {
									reloadBaseline = true
									return p, puller.unsavedPin(p.sourcePath, self, true, sErr)
								}
								logger.Warn("could not save a directory watch path's pin to itself, so it is not pinned",
									"source", p.sourcePath, "directory", self, "baseline", puller.store.Path(puller.control(), puller.writerID),
									"err", sErr, "note", "the directory is backed up unpinned, as before v0.55.0, so a link made "+
										"there later is pinned as a first pin, wherever it points (#1419, #2740): make the "+
										"baseline writable by the agent's user")
								// Round 3, finding 2: and in the heartbeat, as a
								// move is (#2712), which a fleet monitor reads.
								p.pinWarning = fmt.Sprintf("the directory %s isn't pinned to itself, since its pin couldn't "+
									"be saved in this writer's baseline, %s (#1419, #2740): a link made there later would be "+
									"pinned as a first pin, wherever it points. Make the baseline writable by the agent's user",
									self, puller.store.Path(puller.control(), puller.writerID))
								self = ""
							}
						default:
							// #1419: as for a link's pin, one that isn't saved
							// is lost on restart, so the path isn't backed up
							// until it can be saved.
							if reload, sErr := puller.savePin(running, p.sourcePath, self, true); sErr != nil {
								delete(running.dirPins, p.sourcePath)
								undo()
								if reload { // #1614, #2408
									reloadBaseline = true
								}
								return p, sErr
							}
						}
						switch {
						case self == "": // not saved: warned of
						case first:
							logger.Info("pinned a directory watch path to itself", "source", p.sourcePath, "directory", self)
						case moved:
							logger.Warn("a symbolic-link watch path is now a directory, not a link",
								"source", p.sourcePath, "directory", self, "previous_directory", from)
						default:
							logger.Info("re-pinned a symbolic-link watch path to the directory it was pinned to before",
								"source", p.sourcePath, "directory", self)
						}
					}
				}
				asWritten := cacheKeyPathAsWritten(p.sourcePath, dir) // #1939
				if dir != p.sourcePath {
					// Followed: the manifest records the watch path as source_link
					// and the directory as source_path, as sync does.
					p.sourceLink = p.sourcePath
					if abs, aErr := filepath.Abs(p.sourcePath); aErr == nil {
						p.sourceLink = abs
					}
				}
				// #1642 item 3: the cycle backs up dir by its absolute path, as
				// sync does. A relative one went into the manifest's source_path
				// and the manifest cache's key as written, so the dataset match,
				// which makes both sides absolute, depended on the working
				// directory, and the cache key didn't. It is made absolute here,
				// after the link check and the pins, which keep the watch path as
				// written. It is cleaned only once watchRoot has read it: then it
				// found no link in it as written, or resolved each, so its ".."
				// names the parent the OS takes. One that can't be read is left
				// as written for the scan to name, since cleaning a ".." after
				// a link could name a directory that exists (#1614).
				if !filepath.IsAbs(dir) {
					abs, aErr := absAsWritten(dir)
					if _, lErr := os.Lstat(dir); lErr == nil {
						abs, aErr = filepath.Abs(dir)
					}
					if aErr == nil {
						dir = abs
					}
				}
				watch := p.sourcePath
				p.sourcePath = dir
				if asWritten != dir {
					p.cacheKeyAsWritten = asWritten // the cycle moves that entry to dir's key
				}
				// #2206: the cycle checks again, before and after its scan and
				// before its upload, that it reads the directory checked here.
				// #2273: it reads through one handle on it, opened here, to
				// whose identity it is pinned (holdingRoot); the loop closes
				// it once the cycle is done.
				return p.holdingRoot(watch), nil
			}

			cycle := func(ctx context.Context) error {
				// #2986 review, round 4: its sources' loads again of the
				// budget store wait on the agent's cycles (agentBudget).
				budget.beginCycle()
				// Re-pull the config before backing up (pull mode), except on the very
				// first cycle, which uses the config already pulled + verified at startup.
				if refreshConfig != nil && !firstCycle {
					refreshConfig(ctx)
				}
				firstCycle = false
				if sweep.due(time.Now()) {
					sweepOrphanedSnapshots(logger)
					recheckUnfinished(ctx, logger, unfinished, s3Client) // #1907
				}

				// Rebuild the per-source status accumulator for the current sources,
				// preserving prior state (LastSuccess) for paths that carried over and
				// dropping paths a new config removed.
				next := make(map[string]*fleet.SourceStatus, len(sources))
				for _, p := range sources {
					if prev, ok := statusBySource[p.sourcePath]; ok {
						next[p.sourcePath] = prev
					} else {
						next[p.sourcePath] = &fleet.SourceStatus{Path: p.sourcePath}
					}
				}
				statusBySource = next

				var firstErr error
				var leftOut error   // #1766: a cycle that left files out, for --once
				var runs []cycleRun // #1907: whose failed cycles' states to retire
				for _, p := range sources {
					srcLog := logger.With("source", p.sourcePath,
						"dest", fmt.Sprintf("s3://%s/%s", p.bucket, p.prefix))
					ss := statusBySource[p.sourcePath]
					// #2956: the agent's manager, loaded again once the bound
					// of a record ended the context it was loaded under.
					var run syncRunParams
					var rerr error
					p.costMgr, rerr = p.budget.cycleManager(ctx, p, srcLog)
					if rerr == nil {
						// #1359: a symlinked watch path is refused, or, with
						// follow_root_symlink, followed to the directory it is pinned to.
						run, rerr = followRoot(p)
					}
					var res *syncRunResult
					if rerr == nil {
						if run.sourcePath != p.sourcePath {
							srcLog = srcLog.With("directory", run.sourcePath)
						}
						res, rerr = runOneSync(ctx, run)
						_ = run.root.Close() // #2273: held from the check (holdingRoot)
						runs = append(runs, cycleRun{p: run, completed: rerr == nil})
					}
					if rerr != nil {
						srcLog.Error("sync cycle failed", "err", rerr)
						recordCycleFailure(ss, res, rerr)
						recordRepin(ss, running.repinOf(p.sourcePath))        // #2712
						ss.Warning = joinWarnings(ss.Warning, run.pinWarning) // #2758 review round 3
						logFailedCycle(srcLog, res)
						if firstErr == nil {
							firstErr = rerr
						}
						continue
					}
					recordCycleResult(ss, res, time.Now())
					recordRepin(ss, running.repinOf(p.sourcePath))        // #2712
					ss.Warning = joinWarnings(ss.Warning, run.pinWarning) // #2758 review round 3
					if left := res.Result.SkippedError(); left != nil {
						// #1766: the cycle stored the rest; the heartbeat carries
						// it as a warning (amber), and --once exits 1.
						srcLog.Warn("files left out", "warning", res.Result.SkippedWarning(),
							"upload_id", res.Result.UploadID, "files_left_out", len(left.Files))
						if leftOut == nil {
							leftOut = left
						}
					}
					if res.ParentWarning != "" {
						// #1561: the cycle succeeded, but around a version that was gone or
						// couldn't be confirmed; the heartbeat carries it too.
						srcLog.Warn("previous version", "warning", res.ParentWarning, "delta_source", res.DeltaSource)
					}
					if res.ScanWarning != "" {
						// #1639 review: the scan found far fewer files than the cycles before it.
						srcLog.Warn("source scan", "warning", res.ScanWarning)
					}
					if res.CacheNote != "" {
						// The cache refused an entry or failed to save. Not fatal, but it means this
						// or the next cycle re-uploads everything, so it must be visible.
						srcLog.Warn("manifest cache", "note", res.CacheNote, "delta_source", res.DeltaSource)
					}
					if res.ModeNote != "" {
						// #1798 review round 1: the chunk flags wait for a full version.
						srcLog.Info("chunk flags", "note", res.ModeNote)
					}
					if res.ParentNote != "" {
						// #2016 review: what the cycle can't check until the entry
						// expires; the heartbeat carries it as a note.
						srcLog.Info("previous version", "note", res.ParentNote, "delta_source", res.DeltaSource)
					}
					if res.PendingNote != "" {
						// #1952 review: it builds on the version, or stores the
						// changes again; neither is a problem.
						srcLog.Info("unconfirmed version", "note", res.PendingNote)
					}
					if res.SnapshotNote != "" {
						// #1906: the state directory may be broken; nothing is left to resume.
						srcLog.Info("parent snapshot", "note", res.SnapshotNote)
					}
					if res.ModeWarning != "" {
						// #1854: the version mixes its dataset's transfer modes, so
						// prune refuses the dataset; the heartbeat carries it too.
						srcLog.Warn("transfer mode", "warning", res.ModeWarning)
					}
					if res.CostNote != "" {
						// #991: the writer's quota won't count this cycle.
						srcLog.Warn("cost tracking failed", "err", res.CostNote)
					}
					logPreFloorLook(srcLog, res) // #3167 review
					switch {
					case res.NoChanges:
						srcLog.Info("no changes; nothing to back up")
					case res.Result != nil:
						srcLog.Info("backup cycle complete",
							"upload_id", res.Result.UploadID, "files", res.Result.TotalFiles,
							"bytes", res.Result.TotalBytes, "sync_type", res.SyncType,
							"delta_source", res.DeltaSource)
					}
				}

				// #1907: retire the states of failed cycles. #1924 review round
				// 2: listed once, after every watch path's cycle, and counted
				// for the heartbeat. #1906: a state file that can't be read is
				// logged, once a cycle, not printed on stderr.
				var heldStates *int
				if states, skipped, lerr := listFailedCycleStates(); lerr != nil {
					logger.Warn("failed cycle state", "err", lerr)
				} else {
					for _, s := range skipped {
						logSkippedState(logger, s)
					}
					retireFailedCycles(ctx, logger, runs, states, unfinished)
					n := states.held(writerID)
					heldStates = &n
				}

				// #615: write one aggregated heartbeat for this writer (best-effort).
				sts := make([]fleet.SourceStatus, 0, len(sources))
				for _, p := range sources {
					sts = append(sts, *statusBySource[p.sourcePath])
				}
				st := fleet.WriterStatus{
					WriterID:         writerID,
					Hostname:         host,
					InstanceID:       instanceID,
					CargoshipVersion: versionpkg.Version,
					ConfigVersion:    configVersion,
					ConfigError:      configError,
					UpdatedAt:        time.Now(),
					Sources:          sts,
				}
				// #1907: the uploads of failed cycles whose states it retired,
				// and the states it holds.
				ids, count := unfinished.forWriter(writerID)
				st.UnfinishedUploads, st.UnfinishedUploadCount, st.FailedCycleStates = ids, count, heldStates
				if !once { // #1612: --once doesn't cycle, so it has no interval
					st.ConfigWarning = intervalWarning
					// For fleet monitor's staleness (StaleThreshold). #1663 review:
					// with a signed config, the operator's scan_interval, not the
					// cycle a local --interval sets.
					if puller != nil {
						if s := running.cfg.ScanInterval; s > 0 {
							st.ScanIntervalSeconds = int64(s / time.Second)
						}
					} else {
						st.CycleIntervalSeconds = int64(effInterval / time.Second)
					}
				}
				hbCtx, hbDone := heartbeatContext(ctx)
				werr := fleet.WriteStatus(hbCtx, sources[0].s3Client, sources[0].bucket, sources[0].prefix, st, sources[0].enc.kmsKeyID)
				cause := context.Cause(hbCtx) // before hbDone, which cancels it
				hbDone()
				if werr != nil {
					logger.Warn("failed to write heartbeat", heartbeatFailure(werr, cause, ctx.Err() != nil)...)
				}
				if firstErr == nil {
					firstErr = leftOut
				}
				return firstErr
			}

			if !once {
				if intervalWarning != "" {
					logger.Warn(intervalWarning)
				}
				logger.Info("ghostship started", "sources", len(sources), "interval", effInterval.String())
			}
			// #1612: a refresh that adopts a new scan_interval changes effInterval.
			err = runLoopEvery(ctx, func() time.Duration { return effInterval }, once, cycle)
			err = ghostshipStopped(logger, caught(), once, err) // #2392
			if once && startupRefusal != nil {
				// #1027: the cycle ran on the last-good config. Fail the run anyway, so
				// cron or whatever runs --once sees that the published config was refused.
				return errors.Join(fmt.Errorf("refused the pulled config, so this cycle ran the last config this writer adopted (version %d): %w",
					running.cfg.Version, startupRefusal), err)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Ghostship config file (fleet mode); backs up each watch_paths entry. It isn't signed or verified: keep it writable only by the agent's owner, or use --config-url")
	cmd.Flags().StringVar(&configURL, "config-url", "", "Pull a signed config from S3 (s3://BUCKET/BASE); reads BASE/fleet/<id>/config.yaml, verified against --public-key")
	cmd.Flags().StringVar(&publicKeyPath, "public-key", "", "PEM ed25519 public key the pulled config must verify against (required with --config-url, and refused without it)")
	cmd.Flags().DurationVar(&interval, "interval", time.Hour,
		"How often to run a backup cycle when the config sets no scan_interval (one below 1m runs every minute); given, it overrides scan_interval, with a warning in the log and the heartbeat")
	cmd.Flags().DurationVar(&minInterval, "min-interval", minScanInterval,
		"The shortest cycle --interval or a config's scan_interval may set (for tests)")
	_ = cmd.Flags().MarkHidden("min-interval")
	cmd.Flags().BoolVar(&once, "once", false, "Run a single cycle and exit (for cron / testing)")
	cmd.Flags().StringVar(&flagWriterID, "writer-id", "", "Writer identity for fleet isolation (writers/<id>/). 'auto' derives a stable per-host id; overrides the config. "+
		"Default: CARGOSHIP_WRITER_ID; an empty --writer-id with it set is refused")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&storageClass, "storage-class", "STANDARD",
		"Default S3 storage class (a config's s3_config.storage_class, then per-source storage_class, override); the config file's storage.default_storage_class, when set, replaces this default")
	// #990: a config's s3_config.kms_key_id / encrypt_manifest set the same.
	cmd.Flags().StringVar(&kmsKeyID, "kms-key-id", "",
		"AWS KMS key ID or ARN: data and manifests stored with SSE-KMS (a config's s3_config.kms_key_id sets it too; the two must agree); default: the config file's storage.kms_key_id")
	cmd.Flags().BoolVar(&encryptMan, "encrypt-manifest", false,
		"Encrypt manifests with KMS envelope encryption (needs a KMS key); a config's encrypt_manifest: true also turns it on")
	addTrustManifestKeyFlag(cmd, &trustKeys) // #2363: the chain each cycle builds on
	// #2430 review 2, R4: refused with --config or --config-url (I1).
	if f := cmd.Flags().Lookup("trust-manifest-key"); f != nil {
		// Review 3's N-a: in lower case after the colon, as the siblings'.
		f.Usage = "With SOURCE_DIR S3_URL: " + strings.ToLower(f.Usage[:1]) + f.Usage[1:] +
			". A config lists trust_manifest_keys instead"
	}
	cmd.Flags().BoolVar(&dropEncryption, "drop-encryption", false,
		"With SOURCE_DIR S3_URL: back up with weaker encryption than the dataset has (no --kms-key-id, or no --encrypt-manifest) by starting a new dataset with a full version; refused without it. A config sets drop_encryption on a watch path instead")
	cmd.Flags().BoolVar(&tagChunks, "tag-chunks", false, tagChunksFlagHelp+"; a config's tag_chunks: true also turns it on") // #1077
	cmd.Flags().IntVar(&shardCount, "shard-count", 10, "Number of shards for parallel uploads (1-100)")
	cmd.Flags().StringVar(&shardStrategy, "shard-strategy", pipeline.ShardStrategyRoundRobin,
		"Shard distribution strategy (round-robin, hash, size, type, directory)")
	cmd.Flags().IntVar(&compression, "compression-level", 0, "Fixed zstd level (1-22); 0 = content-aware per-chunk selection")
	cmd.Flags().BoolVar(&trackDeletes, "track-deletes", false, "Record files deleted since the last backup in the manifest")
	cmd.Flags().BoolVar(&allowEmptySource, "allow-empty-source", false,
		"With SOURCE_DIR S3_URL: back up a source directory that holds no files (refused by default: an unmounted share looks empty). A config sets allow_empty_source on a watch path instead")
	cmd.Flags().IntVar(&maxDeletePercent, "max-delete-percent", manifest.DefaultMaxDeletePercent,
		"With SOURCE_DIR S3_URL: refuse a cycle that records more than this share (1-100) of the previous version's files deleted, "+
			"or that leaves out more than this share of the source's files because they vanished, were replaced or changed while "+
			"it read them; 100 turns these caps off. A config sets max_delete_percent on a watch path instead")
	cmd.Flags().BoolVar(&ignoreBudget, "ignore-budget", false, "Skip the per-writer budget/volume cap check, including the refusal when the budget store can't be loaded (#629, #1078)")
	cmd.Flags().BoolVar(&noManifestCache, "no-manifest-cache", false,
		"Disable the local manifest cache. A write-only writer then has no previous manifest to diff against and re-uploads every file each cycle")
	cmd.Flags().StringVar(&manifestCacheDir, "manifest-cache-dir", "",
		"Directory for the local manifest cache (default ~/.cargoship/manifest-cache); ignored, with a warning, under --no-manifest-cache (#2630)")
	cmd.Flags().StringVar(&baselineDir, "config-baseline-dir", "",
		"With --config-url: directory holding the last signed config this writer adopted, which every pulled config is checked against, and the lock that keeps a second agent for the writer from running; keep it on a local disk (default ~/.cargoship/fleet-baseline)")
	cmd.Flags().BoolVar(&strict, "strict", false,
		"Refuse a config (--config or --config-url) with a key no config field reads, or with a key the agent doesn't implement (include_patterns, min_age or recursive on a watch path, or a legacy-daemon setting), instead of warning about it")
	return cmd
}

// runDefaults are the box-wide sync settings from flags, applied to every source a
// config-driven run backs up (per-source config values may override some).
type runDefaults struct {
	region        string
	storageClass  string
	shardCount    int
	shardStrategy string
	compression   int
	chunkFlags    []string // #1647: the chunk-only flags set; any packs into chunks
	trackDeletes  bool
	tagChunks     bool // #1077: --tag-chunks; a config's tag_chunks also turns it on
	// #990: --kms-key-id and --encrypt-manifest. A config's s3_config.kms_key_id
	// sets the key too (the two must agree), and encrypt_manifest turns it on.
	kmsKeyID        string
	encryptManifest bool
	// #1459: the config file's storage.kms_key_id, used when neither
	// --kms-key-id nor the ghostship config names a key, and the file's
	// settings, whose security.require_encryption refuses a run with no key
	// (nil: no file settings, as in tests that build runDefaults directly).
	fileKMSKeyID string
	settings     *config.FileSettings
}

// fallbackKMSKey is the key a config run stores under when the signed config
// names none (runEncryption): --kms-key-id, else the config file's
// storage.kms_key_id.
func (d runDefaults) fallbackKMSKey() string {
	if k := strings.TrimSpace(d.kmsKeyID); k != "" {
		return k
	}
	return strings.TrimSpace(d.fileKMSKeyID)
}

// runEncryption resolves a config run's encryption from the signed config and
// the flags (#990). The config's s3_config.kms_key_id used to be validated and
// never applied, so fleet data was stored under the bucket's default
// encryption whatever the config said.
func runEncryption(cfg *launch.GhostShipConfig, d runDefaults) (syncEncryption, error) {
	key := strings.TrimSpace(cfg.S3Config.KMSKeyID)
	switch {
	case key == "":
		key = d.kmsKeyID
	case d.kmsKeyID != "" && d.kmsKeyID != key:
		return syncEncryption{}, fmt.Errorf("%w: --kms-key-id %s disagrees with the config's s3_config.kms_key_id %s",
			ErrUsage, d.kmsKeyID, key)
	}
	if key == "" {
		key = d.fileKMSKeyID // #1459: the config file's storage.kms_key_id
	}
	enc := syncEncryption{kmsKeyID: key, encryptManifest: d.encryptManifest || cfg.EncryptManifest}
	if enc.encryptManifest && key == "" {
		return syncEncryption{}, fmt.Errorf("%w: encrypt_manifest needs a KMS key (s3_config.kms_key_id or --kms-key-id)", ErrUsage)
	}
	if d.settings != nil {
		if err := requireEncryption(d.settings, key, "ghostship run"); err != nil {
			return syncEncryption{}, fmt.Errorf("%w, or set s3_config.kms_key_id in the ghostship config", err)
		}
	}
	return enc, nil
}

// sourceClasses are the storage classes sources store in (#2318 review
// round 3).
func sourceClasses(sources []syncRunParams) []string {
	classes := make([]string, 0, len(sources))
	for _, s := range sources {
		classes = append(classes, s.storageClass)
	}
	return classes
}

// buildRunPlan turns a ghostship config into the per-source sync params for the
// daemon loop (#604), pure and S3-free. Writer-id precedence: flagWriterID >
// cfg.WriterID > cfg.ID > CARGOSHIP_WRITER_ID env. flagSet says --writer-id
// was given: given as "" with the variable set, it is refused, whatever the
// config names (#2890 review round 1). Each watch path becomes one
// writer-scoped source under writers/<id>/ at the bucket root. Storage class:
// per-source storage_class, else s3_config.storage_class, else the run default.
// Encryption comes from runEncryption (#990). Returns a warning when
// archival_rules are present (ignored in sync mode). A writer id it can't use
// is a usage error, as on every other path (#1760): it exited 1.
func buildRunPlan(cfg *launch.GhostShipConfig, flagWriterID string, flagSet bool, d runDefaults) (writerID string, sources []syncRunParams, warnings []string, err error) {
	// #2890 review round 1: the switch below never learned --writer-id ""
	// was given, so a config with neither writer_id nor id took the variable.
	if flagSet && flagWriterID == "" {
		if _, err := pipeline.ResolveWriterID("", true); err != nil {
			return "", nil, nil, fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err)
		}
	}
	var from string
	switch {
	case flagWriterID != "":
		from = "--writer-id"
		writerID, err = pipeline.ResolveWriterID(flagWriterID, true)
	case cfg.WriterID != "":
		from = "the config's writer_id"
		writerID, err = pipeline.SanitizeWriterID(cfg.WriterID)
	case cfg.ID != "":
		from = "the config's id"
		writerID, err = pipeline.SanitizeWriterID(cfg.ID)
	default:
		from = "CARGOSHIP_WRITER_ID"
		writerID, err = pipeline.ResolveWriterID("", flagSet) // env, else ""; "" for a --writer-id "" (checked above)
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("%w: invalid %s: %w", ErrUsage, from, err)
	}
	enc, err := runEncryption(cfg, d)
	if err != nil {
		return "", nil, nil, err
	}

	// #2416: the keys the config trusts. --trust-manifest-key is refused with
	// a config (#2430 review I1), so they are the config's alone, in a slice
	// of the plan's own.
	trustKeys := slices.Clone(cfg.TrustManifestKeys)

	prefix := pipeline.WriterPrefix("", writerID)
	for _, wp := range cfg.WatchPaths {
		// #990: s3_config.storage_class is the config's box-wide default. It was
		// validated and never applied.
		sc := d.storageClass
		if cfg.S3Config.StorageClass != "" {
			sc = string(cfg.S3Config.StorageClass)
		}
		if wp.StorageClass != "" {
			sc = wp.StorageClass
		}
		sources = append(sources, syncRunParams{
			bucket:           cfg.S3Config.Bucket,
			prefix:           prefix,
			sourcePath:       wp.Path,
			region:           d.region,
			writerID:         writerID,
			projectID:        writerID, // #629: per-writer cap key
			storageClass:     sc,
			shardCount:       d.shardCount,
			shardStrategy:    d.shardStrategy,
			compressionLevel: d.compression,
			chunkFlags:       d.chunkFlags, // #1647
			trackDeletes:     d.trackDeletes,
			// #1077: opt-in lifecycle tag, from --tag-chunks or the signed config.
			tagChunks: d.tagChunks || cfg.TagChunks,
			trustKeys: trustKeys, // #2363, #2416
			// #710: honour the signed config's per-path exclusions. Previously accepted,
			// validated, and silently ignored — an operator could sign exclusions and the
			// agent would back everything up anyway.
			excludePatterns:   wp.ExcludePatterns,
			followRootSymlink: wp.FollowRootSymlink, // #1359
			allowEmptySource:  wp.AllowEmptySource,  // #1450
			maxDeletePercent:  wp.MaxDeletePercent,  // #1450
			dropEncryption:    wp.DropEncryption,    // #1641
			enc:               enc,                  // #990; attachClients adds the KMS client
		})
	}
	if len(cfg.ArchivalRules) > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d archival_rules present; ignored in sync mode (ghostship run does directory sync, not per-file rule archival)",
			len(cfg.ArchivalRules)))
	}
	return writerID, sources, warnings, nil
}

func hasConfigErrors(issues []launch.ConfigIssue) bool {
	for _, is := range issues {
		if is.Severity == launch.SeverityError {
			return true
		}
	}
	return false
}

// logAdoptedConfig logs what a refresh that adopts next in place of running,
// at runningVersion, says of it: a new version, the scope it widens, and,
// when its bytes changed, its warnings.
func logAdoptedConfig(logger *slog.Logger, running, next *adoptedConfig, runningVersion int) {
	if next.cfg.Version != runningVersion {
		logger.Info("adopted new config", "version", next.cfg.Version, "previous_version", runningVersion, "sources", len(next.sources))
	}
	if widenings := scopeWidenings(running.cfg, next.cfg, next.fallbackKey); len(widenings) > 0 {
		logger.Warn("adopted config that widens scope (allow_scope_expansion=true)", "widenings", strings.Join(widenings, "; "))
	}
	if bytes.Equal(next.raw, running.raw) {
		return
	}
	for _, w := range next.warnings {
		logger.Warn("config warning", "warning", w)
	}
}

// liveHeartbeatTimeout bounds a live agent's heartbeat write: a slow network,
// with the SDK's retries, has that long. stopHeartbeatTimeout bounds it once
// a signal stopped the agent: well inside systemd's 90-second stop timeout,
// after the pipeline's 60 seconds of saves (#2392 review).
const (
	liveHeartbeatTimeout = 2 * time.Minute
	stopHeartbeatTimeout = 10 * time.Second
)

// heartbeatContext is the context a cycle's heartbeat is written on: one of
// its own, that the agent's ctx doesn't cancel. #2392: a signal cancels ctx,
// and the heartbeat of the cycle the signal stopped failed with "context
// canceled", so the fleet's status kept the heartbeat before it, and never
// recorded that cycle's interruption. Its review: a signal during the write
// cancelled it too, and a 10-second cap on every write was short for a slow
// network. The write has liveHeartbeatTimeout, and stopHeartbeatTimeout from
// when ctx is done, before the write or during it. A second signal still
// ends the agent at once.
func heartbeatContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return heartbeatContextWithin(ctx, liveHeartbeatTimeout, stopHeartbeatTimeout)
}

// heartbeatContextWithin is heartbeatContext with its bounds: live, and stop
// from when ctx is done. A ctx already done gives the write the stop bound
// as its deadline.
//
// #2392 review round 2: a bound that ends the write is its context's cause
// (heartbeatBoundError), which the cycle's warning logs. The SDK's error
// says "context canceled" either way, the very symptom #2392 fixed, so an
// operator couldn't tell the stop bound running out from that bug. And
// once the returned cancel has run, ctx's end no longer arms the stop
// timer (released): context.AfterFunc's stop doesn't wait for a function
// that has already started.
func heartbeatContextWithin(ctx context.Context, live, stop time.Duration) (context.Context, context.CancelFunc) {
	stopped := &heartbeatBoundError{bound: stop, stopping: true}
	if ctx.Err() != nil {
		return context.WithTimeoutCause(context.WithoutCancel(ctx), stop, stopped)
	}
	timed, cancelTimed := context.WithTimeoutCause(context.WithoutCancel(ctx), live, &heartbeatBoundError{bound: live})
	hb, cancel := context.WithCancelCause(timed)
	var mu sync.Mutex
	var timer *time.Timer
	released := false
	release := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !released {
			timer = time.AfterFunc(stop, func() { cancel(stopped) })
		}
	})
	return hb, func() {
		release()
		mu.Lock()
		released = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel(nil)
		cancelTimed()
	}
}

// heartbeatBoundError is the cause of a heartbeat write that ran out of a
// bound: the live one, or, once the agent was stopping, the stop one
// (#2392 review round 2). It is a context.DeadlineExceeded.
type heartbeatBoundError struct {
	bound    time.Duration
	stopping bool
}

// Error says which bound the write ran out of.
func (e *heartbeatBoundError) Error() string {
	if e.stopping {
		return fmt.Sprintf("the agent was stopping, and its heartbeat ran out of its %s stop bound", e.bound)
	}
	return fmt.Sprintf("the heartbeat ran out of its %s bound", e.bound)
}

// Unwrap is context.DeadlineExceeded.
func (e *heartbeatBoundError) Unwrap() error { return context.DeadlineExceeded }

// heartbeatFailure is the fields of the warning of a heartbeat write that
// failed with err: whether the agent was stopping, and the cause of the
// write's context, where a bound ended it (heartbeatBoundError), which the
// SDK's "context canceled" doesn't say.
func heartbeatFailure(err, cause error, stopping bool) []any {
	args := []any{"err", err, "stopping", stopping}
	if bound := (*heartbeatBoundError)(nil); errors.As(cause, &bound) {
		args = append(args, "cause", bound.Error())
	}
	return args
}

// ghostshipStopped is the error of a ghostship run that caught sig (nil if
// none) and ended with err (#2392). A --once run the signal stopped, its
// cycle failing with the cancellation (stoppedBySignal), exits 130 or 143,
// as an upload does; it exited 1. One that failed on its own as the signal
// came reports that failure, with a warning, as #2038's review has the other
// commands do. The daemon still exits 0, and logs the signal: a stop is how
// it ends, and systemd counts an exit of 143 as a failed stop unless the
// unit sets SuccessExitStatus=143, where it takes an exit 0, or the death by
// SIGTERM a second signal brings, as clean.
func ghostshipStopped(logger *slog.Logger, sig os.Signal, once bool, err error) error {
	switch {
	case sig == nil:
		return err
	case !once:
		logger.Info("ghostship stopped", "signal", signalName(sig))
		return err
	case stoppedBySignal(sig, err):
		return &ghostshipInterruptedError{InterruptedError: &InterruptedError{Signal: sig}, cause: err}
	case err != nil:
		logger.Warn("a signal arrived as the cycle failed on its own; its error is reported, not an interruption",
			"signal", signalName(sig))
	}
	return err
}

// ghostshipInterruptedError is a `ghostship run --once` whose cycle SIGINT or
// SIGTERM stopped (#2392). It reads as the cycle's error, which says what the
// agent does with the upload, and unwraps to the *InterruptedError, so it
// exits 130 or 143, and to that error.
type ghostshipInterruptedError struct {
	*InterruptedError
	cause error
}

// Error is the cycle's error.
func (e *ghostshipInterruptedError) Error() string { return e.cause.Error() }

// Unwrap returns the *InterruptedError and the cycle's error.
func (e *ghostshipInterruptedError) Unwrap() []error { return []error{e.InterruptedError, e.cause} }

// runLoop runs fn immediately, then (unless once) every interval until the context
// is canceled. When once is true it returns fn's error; in loop mode per-cycle
// errors are handled by fn (logged) and the loop keeps running — an unattended
// backup should survive a transient failure and try again next interval.
// interval must be positive unless once.
func runLoop(ctx context.Context, interval time.Duration, once bool, fn func(context.Context) error) error {
	return runLoopEvery(ctx, func() time.Duration { return interval }, once, fn)
}

// runLoopEvery is runLoop with an interval that can change from one cycle to
// the next (#1612): after each cycle it asks every for the interval, and
// re-arms the timer when it changed, so the next cycle comes that long after
// the one that changed it. A ghostship agent that adopts a config with a new
// scan_interval used to keep the interval it started with until it restarted.
// every must return a positive interval unless once.
func runLoopEvery(ctx context.Context, every func() time.Duration, once bool, fn func(context.Context) error) error {
	err := fn(ctx)
	if once {
		return err
	}
	cur := every()
	t := time.NewTicker(cur)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			_ = fn(ctx)
			if next := every(); next != cur {
				cur = next
				t.Reset(cur)
			}
		}
	}
}

// minScanInterval is the shortest cycle ghostship run takes (#1612 review). A
// pulled config re-arms the timer, so a signed scan_interval of 1ms made every
// agent cycle back to back: a pull, a listing and a heartbeat with no pause,
// which S3 bills and throttles. The hidden --min-interval lowers it for tests.
const minScanInterval = time.Minute

// shortIntervalsEnv is the environment variable the test harness sets to 1
// so the hidden --min-interval of ghostship run and fleet monitor can go
// below a minute (#1663 review). Without it the flag can only raise the
// floor: it was reachable in production, where it switched the floor off.
const shortIntervalsEnv = "CARGOSHIP_TEST_SHORT_INTERVALS"

// checkMinInterval refuses a hidden --min-interval that isn't positive, or
// is below floor outside the test harness (shortIntervalsEnv).
func checkMinInterval(minInterval, floor time.Duration) error {
	if minInterval <= 0 {
		return fmt.Errorf("%w: --min-interval must be positive, got %s", ErrUsage, minInterval)
	}
	if minInterval < floor && os.Getenv(shortIntervalsEnv) != "1" {
		return fmt.Errorf("%w: --min-interval %s is below %s, which only the test harness may set (#1663)",
			ErrUsage, minInterval, floor)
	}
	return nil
}

// cycleInterval is how often ghostship run backs up (#1612): the config's
// scan_interval when --interval isn't given (flagSet), else flag. warning
// says, for the log and the heartbeat, when the config's isn't the one used:
// --interval overrides it; it is negative, which v0.51 ignored, so it is
// ignored still; or it is below minimum, which it is raised to. A positive
// flag below minimum is raised to it too. validate-config and sign-config
// refuse such a scan_interval (validateGhostshipConfig), but an agent may
// already run one, or be deployed with such a --interval, and refusing it at
// startup would leave it nothing to run. Zero means scan_interval isn't set.
func cycleInterval(flag time.Duration, flagSet bool, scan, minimum time.Duration) (every time.Duration, warning string) {
	switch {
	case scan < 0:
		every = max(flag, minimum)
		warning = fmt.Sprintf("the config's scan_interval %s is negative, so it is ignored and a cycle runs every %s "+
			"(--interval); fix it, bump the version and re-sign (#1612)", scan, every)
	case scan == 0:
		every = flag
	case flagSet && scan != flag:
		every = flag
		warning = fmt.Sprintf("--interval %s overrides the config's scan_interval %s; remove --interval for "+
			"the config's to apply (#1612)", flag, scan)
	case flagSet:
		every = flag
	case scan < minimum:
		return minimum, fmt.Sprintf("the config's scan_interval %s is below the minimum, %s, so a cycle runs every %s; "+
			"fix it, bump the version and re-sign (#1612)", scan, minimum, minimum)
	default:
		return scan, ""
	}
	if flag < minimum { // only --interval can be below it now
		every = minimum
		warning = strings.TrimPrefix(warning+"; "+fmt.Sprintf("--interval %s is below the minimum, %s, so a cycle runs every %s (#1612)",
			flag, minimum, minimum), "; ")
	}
	return every, warning
}

// validateGhostshipConfig is launch.ValidateConfig plus the checks of what
// only ghostship run reads, for validate-config and sign-config, where a
// config is checked before it is deployed: a scan_interval below zero
// (#1650), which the agent ignores, or under minScanInterval (#1612 review),
// which it raises. An agent doesn't refuse a config it already runs for
// either (cycleInterval).
func validateGhostshipConfig(cfg *launch.GhostShipConfig) []launch.ConfigIssue {
	issues := launch.ValidateConfig(cfg)
	// #1614: before it is deployed, a watch path must be absolute and clean.
	// An agent checks the path as written for links, so it doesn't refuse
	// one it already runs.
	for i, wp := range cfg.WatchPaths {
		if wp.Path == "" {
			continue // ValidateConfig says so
		}
		if why := watchPathProblem(wp.Path); why != "" {
			issues = append(issues, launch.ConfigIssue{Severity: launch.SeverityError, Field: fmt.Sprintf("watch_paths[%d].path", i),
				Message: fmt.Sprintf("watch path %q %s: give the directory as an absolute, clean path, the form the agent "+
					"pins and compares it in (#1614)", wp.Path, why)})
		}
	}
	switch {
	case cfg.ScanInterval < 0:
		issues = append(issues, launch.ConfigIssue{Severity: launch.SeverityError, Field: "scan_interval",
			Message: fmt.Sprintf("scan_interval must be positive, or left out to cycle on the agent's --interval; "+
				"got %s (#1650)", cfg.ScanInterval)})
	case cfg.ScanInterval > 0 && cfg.ScanInterval < minScanInterval:
		issues = append(issues, launch.ConfigIssue{Severity: launch.SeverityError, Field: "scan_interval",
			Message: fmt.Sprintf("scan_interval must be at least %s, got %s: each cycle pulls the config, lists the "+
				"writer's prefix and writes a heartbeat (#1612)", minScanInterval, cfg.ScanInterval)})
	}
	return issues
}

// watchPathProblem says why p isn't an absolute, clean watch path, or "" when
// it is (#1614). A config is signed on the operator's machine for an agent
// that may run another OS, so both forms are accepted, whatever this one is:
// a POSIX path (/data) and a Windows one (C:\data, \\server\share). Clean
// means no "." or ".." segment, and no empty one: no doubled separator, and
// none at the end but the root's. A ".." after a link resolves from the
// link's target, so /x/link/../secret names a directory other than it reads
// as.
func watchPathProblem(p string) string {
	var rest string
	switch {
	case strings.HasPrefix(p, `\\`):
		rest = p[2:]
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		('a' <= p[0] && p[0] <= 'z' || 'A' <= p[0] && p[0] <= 'Z'):
		rest = p[3:]
	case strings.HasPrefix(p, "/"):
		rest = p[1:]
	default:
		return "isn't absolute"
	}
	if rest == "" {
		return "" // a root
	}
	// Either separator, as the agent's OS may be the other one.
	for _, seg := range strings.Split(strings.ReplaceAll(rest, `\`, "/"), "/") {
		switch seg {
		case ".", "..":
			return `has a "." or ".." segment`
		case "":
			return "has an empty segment (a doubled separator, or one at the end)"
		}
	}
	return ""
}

// ignoredBudgetLoad loads the cost manager a `ghostship run --ignore-budget`
// records each cycle's cost with (#2171). The flag skips the budget check,
// as `sync --ignore-budget` does, not the record: without a manager no cycle
// was recorded, so with a budget store the ledger opened no entry for what
// the agent stored. A cycle still records only into a store that exists
// (runOneSync). With no store it returns no manager and no error: there is
// nothing to record into. A manager that can't be loaded from a store that
// exists, as one that can't be read, is the error, which isn't a refusal
// under the flag: the agent's start warns of it and runs, recording no
// cycle's cost, and a reload logs it for its cycle, which runs unrecorded,
// and loads again at the next (agentBudget.start, agentBudget.reload).
func ignoredBudgetLoad(ctx context.Context) (*cost.Manager, error) {
	mgr, err := loadCostManager(ctx)
	if err == nil {
		return mgr, nil
	}
	if budgetStoreExists() {
		return nil, err
	}
	return nil, nil
}

// logFailedCycle logs what res, the result of a cycle that failed, if any,
// reports beside the failure.
func logFailedCycle(srcLog *slog.Logger, res *syncRunResult) {
	if res == nil {
		return
	}
	if res.ModeWarning != "" {
		// #1854: the cycle's manifest may be stored (#1622), and with it a
		// version that mixes the dataset.
		srcLog.Warn("transfer mode", "warning", res.ModeWarning)
	}
	if res.SnapshotNote != "" {
		// #1965 review N2: the cycle left no state either, so the state
		// directory may be broken.
		srcLog.Warn("parent snapshot", "note", res.SnapshotNote)
	}
	if res.PendingWarning != "" {
		// #1952 review G2: the next cycle may store a second version of the
		// change; the heartbeat carries it too.
		srcLog.Warn("unconfirmed version", "warning", res.PendingWarning)
	}
	if res.PendingNote != "" {
		srcLog.Info("unconfirmed version", "note", res.PendingNote) // #1952
	}
	logPreFloorLook(srcLog, res)
}

// logPreFloorLook logs res's look in the trees where a release before
// v0.58.0 stored uploads that S3 denied (#3167 review), which the heartbeat
// carries too (recordPreFloorLook).
func logPreFloorLook(srcLog *slog.Logger, res *syncRunResult) {
	if res.PreFloorWarning != "" {
		srcLog.Warn("pre-floor look", "warning", res.PreFloorWarning)
	}
}

// recordCycleFailure updates ss, a source's heartbeat entry, after a cycle of
// it that failed with err; res is what the cycle returned with it, if
// anything. The warning is the latest cycle's, as recordCycleResult's is
// (#1889 item 7): a failed cycle kept the one before it, which no longer
// applies. It is the cycle's ModeWarning, since its manifest may be stored
// (#1622), and with it a version that mixes the dataset (#1854), and its
// PendingWarning, of a version the last cycle couldn't confirm it stored and
// this one didn't build on, which the next one may store a second version
// of (#1952 review G2); last_error says why the cycle failed, so the cycle's
// other warnings aren't joined to it.
func recordCycleFailure(ss *fleet.SourceStatus, res *syncRunResult, err error) {
	ss.OK = false
	ss.LastError = err.Error()
	ss.Warning = ""
	ss.Note = "" // #2016 review: the latest cycle's, as the warning is
	ss.PreFloorUnchecked = nil
	if res != nil {
		ss.Warning = joinWarnings(res.ModeWarning, res.PendingWarning)
		recordPreFloorLook(ss, res) // #3167 review: the writer's policy's, whatever failed
	}
}

// recordPreFloorLook records in ss, a source's heartbeat entry, the look in
// the trees where a release before v0.58.0 stored uploads that S3 denied
// res's cycle (#3167 review): it is a warning, with the grant that ends it,
// and the prefixes denied are kept as such, for fleet status --json. It
// stands until the writer's policy grants the listing.
func recordPreFloorLook(ss *fleet.SourceStatus, res *syncRunResult) {
	ss.PreFloorUnchecked = res.PreFloorUnchecked
	ss.Warning = joinWarnings(ss.Warning, res.PreFloorWarning)
}

// recordRepin records in ss, a source's heartbeat entry, after its cycle's
// result, r, the move of its watch path the writer reports (#2712), or nil.
// A link repointed on the box was adopted at the next config with
// allow_scope_expansion, whatever that config widened, and only the agent's
// log at info said so, as a first pin. Every heartbeat reports a move until
// the writer adopts a later config version (carryRepins): one cycle's alone
// was missed by a fleet monitor that sampled another's.
func recordRepin(ss *fleet.SourceStatus, r *fleet.Repin) {
	ss.RepinnedFrom, ss.RepinnedTo, ss.RepinnedAt = "", "", time.Time{}
	if r == nil {
		return
	}
	ss.RepinnedFrom, ss.RepinnedTo, ss.RepinnedAt = r.From, r.To, r.At
	at := r.At.UTC().Format(time.RFC3339)
	w := fmt.Sprintf("the watch path's symbolic link is now pinned to %s, not %s, which it was pinned to before a "+
		"config with allow_scope_expansion dropped the pins (re-pinned at %s, #2712): if the link wasn't meant to "+
		"move, point it back at %s and publish a config version with allow_scope_expansion: true", r.To, r.From, at, r.From)
	if r.NotALink {
		w = fmt.Sprintf("the watch path is now a directory, not a symbolic link to %s, which it was pinned to before a "+
			"config with allow_scope_expansion dropped the pins, and is backed up as one (since %s, #2712): if it "+
			"wasn't meant to change, make it a link to %s again and publish a config version with "+
			"allow_scope_expansion: true, since the writer pinned the directory to itself (#2731)", r.From, at, r.From)
	}
	ss.Warning = joinWarnings(ss.Warning, w+". The writer reports this until it adopts a later config version")
}

// recordCycleResult updates ss, a source's heartbeat entry, after a cycle of
// it that succeeded at now.
func recordCycleResult(ss *fleet.SourceStatus, res *syncRunResult, now time.Time) {
	ss.OK = true
	ss.LastError = ""
	ss.LastSuccess = now
	ss.NoChanges = res.NoChanges
	ss.SyncType = res.SyncType
	ss.DeltaSource = res.DeltaSource
	ss.Warning = res.ParentWarning // #1561
	if res.ScanWarning != "" {     // #1639 review
		if ss.Warning != "" {
			ss.Warning += "; "
		}
		ss.Warning += res.ScanWarning
	}
	ss.Warning = joinWarnings(ss.Warning, res.ModeWarning) // #1854
	ss.Note = res.ParentNote                               // #2016 review: kept beside a warning
	recordPreFloorLook(ss, res)
	if res.Result != nil {
		// #1766: a cycle that left files out stored the rest: amber, a
		// warning beside OK, not red.
		ss.Warning = joinWarnings(ss.Warning, res.Result.SkippedWarning())
		ss.UploadID = res.Result.UploadID
		ss.Files = res.Result.TotalFiles
		ss.Bytes = res.Result.TotalBytes
	}
	// #1561: the version the next cycle builds on, which `cargoship delete`
	// warns about. A dry run changes nothing, so it stays as it was.
	switch {
	case res.Result != nil:
		ss.HeadUploadID = res.Result.UploadID
	case res.NoChanges:
		ss.HeadUploadID = res.PrevUploadID
	}
}

// orphanSnapshotSweepEvery is how often an agent removes the parent
// snapshots no resume state is left for (#1848 item 4).
const orphanSnapshotSweepEvery = 24 * time.Hour

// orphanSnapshotAge is how old such a snapshot is before an agent removes
// it, as `cargoship resume clean` does: a running upload's snapshot is saved
// before its state, which waits for its first stored chunk (#1625).
const orphanSnapshotAge = 24 * time.Hour

// orphanSnapshotSweep is when an agent last removed the parent snapshots no
// resume state is left for (#1848 item 4). Each cycle saves one, the listing
// of the version it builds on (#1773), which stays while the cycle's state
// does and outlives it when the cycle stopped before its first save. Only
// `resume clean` removed such orphans, which an agent doesn't run.
type orphanSnapshotSweep struct{ last time.Time }

// due reports whether a sweep is due at now: at the agent's first cycle,
// then at the first one orphanSnapshotSweepEvery after the last sweep. It
// records a due sweep as done.
func (s *orphanSnapshotSweep) due(now time.Time) bool {
	if !s.last.IsZero() && now.Sub(s.last) < orphanSnapshotSweepEvery {
		return false
	}
	s.last = now
	return true
}

// sweepOrphanedSnapshots removes the parent snapshots no resume state is
// left for, orphanSnapshotAge old, and logs what it did. Resume states are
// left alone: one is an interrupted cycle's, which `cargoship resume`
// continues. #1906: a snapshot it can't remove is logged at warn, as the
// state directory it can't read is; it was printed raw on stderr, outside
// the agent's log. The ones it removed are logged too.
func sweepOrphanedSnapshots(logger *slog.Logger) {
	n, err := resume.CleanupOrphanedParentSnapshots(orphanSnapshotAge)
	var failed []error
	for _, e := range joinedErrors(err) {
		if e == nil {
			continue
		}
		if floor.Refused(e) { // #3166 review round 4: kept, and named by the floor
			logger.Warn("the format floor refused a parent snapshot no resume state is left for, so it is kept", "err", e)
			continue
		}
		failed = append(failed, e)
	}
	if len(failed) > 0 {
		logger.Warn("parent snapshots: couldn't remove those no resume state is left for", "err", errors.Join(failed...))
	}
	if n > 0 {
		logger.Info("removed the parent snapshots no resume state is left for", "removed", n,
			"older_than", orphanSnapshotAge.String())
	}
}

func displayWriterID(id string) string {
	if id == "" {
		return "(single-writer)"
	}
	return id
}
