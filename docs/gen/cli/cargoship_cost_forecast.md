## cargoship cost forecast

Generate cost forecasts with ML-based projections

### Synopsis

Generate cost forecasts using multiple forecasting models.

Predicts future costs based on historical spending patterns using:
- Linear regression (best for stable/trending patterns)
- Exponential smoothing (for seasonal patterns)
- Moving average (for smoothing volatility)
- Ensemble model (combines all models)

Displays:
- Predicted costs at 7, 14, 30, 60, 90 days
- Confidence intervals (90%, 95%, 99%)
- Model accuracy metrics (R², MAE, RMSE)
- Daily cost forecasts

Examples:
  # Generate forecast for all projects (global)
  cargoship cost forecast

  # Generate forecast for specific project
  cargoship cost forecast 20261201-a1b2c3d4e5f60718

  # Forecast with specific model
  cargoship cost forecast --model linear

  # Forecast as JSON
  cargoship cost forecast --json


```
cargoship cost forecast [PROJECT_ID] [flags]
```

### Options

```
      --days int       Number of days to forecast (7-90) (default 90)
  -h, --help           help for forecast
      --model string   Forecasting model (linear, exponential, moving_average, ensemble) (default "linear")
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

