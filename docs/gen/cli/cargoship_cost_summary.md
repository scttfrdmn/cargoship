## cargoship cost summary

Summarize costs by DVC stage or git commit

### Synopsis

Aggregate recorded costs by DVC pipeline stage or git commit.

Requires cost records that were tagged with DVC provenance information
(populated automatically when --dvc-stage is passed to 'cargoship upload').

Examples:
  # Summarise costs for a specific DVC stage
  cargoship cost summary --by-dvc-stage preprocess

  # List all records for a git commit
  cargoship cost summary --git-commit abc1234


```
cargoship cost summary [flags]
```

### Options

```
      --by-dvc-stage string   Aggregate costs for this DVC pipeline stage
      --git-commit string     List costs tagged with this git commit SHA
  -h, --help                  help for summary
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

