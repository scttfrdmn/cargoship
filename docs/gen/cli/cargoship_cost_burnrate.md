## cargoship cost burnrate

Analyze burn rate with trend detection

### Synopsis

Analyze current and historical burn rates with trend detection.

Provides detailed burn rate metrics:
- Current rates (daily, weekly, monthly)
- Historical statistics (average, min, max, std dev, volatility)
- Trend detection (increasing/decreasing/stable) with strength
- Acceleration rate (change in burn rate per day)
- Predicted future burn rates (30/60/90 days)
- Confidence intervals for predictions

Examples:
  # Analyze burn rate for all projects (global)
  cargoship cost burnrate

  # Analyze burn rate for specific project
  cargoship cost burnrate 20261201-a1b2c3d4e5f60718

  # Analyze last 60 days
  cargoship cost burnrate --days 60

  # Burn rate as JSON
  cargoship cost burnrate --json


```
cargoship cost burnrate [PROJECT_ID] [flags]
```

### Options

```
      --days int   Number of days of historical data to analyze (7-365) (default 90)
  -h, --help       help for burnrate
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

