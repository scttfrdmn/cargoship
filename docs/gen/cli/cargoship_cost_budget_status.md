## cargoship cost budget status

Show budget status for a project

### Synopsis

Display detailed budget status for a specific project.

The cost budget is enforced on its window (see budget set --period): an upload
is refused when the window's projected total would be over the budget with it.
That total is what accrued in the window, the data stored now kept to the
window's end, and the upload. The Window line is the window and what accrued
in it so far. A budget set before windows has none, which is lifetime:
everything accrued since the first record, and the data stored kept a month
ahead or to its minimum storage duration's end, whichever is later.

The volume quota is cumulative: volume counts everything recorded for the
project since its first upload, and never resets. So do the spending figures
below the Window line, which are what each upload recorded. Since v0.57.0 the
gate also counts the uploads in flight against the quota, beside the volume
recorded, until their records count them: the volume section's Reserved line
gives their volume. The reservations are listed under the limit that counts
them: the cost budget, else the volume quota, else a section of their own.

When the gate's reservations can't be read, the budget can't be judged, and
every upload a cost budget or volume quota applies to is refused: the status
says so first, each limit's status is UNKNOWN, --json gives why as
reservations_unreadable, and the command exits 1. A status no limit applies
to has nothing to judge: a project's, when neither its own limits nor the
global ones apply to it, or with --global, when no global limit is set. It
warns that they can't be read, --json still gives why, and it exits 0. One
reservation that can't be counted is listed, with why, and makes each status
UNKNOWN too.

Shows:
- Maximum cost budget and current spending
- Maximum volume quota and current usage
- Remaining budget/quota
- Usage percentages
- Daily burn rates, averaged over the project's recorded history
- Usage projected 30 days ahead at those rates
- Alert status

Examples:
  # Show budget status
  cargoship budget status project1

  # Status as JSON
  cargoship budget status project1 --json

  # Show the org/team-wide budget status
  cargoship budget status --global


```
cargoship cost budget status [project-id] [flags]
```

### Options

```
      --global   Show the org/team-wide budget status instead of a project's
  -h, --help     help for status
      --json     Output as JSON
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices
      --store string                 Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

