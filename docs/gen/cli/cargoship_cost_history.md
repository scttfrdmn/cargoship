## cargoship cost history

Show the recorded per-upload outcome history

### Synopsis

Display the durable per-upload outcome history (metadata only).

This history is opt-in and OFF by default. Enable it with the
CARGOSHIP_UPLOAD_HISTORY environment variable (1, true, or a file path) or the
cost_control.upload_history_location config key. Each successful upload then
appends a metadata-only record — dataset shape, chosen parameters, and measured
outcomes (compression ratio, throughput, cost). No file content, names, or
paths are recorded.

Examples:
  # Show the recorded history
  cargoship cost history

  # As JSON, most recent first
  cargoship cost history --json

```
cargoship cost history [flags]
```

### Options

```
  -h, --help        help for history
      --limit int   Maximum number of records to show (0 = all) (default 20)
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

