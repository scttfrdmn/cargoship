## cargoship cost budget entry

Close an accrual entry, or re-attribute it to another project, by hand

### Synopsis

Change an accrual entry by hand, where no budget reconcile run can: close
it, or re-attribute its data to another project, from a time you give. Each
change is recorded as made by hand, with when it was made and a note of
why, so a later reconcile, or anyone reading the ledger, tells it from a
change a listing made.

Each is a dry run unless --apply is given: it says what it would write, and
each project's budget window total before and after, and writes nothing.
The entry is named by its project, upload, location and class, as budget
reconcile reports it; --entry picks one where more than one open entry
matches.

  close        the entry no longer stands for its data from --at: its
               storage is counted to then, and the rest of its class's
               minimum storage duration is booked then as early deletion, as
               S3 bills a delete. It is for data that is gone, or counted by
               another entry, where no reconcile closes it. Data that is
               still listed is adopted again by the next reconcile with
               --adopt, so where the data is another project's, re-attribute
               it instead.
  reattribute  the entry's data is the project's that --to names from --at:
               the entry is closed then, with no early deletion, and a
               continuation of it is opened in that project, which keeps the
               entry's start, so its minimum still counts from the upload,
               and its rate and re-pricings from then. The two projects count
               what the entry counted alone: its own project to --at, the
               other from it. It is two saves, the continuation first; if
               the second fails, both count the data from --at, which errs
               high, until the same command is run again, which finishes it
               whatever became of the entry since.

A change the ledger holds already writes nothing again. Volume quotas count
the legacy records, which keep their project, so they don't change: only
cost moves. With --apply, a change that puts a project over its cost budget
is warned of on stderr, since the budget gate then refuses its uploads.

Examples:
  # What a close by hand would write
  cargoship budget entry close project1 --upload 1a2b3c --location s3://my-bucket/backups \
    --class STANDARD --at 2026-11-30 --note "deleted with the bucket's console"

  # Make an entry's data another project's from 30 November
  cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
    --location s3://my-bucket/backups --class STANDARD --at 2026-11-30 \
    --note "project2 took the dataset over" --apply


```
cargoship cost budget entry [flags]
```

### Options

```
  -h, --help   help for entry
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

