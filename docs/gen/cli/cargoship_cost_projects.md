## cargoship cost projects

List all projects with cost records

### Synopsis

List all projects (manifest upload IDs) that have associated cost records.

Projects are identified by their manifest upload IDs (e.g., 20261201-a1b2c3d4e5f60718).
Each upload to S3 creates a unique project that can be tracked separately.

Examples:
  # List all projects
  cargoship cost projects

  # List projects as JSON
  cargoship cost projects --json


```
cargoship cost projects [flags]
```

### Options

```
  -h, --help   help for projects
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

