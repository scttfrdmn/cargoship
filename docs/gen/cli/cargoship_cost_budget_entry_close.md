## cargoship cost budget entry close

Close an accrual entry by hand, from a time given

### Synopsis

Close an accrual entry by hand: from --at, it no longer stands for its data.
Its storage is counted to then, and the rest of its class's minimum storage
duration is booked then as early deletion, as S3 bills a delete, which errs
high where the data wasn't deleted but is counted elsewhere. It is a dry run
unless --apply is given.

--at is no earlier than when the entry was recorded, the last close a
listing made of it, or the accrual its project's digest has settled, and no
later than now. An entry budget reconcile opened at its snapshot and dated
before it (an adoption, a move or an --attribute entry) was recorded at the
snapshot, whose listing saw its data stored: where its data is another
project's, budget entry reattribute moves it from as early as its start.
--note says why, and is recorded with the close.

```
cargoship cost budget entry close <project-id> [flags]
```

### Examples

```
  cargoship budget entry close project1 --upload 1a2b3c --location s3://my-bucket/backups \
    --class STANDARD --at 2026-11-30 --note "deleted with the bucket's console" --apply
```

### Options

```
      --apply             Write the change to the accrual ledger (default: a dry run that writes nothing)
      --at string         When the change takes effect: RFC 3339, or a date at midnight UTC; no later than now
      --class string      The entry's storage class, as S3 lists it (STANDARD, GLACIER_IR, ...)
      --entry string      The entry's ID, in full or the 12 characters a report prints; needed only when more than one open entry matches
  -h, --help              help for close
      --json              Output as JSON
      --location string   The s3://bucket/prefix the entry is recorded under
      --no-location       Name an entry recorded with no location (one adopted from a release before v0.52.0), in place of --location
      --note string       Why the change is made, recorded with it (at most 500 printable characters)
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

