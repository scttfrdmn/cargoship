## cargoship cost budget entry reattribute

Make an accrual entry's data another project's by hand, from a time given

### Synopsis

Re-attribute an accrual entry's data by hand: from --at it is the project's
that --to names. The entry is closed then, with no early deletion, and a
continuation of it is opened in that project from then, which keeps the
entry's start and minimum, its upload, location, class and region, what it
stores then, and the rate in force then with its later re-pricings. The two
projects count what the entry counted alone. A delete within the minimum
books the rest of it in the project whose data it is then. It is a dry run
unless --apply is given.

--at is bounded as budget entry close's is, but for an entry budget
reconcile opened at its snapshot and dated before it (an adoption, a move
or an --attribute entry), whose listing saw all it stores, or for the
continuation a re-attribute of one opened, it may be as early as the
entry's start: that moves whose its data was, which the listing doesn't
contradict. --to may name a project with no budget set. It is two saves, the continuation first, on either store, since
on an S3 store the two projects' entries may be in different objects: if
the second fails, both count the data from --at, which errs high, and every
other change of the entry is refused until the same command, run again,
writes the close. That finishes it whatever became of the entry since: where
a later settlement, or a close, took the entry past --at, its close is at
the latest of them, and both projects count the data to then, which errs
high; where another change closed it, there is no close to write. One
re-attribute of an entry is under way at a time: another, begun meanwhile,
is refused.

It settles a reconcile's mixed_projects hold, where an entry's data is
another project's now: that project's next reconcile books it.

```
cargoship cost budget entry reattribute <project-id> [flags]
```

### Examples

```
  cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
    --location s3://my-bucket/backups --class STANDARD --at 2026-11-30 \
    --note "project2 took the dataset over" --apply
```

### Options

```
      --apply             Write the change to the accrual ledger (default: a dry run that writes nothing)
      --at string         When the change takes effect: RFC 3339, or a date at midnight UTC; no later than now
      --class string      The entry's storage class, as S3 lists it (STANDARD, GLACIER_IR, ...)
      --entry string      The entry's ID, in full or the 12 characters a report prints; needed only when more than one open entry matches
  -h, --help              help for reattribute
      --json              Output as JSON
      --location string   The s3://bucket/prefix the entry is recorded under
      --no-location       Name an entry recorded with no location (one adopted from a release before v0.52.0), in place of --location
      --note string       Why the change is made, recorded with it (at most 500 printable characters)
      --to string         The project whose data the entry's is from --at
      --upload string     The upload ID of the entry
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

