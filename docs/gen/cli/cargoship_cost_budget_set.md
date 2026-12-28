## cargoship cost budget set

Set budget and quota for a project

### Synopsis

Set cost budget and/or volume quota for a specific project.

Only the flags you pass change. An existing budget keeps every limit and
alert threshold you leave out; a new budget starts with the defaults below.

Budget values:
- Cost budget in USD (e.g., 1000 = $1000)
- Volume quota in GB (e.g., 500 = 500GB)
- Alert thresholds as percentages (0.0-1.0, e.g., 0.8 = 80%)
- Use 0 for unlimited: --cost 0 or --volume 0 removes that limit and keeps
  the other

Budget windows (--period), in UTC:
- monthly, quarterly or yearly (or annual): the calendar month, quarter or
  year that holds now. A new budget gets monthly
- fixed, with --start and --end: those days, both counted
- lifetime: everything recorded, open-ended. A budget set before windows has
  no window, which is lifetime, and keeps it until you pass --period
Without --period an existing budget keeps its window. The command prints the
window it applied. The cost budget is enforced on it: an upload is refused
when the window's projected total (what accrued in it, the data stored now
kept to its end, and the upload) would be over the budget. The volume quota
is cumulative.

Examples:
  # Set cost budget only
  cargoship budget set project1 --cost 1000

  # Set volume quota only
  cargoship budget set project1 --volume 500

  # Set both cost and volume limits
  cargoship budget set project1 --cost 1000 --volume 500

  # Set with custom alert thresholds
  cargoship budget set project1 --cost 1000 --volume 500 \\
    --cost-alert 0.85 --volume-alert 0.75

  # Raise the cost budget; the volume quota and alert thresholds are kept
  cargoship budget set project1 --cost 2000

  # Remove the volume quota only
  cargoship budget set project1 --volume 0

  # Set unlimited
  cargoship budget set project1 --cost 0 --volume 0

  # Set the org/team-wide budget ceiling (across all projects)
  cargoship budget set --global --cost 10000 --volume 5000

  # A cost budget per calendar quarter
  cargoship budget set project1 --cost 3000 --period quarterly

  # A grant's budget, for its fixed period
  cargoship budget set project1 --cost 50000 --period fixed --start 2026-07-01 --end 2027-06-30

  # Cap everything recorded, open-ended
  cargoship budget set project1 --period lifetime


```
cargoship cost budget set [project-id] [flags]
```

### Options

```
      --cost float           Maximum cost budget in USD (0 = unlimited); unless passed, an existing budget keeps its own
      --cost-alert float     Cost alert threshold (0.0-1.0; 0 = no threshold alert); unless passed, an existing budget keeps its own (default 0.8)
      --end string           Last day of a --period fixed window, counted (YYYY-MM-DD, UTC)
      --global               Set the org/team-wide budget ceiling (across all projects) instead of a per-project budget
  -h, --help                 help for set
      --period string        Budget window: monthly, quarterly, yearly (or annual), fixed (with --start and --end) or lifetime, in UTC; unless passed, an existing budget keeps its own, and a new one gets monthly
      --start string         First day of a --period fixed window (YYYY-MM-DD, UTC)
      --volume float         Maximum volume quota in GB (0 = unlimited); unless passed, an existing budget keeps its own
      --volume-alert float   Volume alert threshold (0.0-1.0; 0 = no threshold alert); unless passed, an existing budget keeps its own (default 0.75)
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
      --store string                 Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

