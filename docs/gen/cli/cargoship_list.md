## cargoship list

List files from a CargoShip upload using the manifest

### Synopsis

Query and display files from a CargoShip upload without downloading archives.

The list command downloads only the upload's manifest (none of its data) from S3
and displays all uploaded files with their locations and metadata.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id. A flag given with the URL must agree with it.

Examples:
  # List all files from an upload
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags
  cargoship list --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # List files matching a pattern
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --pattern "*.log"

  # Verbose output with chunk and shard information
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # One JSON document on stdout, for scripts
  cargoship list s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --json

JSON output (--json):
  stdout is one JSON object; the progress line goes to stderr. Fields:
  upload_id, bucket, prefix, created_at, completed_at (once complete),
  total_files, total_bytes, compressed_bytes, direct, stored_bytes, chunks
  and shards (the whole upload), pattern (with --pattern), and files: the
  listed files, each with path, size, mod_time, chunk_id, shard_id and s3_key.
  direct is true for an upload that stores each file as its own object, not
  compressed; its stored_bytes is the files' size, and a chunked upload's is
  compressed_bytes.

  An incremental version (a sync) is listed as the whole dataset as of that
  version, as restore reads it: the totals, chunks and files include the
  files it reads from earlier versions. Its JSON adds incremental (true),
  version_files and version_bytes (what the version itself stored); shards
  is the version's own.

  mixed_source_roots says how the dataset's files don't share one source
  root, as the warning on stderr does: roots, each with source_path and the
  upload_ids of the versions that record it, newest first; or, for a
  compacted chain, outside_root, with source_path, files and first. It is
  left out when the files share one root.


```
cargoship list [s3://bucket/prefix/uploads/upload-id] [flags]
```

### Options

```
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
  -b, --bucket string                S3 bucket name (or provide S3 URL as argument)
  -h, --help                         help for list
      --json                         Output as JSON
      --pattern string               Filter files by glob pattern, matched against the path relative to the uploaded directory, the full path, or the file name (e.g., '*.log', 'data/*.csv')
  -p, --prefix string                S3 prefix for upload (default: empty)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
  -u, --upload-id string             Upload ID to query (or provide S3 URL as argument)
  -v, --verbose                      Show verbose output with full file details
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
```

