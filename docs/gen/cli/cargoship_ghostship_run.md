## cargoship ghostship run

Run an unattended, writer-isolated incremental backup on a schedule

### Synopsis

Continuously back up on an interval using CargoShip's real incremental sync engine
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
writers/&lt;id&gt;/, where 'fleet status' and 'fleet monitor' never look.

With a config file, each entry in 'watch_paths' is backed up as its own source under
one writer prefix (writers/&lt;id&gt;/). 'archival_rules' are ignored in sync mode (they
belong to the legacy per-file model). A config file isn't signed or verified, so
--public-key and --config-baseline-dir, which only --config-url reads, are refused
with it (#2208), and --strict is refused with SOURCE_DIR S3_URL.

A watch path that is a symbolic link, or has one in a directory above it, is
refused unless the config sets 'follow_root_symlink: true' on it. The agent then
backs up the directory the path resolves to, pins it (in the baseline, with
--config-url), and refuses the path once it resolves anywhere else. A SOURCE_DIR
reached through a link is always refused. On Windows a junction or a volume
mount point is a link here too.

With --config-url, the config is PULLED from BASE/fleet/&lt;id&gt;/config.yaml and must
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
  cargoship ghostship run --config-url s3://backups/nas --public-key /etc/cargoship/fleet.pub --writer-id lab-nas-1

```
cargoship ghostship run [SOURCE_DIR S3_URL] [flags]
```

### Options

```
      --allow-empty-source           With SOURCE_DIR S3_URL: back up a source directory that holds no files (refused by default: an unmounted share looks empty). A config sets allow_empty_source on a watch path instead
      --compression-level int        Fixed zstd level (1-22); 0 = content-aware per-chunk selection
      --config string                Ghostship config file (fleet mode); backs up each watch_paths entry. It isn't signed or verified: keep it writable only by the agent's owner, or use --config-url
      --config-baseline-dir string   With --config-url: directory holding the last signed config this writer adopted, which every pulled config is checked against, and the lock that keeps a second agent for the writer from running; keep it on a local disk (default ~/.cargoship/fleet-baseline)
      --config-url string            Pull a signed config from S3 (s3://BUCKET/BASE); reads BASE/fleet/<id>/config.yaml, verified against --public-key
      --drop-encryption              With SOURCE_DIR S3_URL: back up with weaker encryption than the dataset has (no --kms-key-id, or no --encrypt-manifest) by starting a new dataset with a full version; refused without it. A config sets drop_encryption on a watch path instead
      --encrypt-manifest             Encrypt manifests with KMS envelope encryption (needs a KMS key); a config's encrypt_manifest: true also turns it on
  -h, --help                         help for run
      --ignore-budget                Skip the per-writer budget/volume cap check, including the refusal when the budget store can't be loaded (#629, #1078)
      --interval duration            How often to run a backup cycle when the config sets no scan_interval (one below 1m runs every minute); given, it overrides scan_interval, with a warning in the log and the heartbeat (default 1h0m0s)
      --kms-key-id string            AWS KMS key ID or ARN: data and manifests stored with SSE-KMS (a config's s3_config.kms_key_id sets it too; the two must agree); default: the config file's storage.kms_key_id
      --manifest-cache-dir string    Directory for the local manifest cache (default ~/.cargoship/manifest-cache); ignored, with a warning, under --no-manifest-cache (#2630)
      --max-delete-percent int       With SOURCE_DIR S3_URL: refuse a cycle that records more than this share (1-100) of the previous version's files deleted, or that leaves out more than this share of the source's files because they vanished, were replaced or changed while it read them; 100 turns these caps off. A config sets max_delete_percent on a watch path instead (default 50)
      --no-manifest-cache            Disable the local manifest cache. A write-only writer then has no previous manifest to diff against and re-uploads every file each cycle
      --once                         Run a single cycle and exit (for cron / testing)
      --public-key string            PEM ed25519 public key the pulled config must verify against (required with --config-url, and refused without it)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --shard-count int              Number of shards for parallel uploads (1-100) (default 10)
      --shard-strategy string        Shard distribution strategy (round-robin, hash, size, type, directory) (default "round-robin")
      --storage-class string         Default S3 storage class (a config's s3_config.storage_class, then per-source storage_class, override); the config file's storage.default_storage_class, when set, replaces this default (default "STANDARD")
      --strict                       Refuse a config (--config or --config-url) with a key no config field reads, or with a key the agent doesn't implement (include_patterns, min_age or recursive on a watch path, or a legacy-daemon setting), instead of warning about it
      --tag-chunks                   Write every chunk and direct-mode object with the tag cargoship-object=chunk that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged); a config's tag_chunks: true also turns it on
      --track-deletes                Record files deleted since the last backup in the manifest
      --trust-manifest-key key-arn   With SOURCE_DIR S3_URL: trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted. A config lists trust_manifest_keys instead
      --writer-id string             Writer identity for fleet isolation (writers/<id>/). 'auto' derives a stable per-host id; overrides the config. Default: CARGOSHIP_WRITER_ID; an empty --writer-id with it set is refused
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

