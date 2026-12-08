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

--at is bounded as budget entry close's is. --to may name a project with no
budget set. On an S3 store the two projects' entries may be in different
objects, so it is two saves, the continuation first: if the second fails,
both count the data from --at, which errs high, and the same command, run
again, writes only the close.

It settles a reconcile's mixed_projects hold, where an entry's data is
another project's now: that project's next reconcile books it.

```
cargoship cost budget entry reattribute <project-id> [flags]
```

### Examples

```
  cargoship budget entry reattribute project1 --to project2 --upload 1a2b3c \
    --location s3://my-bucket/backups --class STANDARD --at 2027-01-31 \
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
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region)
      --store string                 Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

