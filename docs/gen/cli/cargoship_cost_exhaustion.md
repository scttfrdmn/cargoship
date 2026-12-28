## cargoship cost exhaustion

Predict when budget will be exhausted

### Synopsis

Predict when a budget will be exhausted based on current spending patterns.

Calculates:
- The date a 90-day linear forecast's spend reaches the budget
- Days until exhaustion
- The probability the budget has run out by that date, or by day 90 when the
  forecast stays within it, from the forecast's 95% interval. The forecast
  reaches the budget on that date, so the probability then is at least 50%.
- Budget usage forecast with confidence bounds

Forecasting is experimental: the forecast, and so the probability, assume
spend keeps to the line fitted to its history. Treat them as a rough guide.

Handles edge cases:
- Budget already exhausted (today)
- Budget never exhausts within 90 days
- High/low confidence scenarios

Examples:
  # Predict exhaustion for $1000 budget (global)
  cargoship cost exhaustion --budget 1000

  # Predict for specific project
  cargoship cost exhaustion 20261201-a1b2c3d4e5f60718 --budget 500

  # Include current spending
  cargoship cost exhaustion --budget 1000 --spent 400

  # What if nothing were spent yet (--spent 0 is a spend of 0)
  cargoship cost exhaustion --budget 1000 --spent 0

  # Exhaustion prediction as JSON
  cargoship cost exhaustion --budget 1000 --json


```
cargoship cost exhaustion [PROJECT_ID] --budget AMOUNT [flags]
```

### Options

```
      --budget float   Total budget amount (required)
  -h, --help           help for exhaustion
      --spent float    Amount already spent; 0 is a spend of 0 (not given: the cost records' total, for PROJECT_ID or, with none, this month)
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

