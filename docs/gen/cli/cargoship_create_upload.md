## cargoship create upload

Upload directories to S3 using streaming pipeline

### Synopsis

Upload directories to S3 using the streaming pipeline.

This is the tuning variant of 'cargoship upload' (see "upload vs. create upload"
at https://cargoship.app/guides/upload-vs-create-upload). It provides:
- Progress reporting while it runs
- Parallel uploads across several S3 prefixes (shards)
- No staging copy on local disk (data streams to S3)
- zstd compression
- Chunking and sharding of the files

Each SOURCE_DIR is uploaded as its own upload, with its own upload ID and
manifest, one after another; the first failure stops the run. Unless --workers
is set, worker counts are sized from the first directory. --resume and
--upload-id name a single upload, so they take exactly one SOURCE_DIR.

```
cargoship create upload SOURCE_DIR... [flags]
```

### Examples

```
  # Upload a directory with progress tracking
  cargoship create upload /path/to/data --bucket my-bucket

  # Upload with custom prefix
  cargoship create upload /path/to/data --bucket my-bucket --prefix backups/2025-12-05

  # Two directories: two uploads, each with its own upload ID and manifest
  cargoship create upload /data/run-1 /data/run-2 --bucket my-bucket

  # Quiet mode (no progress display)
  cargoship create upload /path/to/data --bucket my-bucket --quiet

  # JSON progress output (for scripts)
  cargoship create upload /path/to/data --bucket my-bucket --progress-format json
```

### Options

```
      --bucket string                S3 bucket name (required)
      --chunk-size-mb int            Fixed chunk size in MB, 5-5120; 0 sizes chunks adaptively
      --cleanup-on-failure           Automatically delete partial uploads on error (default true)
  -h, --help                         help for upload
      --http2                        Enable HTTP/2 (default true)
      --http2-max-streams int        Max concurrent HTTP/2 streams per connection (default 250)
      --idle-conn-timeout duration   Idle connection timeout; 0 for no limit (default 5m0s)
      --ignore-budget                Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#1249, #1078)
      --kms-key-id string            AWS KMS key ID or ARN: data and manifests stored with SSE-KMS; default: the config file's storage.kms_key_id
      --max-idle-conns int           Max connections per host, open and idle; 0 sets no limit on connections, and Go's 2 idle (default 100)
      --network-profile string       Network tuning profile: default, aggressive, conservative (default "default")
      --no-cleanup                   Disable automatic cleanup on failure (for debugging)
      --prefix string                S3 key prefix (optional)
      --progress-format string       Progress output: tui (a live line, on a terminal), text (a plain line every 5s), json (stdout is one JSON result line per directory; everything else goes to stderr) (default "tui")
      --project string               Project ID the upload's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only
      --quiet                        Disable progress display
      --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --resume                       Resume a previous incomplete upload
      --shards int                   Number of S3 prefix shards for parallel uploads (default 8)
      --skip-existing                On resume, also require a skipped chunk's (or direct-mode file's) stored object to still exist in S3 at its recorded size (HeadObject check)
      --storage-class string         S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.); the config file's storage.default_storage_class, when set, replaces this default (default "STANDARD")
      --upload-id string             Upload ID to resume (default: the newest interrupted upload of SOURCE_DIR under --prefix; an upload of another source is refused)
      --workers int                  Workers per stage (scanner, archiver, uploader) (default 4)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

