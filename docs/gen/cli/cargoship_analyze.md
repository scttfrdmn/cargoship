## cargoship analyze

Analyze existing S3 storage and show potential CargoShip savings

### Synopsis

Analyze an existing S3 bucket and calculate how much CargoShip could save.

This command scans your existing S3 storage, calculates current costs, and shows
potential savings from migrating to CargoShip's chunked format.

Supports AWS S3 and S3-compatible providers (Wasabi, Backblaze B2, MinIO).

AWS costs are priced as estimate prices them: live from the AWS Price List API
(pricing:GetProducts, with --profile's credentials), else from the built-in
price table, named on stderr once per storage class and component with the
reason and the table's date. They are net of the config file's contract pricing
(cost_control.pricing: discounts, price_overrides), with the list price and the
savings beside when it is set; --format json gives each figure's list_cost,
net_cost and savings in its _list_net object, and each price's source in
price_sources. Another provider is priced from CargoShip's built-in flat rates
for it, which contract pricing never changes.

Examples:
  # AWS S3
  cargoship analyze s3://my-bucket
  cargoship analyze s3://my-bucket/data --show-savings
  cargoship analyze s3://my-bucket --format json
  cargoship analyze s3://my-bucket --sampling --sample-size 10000
  cargoship analyze s3://my-bucket --region us-west-2

  # Wasabi
  cargoship analyze s3://my-bucket --provider wasabi --endpoint-url https://s3.wasabisys.com

  # Backblaze B2
  cargoship analyze s3://my-bucket --provider b2 --endpoint-url https://s3.us-west-002.backblazeb2.com

  # MinIO (self-hosted)
  cargoship analyze s3://my-bucket --provider minio --endpoint-url https://minio.example.com

```
cargoship analyze <s3://bucket[/prefix]> [flags]
```

### Options

```
      --endpoint-url string   S3-compatible endpoint URL (for Wasabi, B2, MinIO, etc.)
  -f, --format string         Output format (table, json) (default "table")
  -h, --help                  help for analyze
      --profile string        AWS profile to use (not CPU profiling, which is --cpu-profile)
      --progress              Show progress during bucket scan (default true)
      --provider string       Storage provider (aws, wasabi, b2, minio, custom) (default "aws")
      --region string         AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --sample-size int       Sample size for quick estimates (when --sampling enabled) (default 10000)
      --sampling              Use sampling mode for quick estimates on large buckets
      --show-savings          Show the estimated savings from migrating to CargoShip (default true)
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

