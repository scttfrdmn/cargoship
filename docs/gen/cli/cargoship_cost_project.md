## cargoship cost project

Show costs for a specific project

### Synopsis

Show detailed cost information for a specific project (manifest upload ID).

Displays:
- Total costs and savings for the project
- Total files and data size uploaded
- Cost breakdown by region and storage class
- First and last upload timestamps
- Average cost per GB

Examples:
  # Show costs for specific project
  cargoship cost project 20261201-a1b2c3d4e5f60718

  # Show project costs for specific period
  cargoship cost project 20261201-a1b2c3d4e5f60718 --period month

  # Project costs as JSON
  cargoship cost project 20261201-a1b2c3d4e5f60718 --json


```
cargoship cost project PROJECT_ID [flags]
```

### Options

```
  -h, --help            help for project
      --period string   Report period (all, today, week, month, last_month) (default "all")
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

