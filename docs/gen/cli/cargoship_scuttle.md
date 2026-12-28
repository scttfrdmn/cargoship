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

A direct upload before v0.52.0 to a prefix with an interior // or a . or ..
segment (s3://b/x//y) stored its files under the prefix with those collapsed
(x/y/uploads/&lt;id&gt;/files/), which isn't under the prefix scuttle deletes.
Scuttle doesn't delete them, since that prefix holds the uploads stored there
too. Before it asks to confirm, and in its summary ("Left stored"), it names
each such upload's root there, what it holds, and the scuttle of that root
that deletes it. Run that first: the upload's manifest under the prefix is
what names those files, and once scuttle deletes it, nothing does. A root
that holds an object named like a manifest of the upload stored at the
collapsed prefix may hold that upload's objects, so scuttle names no command
for it, and says they may be that upload's.

A release before v0.44.0 kept the slash after the bucket: it stored an
upload to s3://b//p under /p/uploads/&lt;id&gt;/, its sync of s3://b//p/ under
/p//uploads/&lt;id&gt;/, and a direct upload's files for s3://b//x//y under
/x/y/uploads/&lt;id&gt;/. A v0.44.0-v0.51.1 resume of one stored its manifest under
the prefix (p/uploads/&lt;id&gt;/) and left data in that root, which isn't under
it. While such a root of an upload under the prefix holds objects, scuttle
refuses, in a dry run too, and deletes nothing. It names the root, the
objects there and what to run first. That is the delete of the upload when
its manifest is its own, not one copied or moved from another upload ID,
and records /p, and the root is one S3 listed and the delete deletes:
/p/uploads/&lt;id&gt;/ for /p, /p//uploads/&lt;id&gt;/ for /p/, and /x//y/uploads/&lt;id&gt;/
and /x/y/uploads/&lt;id&gt;/ for /x//y. The delete deletes them too and records
that in the budget store. For any other root it is the scuttle of the root.
An upload is judged by the manifest restore reads, an encrypted one
decrypted with your own KMS access, or by an
interrupted upload's partial manifest; one copied or moved from another
upload ID by the prefix and keys it records. When that can't be read, it
refuses while such a root holds objects or its listing fails, and names the
grant that would tell: s3:ListBucket on /p/uploads/, or kms:Decrypt on the
manifest's key when KMS denied it.

When a budget store exists, what S3 confirms it deleted closes the accrual
ledger's entries of the uploads under the prefix, booking the rest of a
storage class's minimum storage duration for data deleted before it ends. A
prefix inside an upload's root (&lt;prefix&gt;/uploads/&lt;id&gt;/files/sub/) deletes
part of the upload: scuttle lists the rest of its root after the deletion,
and the entry stays open on what is left there. So it does on what an
upload's rooted root (/p/uploads/&lt;id&gt;/) holds when another upload's manifest
there names each object at the size the listing shows: whose they are can't
be told, so scuttle deletes none of them and lists them as not deleted. An
entry recorded with no location, as before v0.52.0, is closed by its upload
ID, unless the upload is also recorded under another location. If that early
deletion takes or keeps a cost budget over its limit, scuttle warns; it
doesn't refuse. An upload's files it leaves under the collapsed prefix keep
its entry open on them, and a "budget reconcile --apply" keeps it open while
their root there holds objects. Scuttle their root first, and this scuttle
closes the entry itself. A scuttle of the root after this one records its
deletion under the collapsed prefix, not the upload's location, so a "budget
reconcile --location" of the upload's location after it closes the entry.
Every object left in that root counts on the entry, in files/ or not,
whatever manifest is there or the upload's manifest records: a name is no
proof of whose an object is, so the entry errs high where they are another
upload's, never low. An upload whose root there can't be listed after the
deletion is left out of the record, with a warning.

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

