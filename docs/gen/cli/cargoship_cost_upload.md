## cargoship cost upload

Show actual cost for a specific upload

### Synopsis

Display actual storage costs for a CargoShip upload.

Query the manifest to calculate real costs based on:
- Actual compressed size stored in S3
- Storage duration (from CreatedAt timestamp)
- Region and storage class
- Compression savings achieved

Name the upload by the URL upload prints, or with --bucket, --prefix and
--upload-id.

Examples:
  # Show cost for specific upload
  cargoship cost upload s3://my-bucket/archives/uploads/20261201-a1b2c3d4e5f60718

  # The same upload, named with flags
  cargoship cost upload --bucket my-bucket --prefix archives --upload-id 20261201-a1b2c3d4e5f60718

  # JSON output
  cargoship cost upload s3://my-bucket/archives/uploads/20261201-a1b2c3d4e5f60718 --json


```
cargoship cost upload [s3://bucket/prefix/uploads/upload-id] [flags]
```

### Options

```
      --bucket string      S3 bucket name (or give the upload's URL)
  -h, --help               help for upload
      --prefix string      S3 prefix of the upload (default: empty, the bucket root)
      --show-savings       Show compression savings (default true)
      --upload-id string   Upload ID (or give the upload's URL)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --json                         Output as JSON
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

