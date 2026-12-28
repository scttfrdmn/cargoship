## cargoship estimate

Estimate AWS costs for archiving data

### Synopsis

Estimate the cost of archiving data to AWS S3.

This command analyzes the specified directory and provides detailed cost estimates
for different storage classes, including storage, transfer, and request costs.

The headline totals are priced in --storage-class (default STANDARD, upload's
default); the table beside them prices the same data in every class. Sizes are
the uncompressed size of the files: compression is not modelled, so the stored
size, and the bill, is usually lower.

The request cost and the duration are for the objects upload, with its
defaults, would store: the chunks it packs the files into, each one PUT under
16 MiB, else a multipart upload of 64 MiB parts; or, for a small tree it
stores direct, the files, one PUT each.

--storage-class takes STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING,
GLACIER_IR, GLACIER or DEEP_ARCHIVE, in any case, with "-" for "_"
(deep-archive). Any other class is a usage error.

INTELLIGENT_TIERING is priced at its Frequent Access tier, STANDARD's price,
the most it costs: objects S3 moves to its colder tiers cost less. Its
monitoring fee, $0.0025 per 1,000 objects of 128 KB or more a month, is in
--show-comparison only, charged on each file and chunk of that size, from the
scan's sizes.

Prices come from the AWS Price List API (pricing:GetProducts) by default, as
the budget gate's do. --offline-pricing uses the built-in price table instead,
for a run without AWS credentials or network. A price the API doesn't give
(GLACIER's and DEEP_ARCHIVE's GETs, restores, the INTELLIGENT_TIERING
monitoring fee) is priced from the table either way. Each price from the table
is named on stderr, once per storage class and component (storage, requests,
...), with the reason and the date the table was last checked; --format json gives each price's source in
price_sources. --real-time-pricing is deprecated: it is the default.

Costs are net of the config file's contract pricing (cost_control.pricing:
discounts and price_overrides), as the budget gate prices them, with the list
price and the savings beside; --format json gives each total's list_cost,
net_cost and savings in its _list_net object.

--show-comparison compares a naive upload (one object per file) with CargoShip,
stored the way upload would store the tree with its defaults. upload stores a
small tree direct, one object per file, so for one it reports no savings, and
what packing it into chunks with --direct-upload=false would cost. With
--format json, upload_mode is "direct" or "chunked"; for "direct",
chunked_upload_cost is the direct upload's cost and packed_upload_cost the
chunked one.

Examples:
  cargoship estimate ./research-data
  cargoship estimate /data --storage-class glacier --format json
  cargoship estimate /data --storage-class deep-archive
  cargoship estimate . --show-recommendations --region us-west-2
  cargoship estimate ./data --offline-pricing

```
cargoship estimate <path> [flags]
```

### Options

```
      --bandwidth float            Network bandwidth in MB/s for the upload-time estimate (0 = not set: the estimate assumes 5 MB/s)
  -f, --format string              Output format (table, json) (default "table")
  -h, --help                       help for estimate
      --max-prefixes int           Cap on the prefix count the parallel upload analysis recommends (0 = no cap)
      --offline-pricing            Price from the built-in table, without calling the AWS Price List API (no credentials needed)
      --region string              AWS region for cost calculation (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1)
      --show-comparison            Show cost comparison: naive upload vs CargoShip, as upload would store the tree (chunks, or one object per file for a small tree)
      --show-parallel              Show parallel upload optimization recommendations (default true)
      --show-recommendations       Show cost optimization recommendations (default true)
      --show-upload-optimization   Show intelligent upload sizing recommendations (default true)
  -s, --storage-class string       Storage class the headline totals are priced in (STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER_IR, GLACIER, DEEP_ARCHIVE) (default "STANDARD")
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

