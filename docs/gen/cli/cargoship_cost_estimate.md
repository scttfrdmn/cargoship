## cargoship cost estimate

Estimate cost for a planned upload

### Synopsis

Estimate storage costs before uploading.

Gives what the data costs each month it is kept (Monthly Cost: storage, and
INTELLIGENT_TIERING's monitoring fee) apart from what its upload costs, once
(One-Time Cost: the requests, and the data transfer in, which is free). First
Month is the two together, which is how the spend recorded after an upload is
figured. A cost budget's gate charges the storage to the end of the budget's
window instead, and the requests once. In --json they are monthly_cost,
one_time_cost and total_cost, each with a _list_net.

Prices them on:
- Data size (uncompressed)
- Storage class (STANDARD, INTELLIGENT_TIERING, GLACIER, etc.)
- Region-specific pricing
- The number of objects stored (--objects): each object is billed its
  requests (one PUT under 16 MiB, else a multipart upload in 64 MiB parts),
  the class's minimum size, GLACIER's and DEEP_ARCHIVE's 40 KB overhead, and
  INTELLIGENT_TIERING's monitoring fee. A direct upload stores one object per
  file, a chunked upload one per chunk. Without --objects the estimate assumes
  one per 100 MiB, and says so.
- Your contract pricing (cost_control.pricing in the config file): each cost
  is net of it, with the list price and the savings beside

Examples:
  # Estimate cost for 100GB upload
  cargoship cost estimate --size 100GB

  # Estimate with specific storage class
  cargoship cost estimate --size 500GB --storage-class GLACIER

  # 10 GB of INTELLIGENT_TIERING in 10,000 files, uploaded direct
  cargoship cost estimate --size 10GB --storage-class INTELLIGENT_TIERING --objects 10000

  # Estimate for different region
  cargoship cost estimate --size 1TB --region eu-west-1


```
cargoship cost estimate [flags]
```

### Options

```
  -h, --help                   help for estimate
      --objects int            Data objects the upload stores: one per file for a direct upload, one per chunk otherwise (0: assume one per 100 MiB)
      --operation string       Operation to estimate: upload, the only one (default "upload")
      --size string            Data size (e.g., 100GB, 500MB, 1TB) (required)
      --storage-class string   Storage class (STANDARD, STANDARD_IA, GLACIER, etc.) (default "STANDARD")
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

