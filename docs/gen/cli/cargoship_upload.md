## cargoship upload

Upload a directory to S3 as compressed chunks spread over shards

### Synopsis

Upload a directory to S3 as compressed chunks spread over shards (S3 prefixes).

Each upload divides the dataset's chunks among multiple shards for parallel
uploads, providing:
- Intelligent shard distribution (round-robin, hash, size, type, or directory)
- Content-aware zstd compression, with an optional fixed-level override
- Parallel uploads for maximum throughput
- Automatic manifest generation for easy restore
- Progress tracking

Only regular files are stored. A source path that is a symbolic link to a
directory is followed, as find -H does; links inside the tree are skipped.

Shard Count:
  CargoShip automatically selects between 4 and 32 shards when --shard-count is
  0 (the default). If automatic selection fails, it falls back to 8.

Shard Strategies:
  round-robin - Distribute by chunk order (even shards, cheapest; default)
  hash        - Hash of chunk contents (stable across runs)
  size        - Least-loaded shard by bytes (evens out uneven chunk sizes)
  type        - Group chunks by predominant content type
  directory   - Group chunks by common directory prefix

Compression:
  By default CargoShip picks a zstd level per chunk from the content it
  contains — level 1 for already-compressed data, up to level 9 for source
  code. Passing --compression-level overrides that and pins every chunk to one
  level. Note that zstd has only four internal levels, so values map in bands
  (1-2 fastest, 3-5 default, 6-8 better, 9-22 best); the effective setting is
  reported at upload start.

Examples:
  # Upload with defaults (auto shard count, round-robin, content-aware compression)
  cargoship upload /data s3://my-bucket/dataset

  # Upload with custom shard count and strategy
  cargoship upload /data s3://my-bucket/dataset --shard-count 20 --shard-strategy size

  # Pin every chunk to zstd's best tier (disables content-aware selection;
  # any level from 9 to 22 is the same tier)
  cargoship upload /data s3://my-bucket/dataset --compression-level 9

  # Quiet mode (no progress display)
  cargoship upload /data s3://my-bucket/dataset --quiet

  # Machine-readable result: one JSON object on stdout, progress on stderr
  cargoship upload /data s3://my-bucket/dataset --json | jq -r .upload_id

JSON output (--json):
  stdout is one JSON object, printed when the run ends; everything else goes
  to stderr. Fields: upload_id, bucket, prefix (with any writers/&lt;id&gt;/),
  manifest_key, files, bytes and chunks (what this upload's manifest records:
  the changed files only, for an incremental run), direct, storage_class
  (empty with auto_tier), skipped {symlinks, special}, and previous_upload_id
  for an incremental run. sync adds dataset_id and version, and deleted with
  --track-deletes. sync and upload --incremental add sync_type (full or
  incremental) when they have changes, and full_version_reason when they
  store a full version in place of one built on what is stored (upload's,
  in place of a chain with a version held rooted). When there is nothing to
  upload, upload_id is empty,
  unchanged is true, and direct is how the version it follows stores its
  files. When the upload --resume would resume already completed,
  already_completed is true, upload_id and manifest_key are that upload's, and
  files, bytes and chunks are 0: nothing was uploaded. A sync --dry-run sets
  dry_run, with or without changes; files and bytes are the changes it would
  upload, and direct is whether it would store them one object a file. On
  failure the object is {"error", "exit_code", "upload_id" once the run has
  one}, and the exit code is the same as without --json. A command line that
  can't be parsed, as one with an unknown flag or a flag value of the wrong
  type, prints its error on stderr only, and exits 2. A run that left out
  files that vanished, were replaced or changed while they were read stored
  and recorded the rest: its object is the result, with skipped_files [{path,
  reason (vanished, replaced or changed), detail}], error and exit_code 1.
  An upload --resume that found objects at keys a direct upload before
  v0.44.0 stored its files at, which no manifest names, keeps them, and adds
  legacy_kept {objects, bytes, by_class {&lt;class&gt;: {objects, bytes}},
  keys_file}: they stay billed until removed by hand. keys_file is omitted
  when the file of their keys couldn't be written. create upload --resume
  adds the same legacy_kept to its JSON line; sync doesn't resume, so it has
  none.


```
cargoship upload SOURCE_DIR DESTINATION [flags]
```

### Options

```
      --allow-mixed-roots                With --incremental, record a version of another directory than --prev-manifest's upload, or one on a chain that already has two source roots (#1827): the chain then has two source roots, which restore refuses without --allow-mixed-roots, and a file the new version replaced stays in it. A resume applies the flag the upload was run with
      --auto-tier                        Store each chunk (each file, in direct mode) in a class chosen from its files' last access: STANDARD, STANDARD_IA, GLACIER or DEEP_ARCHIVE. Asks for confirmation unless --yes or --tier-max STANDARD_IA; with neither and no terminal to ask on, it refuses (exit 2)
      --check-access                     Report the target bucket's access-control posture before uploading (see the 'access-check' command)
      --compression-level int            Fixed zstd compression level for every chunk (1-22), overriding the per-chunk content-aware selection; 0 is content-aware
      --congestion-control string        TCP congestion control for S3 sockets (Linux): bbr, cubic, or auto (bbr when the kernel allows it, else the kernel default) (default "auto")
      --direct-upload                    Store each file as its own object, without archiving or compression. Unset: chosen automatically for small trees, and an incremental keeps its dataset's mode; --direct-upload=false: never, pack every file into chunks
      --direct-upload-threshold-mb int   Max total size in MB for automatic direct upload; 0 turns automatic direct upload off (default 500)
      --direct-upload-workers int        Worker count for direct upload; 0 means the default (default 256)
      --dvc-auto                         Auto-discover DVC stages from dvc.yaml and annotate each file entry with its stage name; if storing them fails, the upload is kept and it exits 1
      --dvc-output-dir string            Directory to write .dvc files (default: source directory); only with --generate-dvc-files
      --dvc-stage string                 DVC pipeline stage name to extract provenance from (reads dvc.yaml + dvc.lock); before anything is uploaded, a stage dvc.yaml doesn't have exits 2, and a dvc.yaml or dvc.lock that can't be read exits 1
      --enable-dedup                     Enable cross-shard file deduplication: a file whose content another file in the upload has is stored once
      --encrypt-manifest                 Encrypt manifest with KMS envelope encryption (requires --kms-key-id)
      --fail-on string                   With --check-access, abort if the worst finding is at least this severe: none, unknown, warn, critical (warn/critical do NOT trip on checks that couldn't be evaluated — use 'unknown' to also fail when a check was denied) (default "none")
      --force-direct-upload              Force direct upload regardless of thresholds (for benchmarking)
      --force-restart                    Ignore saved state and start fresh upload (bypasses resume detection; not with --resume)
      --frame-size string                Cut compressed chunks into random-access zstd frames every N bytes (e.g. 16MiB, 64MB; at least 64KiB); 0 disables framing (default "16MiB")
      --generate-dvc-files               Generate DVC sidecar .dvc files after upload; if that fails, the upload is kept and it exits 1
      --git-metadata                     Embed Git repository metadata (commit, branch, tag, remote) in the manifest; before anything is uploaded, a source in no git repository with a commit exits 2, and one whose metadata can't be read, or with no git installed, exits 1
  -h, --help                             help for upload
      --ignore-budget                    Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#629, #1078)
      --incremental                      Enable incremental sync: only upload new or changed files
      --json                             Print one JSON result object on stdout when the run ends (progress and logs go to stderr)
      --kms-key-id string                AWS KMS key ID or ARN for encryption (data chunks encrypted with SSE-KMS)
      --max-delete-percent int           With --incremental, refuse a full version stored in place of a version built on a chain with a version held rooted (#2141) that leaves out more than this share (1-100) of the dataset's files. It is also the largest share of the files a run may leave out because they vanished, were replaced or changed while it read them (50 without the flag). 100 turns these caps off (default 50)
      --no-file-checksums                Disable per-file content checksums (faster uploads, but 'verify --deep' can't confirm per-file integrity, and a resume takes a stored file as unchanged on its size and modification time alone)
      --optimization                     Pace each chunk upload with a BBR-fed congestion pacer that backs off on S3 503 SlowDown (--congestion-control picks the algorithm) (default true)
      --prev-manifest string             Path to previous manifest JSON (or .json.gz) for incremental sync
      --project string                   Project ID for cost tracking (e.g. 'dvc_cache' for DVC remotes)
      --prometheus-addr string           Prometheus metrics HTTP address (e.g., localhost:9090); a non-loopback address needs --allow-public-observability
      --quiet                            Disable progress display
  -r, --region string                    AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --resume                           Resume an interrupted upload of this source→destination without prompting (skips already-uploaded chunks)
      --shard-count int                  Shards for parallel uploads: 0 auto-selects 4-32 (falls back to 8), or set 1-32 manually
      --shard-strategy string            Shard distribution strategy (round-robin, hash, size, type, directory) (default "round-robin")
      --storage-class string             S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.) (default "STANDARD")
      --tag stringArray                  Cost-record tag in key=value format, repeatable; has no effect without --project (e.g. --tag dvc_cache=true --tag env=prod)
      --tag-chunks                       Write every chunk and direct-mode object with the tag cargoship-object=chunk that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged)
      --tier-archive-days int            Days since access to consider 'archive' (DEEP_ARCHIVE) (default 180)
      --tier-cold-days int               Days since access to consider 'cold' (GLACIER) (default 90)
      --tier-hot-days int                Days since access to consider 'hot' (STANDARD) (default 30)
      --tier-max string                  Maximum storage tier (STANDARD, STANDARD_IA, GLACIER, DEEP_ARCHIVE) - prevents automatic selection of more restrictive tiers
      --tier-strategy string             Tier chunking strategy (requires --auto-tier):
                                           youngest-file: Conservative strategy - assigns tier based on youngest file per chunk (default)
                                           tier-aware:    Lower cost - groups files by tier before chunking, so more data reaches the colder classes

                                         ⚠️  WARNING: --auto-tier, with either strategy, can store GLACIER/DEEP_ARCHIVE objects; tier-aware puts more data there:
                                           • GLACIER: 90-day minimum storage ($0.0036/GB-month, $0.01/GB retrieval, 3-5hr access)
                                           • DEEP_ARCHIVE: 180-day minimum ($0.00099/GB-month, $0.02/GB retrieval, 12hr access)
                                           • Prices are us-east-1 list prices from CargoShip's built-in table
                                           • Early deletion penalties apply if removed before minimum duration
                                           • Best for long-term archives accessed <1x per year

                                           See: https://github.com/scttfrdmn/cargoship/issues/168 (default "youngest-file")
      --tracing                          Enable distributed tracing
      --tracing-endpoint string          Tracing endpoint URL, with --tracing (required for the otlp exporter)
      --tracing-exporter string          Tracing exporter, with --tracing: stdout, otlp, none (default "stdout")
      --tracing-sample-rate float        Trace sampling rate, with --tracing (0.0-1.0; 1.0 = 100%) (default 1)
      --transporter string               S3 transporter type: basic, optimized, none (staging and adaptive are deprecated aliases of basic) (default "basic")
      --trust-manifest-key key-arn       Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest         Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
      --writer-id string                 Writer identity for fleet isolation: objects go under writers/<id>/. 'auto' derives a stable per-host id; empty = single-writer layout. Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused
  -y, --yes                              Skip confirmation prompts (auto-accept warnings)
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

