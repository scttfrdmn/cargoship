## cargoship list

List files from a CargoShip upload using the manifest

### Synopsis

Query and display files from a CargoShip upload without downloading archives.

The list command downloads the lightweight manifest.json.gz file (~30KB) from S3
and displays all uploaded files with their locations and metadata.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id.

Examples:
  # List all files from an upload
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234

  # Using flags
  cargoship list --bucket my-bucket --prefix cargoship --upload-id 20231208-123456-abcd1234

  # List files matching a pattern
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234 --pattern "*.log"

  # Verbose output with chunk and shard information
  cargoship list s3://my-bucket/cargoship/uploads/20231208-123456-abcd1234 --verbose


```
cargoship list [s3://bucket/prefix/uploads/upload-id] [flags]
```

### Options

```
  -b, --bucket string      S3 bucket name (or provide S3 URL as argument)
  -h, --help               help for list
      --pattern string     Filter files by glob pattern (e.g., '*.log')
  -p, --prefix string      S3 prefix for upload (default: empty)
  -r, --region string      AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
  -u, --upload-id string   Upload ID to query (or provide S3 URL as argument)
      --verbose            Show verbose output with full file details
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Set a memory limit for the run. This will slow things down, but will less likely to OOM in certain situations. Avoid this unless you are having memory issues.
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -t, --trace                        Enable trace messages in output
```

