## cargoship scuttle

🚨 NUCLEAR OPTION: Delete every object under a bucket or prefix

### Synopsis

🚨 NUCLEAR OPTION: Delete every object under a bucket or prefix.

The scuttle command is the nuclear option that deletes EVERYTHING it lists:
- every object under the prefix (the whole bucket without --prefix; an empty
  --prefix is refused), whether CargoShip wrote it or not
- that includes every upload's manifests, chunks and shards
- This operation is IRREVERSIBLE and PERMANENT (on a versioned bucket it adds
  delete markers; earlier object versions stay until a lifecycle rule or
  another tool removes them)

This command is named after "scuttling a ship" - deliberately sinking your own vessel.
Use this when:
- Decommissioning a test environment
- Cleaning up after development
- Starting fresh with a new bucket structure
- You're absolutely certain you want to delete EVERYTHING

⚠️  EXTREME DANGER WARNING ⚠️
This command requires TRIPLE confirmation unless --force is used.
All data will be permanently destroyed with no recovery option.

Safety features:
- Requires typing the full bucket name to confirm
- Requires typing "SCUTTLE" to confirm deletion
- Shows detailed preview of what will be deleted
- --dry-run to preview without deleting

While the prefix holds an upload a release before v0.58.0 stored where no
release since reads one (P//uploads/, /P/uploads/, /P//uploads/, or /uploads/
at the bucket root), or S3 denies a listing of those, scuttle refuses, in a
dry run too, and deletes nothing. The refusal names the object and the way
on, or the grant (#3167). So it does while it lists an upload's objects
under a prefix spelled other than canonically (x//y/uploads/, x/./y/uploads/),
and while an upload root it lists holds no manifest of its upload, and that
upload's root in those trees of its prefix or under another spelling of it
(x//y, x/./y, ./x/y or x/y/. for x/y) holds an object, or S3 denies that
listing (#3168): a release before v0.58.0 wrote under whichever spelling it
was given, and the manifest there may name what scuttle would delete. A
spelling with more than one // or /./ isn't looked in.

When a budget store exists, what S3 confirms it deleted closes the accrual
ledger's entries of the uploads under the prefix, booking the rest of a
storage class's minimum storage duration for data deleted before it ends. A
prefix inside an upload's root (&lt;prefix&gt;/uploads/&lt;id&gt;/files/sub/) deletes
part of the upload: scuttle lists the rest of its root after the deletion,
and the entry stays open on what is left there. An entry recorded with no
location, as before v0.52.0, is closed by its upload ID, unless the upload is
also recorded under another location. If that early deletion takes or keeps a
cost budget over its limit, scuttle warns; it doesn't refuse.

Examples:
  # Scuttle all data in a bucket (with triple confirmation)
  cargoship scuttle --bucket my-test-bucket

  # Scuttle only a specific prefix
  cargoship scuttle --bucket my-bucket --prefix test-data/

  # Dry run to see what would be deleted
  cargoship scuttle --bucket my-bucket --dry-run

  # Force scuttle without confirmation (DANGEROUS)
  cargoship scuttle --bucket my-bucket --force


```
cargoship scuttle [flags]
```

### Options

```
  -b, --bucket string   S3 bucket name (required)
      --dry-run         Show what would be deleted without actually deleting
      --force           Skip ALL confirmations (EXTREMELY DANGEROUS)
  -h, --help            help for scuttle
  -p, --prefix string   S3 prefix to delete (left off: the entire bucket; an empty prefix is refused)
  -r, --region string   AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

