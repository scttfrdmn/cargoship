## cargoship cost budget

Manage project budgets and volume quotas

### Synopsis

Manage project-specific budgets and volume quotas.

Project budgets allow you to set cost and volume limits per project (manifest upload).
This enables granular cost control where operations can be blocked if they would exceed
EITHER cost budgets OR volume quotas.

Features:
- Set cost budgets per project (e.g., $1000), over a window: a calendar
  month, quarter or year, a fixed span of days, or the budget's lifetime
- Set volume quotas per project (e.g., 500GB), cumulative and never reset
- Separate alert thresholds for cost vs volume
- Hierarchical enforcement (project limits, then global limits)
- Real-time budget status with burn rate tracking

Examples:
  # Show budget status for a project
  cargoship budget status project1

  # Set project budget (cost only)
  cargoship budget set project1 --cost 1000

  # Set project with both cost and volume limits
  cargoship budget set project1 --cost 1000 --volume 500

  # Set project with custom alert thresholds
  cargoship budget set project1 --cost 1000 --volume 500 --cost-alert 0.85 --volume-alert 0.75

  # List all project budgets
  cargoship budget list

  # Remove project budget
  cargoship budget remove project1


```
cargoship cost budget [flags]
```

### Options

```
  -h, --help           help for budget
      --store string   Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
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

