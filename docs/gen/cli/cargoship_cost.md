## cargoship cost

Cost management and budget tracking

### Synopsis

Cost management and budget tracking for CargoShip uploads.

The cost command provides cost estimation, budget tracking, and pricing information:
- Estimate costs for planned uploads
- View budget status and spending
- Get current AWS pricing for your region

This replaces the standalone 'cargoship-cost' tool with integrated functionality.

Examples:
  # Estimate cost for uploading 100GB
  cargoship cost estimate --size 100GB --region us-west-2

  # Show budget status
  cargoship cost budget status

  # Get current pricing
  cargoship cost pricing --region us-west-2

  # Generate cost report
  cargoship cost report --period month


```
cargoship cost [flags]
```

### Options

```
  -h, --help            help for cost
      --json            Output as JSON
  -r, --region string   AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices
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

