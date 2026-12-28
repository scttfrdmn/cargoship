## cargoship cost benchmark-compare

Compare CargoShip costs vs competitors for benchmarking

### Synopsis

Calculate and compare costs for benchmark scenarios.

Models what CargoShip's packing changes against a tool that stores one object
per file:
- Compression, at the --compression-ratio you give it
- Chunking: one PUT per chunk instead of one per file
- The storage class you choose (--storage-class)
- Deduplication, at the --dedup-ratio you give it

The ratios are your inputs, not measurements: measure them on a sample of your
data. Prices are AWS's (the Price List, else CargoShip's built-in table), less
any contract pricing set under cost_control.pricing.

Output format is JSON for easy integration with benchmark scripts. --chart
prints text charts instead, so it can't go with --json (exit 2).

Examples:
  # Compare CargoShip (3:1 compression) vs competitor (no compression)
  cargoship cost benchmark-compare --size-gb 100 --files 10000 \
    --compression-ratio 3.0 --storage-class GLACIER

  # Compare with deduplication
  cargoship cost benchmark-compare --size-gb 100 --files 10000 \
    --compression-ratio 2.0 --dedup-ratio 2.0

  # Competitor cost only
  cargoship cost benchmark-compare --tool s5cmd --size-gb 100 --files 10000


```
cargoship cost benchmark-compare [flags]
```

### Options

```
      --chart                     Display ASCII cost comparison charts
      --compression-ratio float   Compression ratio (e.g., 3.0 for 3:1) (default 1)
      --dedup-ratio float         Deduplication ratio (e.g., 2.0 for 2:1) (default 1)
      --files int                 Number of files (required)
  -h, --help                      help for benchmark-compare
      --size-gb float             Data size in GB (required)
      --storage-class string      Storage class (default "STANDARD")
      --tool string               Tool name (s5cmd, rclone, aws-cli, cargoship)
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

