## cargoship info

Display metadata and statistics for a CargoShip upload

### Synopsis

Display comprehensive metadata for a CargoShip upload without downloading data.

The info command downloads only the upload's manifest, none of its data, and displays:
- Upload identification (ID, timestamp, source)
- File statistics (count, size, compression ratio)
- Shard distribution (per-shard statistics)
- Compression settings (algorithm, level, ratio achieved)
- Storage location (bucket, prefix, region)

A direct upload stores each file as its own object, not compressed, so for one
info shows the stored size and object count in place of the compression and
shard statistics.

This is useful for:
- Inspecting upload metadata before downloading
- Verifying upload completed successfully
- Planning selective extractions
- Auditing archived datasets

Examples:
  # Using S3 URL (Issue #98)
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags (backward compatibility)
  cargoship info --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Show detailed per-shard statistics
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # Output as JSON for scripting
  cargoship info s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --json


```
cargoship info [s3://bucket/prefix/uploads/upload-id] [flags]
```

### Options

```
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
  -b, --bucket string                S3 bucket name (or provide S3 URL as argument)
  -h, --help                         help for info
      --json                         Output manifest as JSON for scripting
  -p, --prefix string                S3 prefix for upload (default: empty)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
  -u, --upload-id string             Upload ID to inspect (or provide S3 URL as argument)
  -v, --verbose                      Show detailed per-shard statistics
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

