## cargoship ghostship scuttle

Revoke a minted fleet-writer IAM identity (#613)

### Synopsis

Decommission one fleet writer by deleting the IAM identity that
'ghostship init --mint' created for it: its access keys, the attached write-only
policy, and the user. Idempotent — a writer that is already gone is a no-op, and
only the cargoship-managed policy is deleted (any other attached policy is detached
but left intact). It reads the user first, which needs iam:GetUser, and refuses,
deleting nothing, unless IAM stores the user's name as cargoship-writer-&lt;id&gt;
exactly: IAM user names ignore case and writer ids don't, so the user IAM finds
for writer NAS1 may be writer nas1's. Then writer NAS1 has no IAM identity of
its own: with --purge-data its data and config are purged, and writer nas1's
identity is left untouched, with a warning. A policy of NAS1's name exactly,
which a mint before v0.55.0 could leave beside nas1's user, is deleted when no
principal holds it, and named.

With --purge-data it ALSO deletes that writer's S3 data (&lt;base&gt;/writers/&lt;id&gt;/) and
config (&lt;base&gt;/fleet/&lt;id&gt;/config.yaml and its .sig) under the given fleet base —
irreversible, so it requires --yes. Anything else under &lt;base&gt;/fleet/&lt;id&gt;/ is
named and left: a fleet nested at that base, which earlier releases accepted,
keeps its data and configs there. A purge is refused, before anything is
changed, when any object under &lt;base&gt;/writers/&lt;id&gt;/ is under a writers/ or fleet/
directory there, at any depth: a fleet nested at a base under the writer's data
prefix keeps its data and configs there. The refusal names them; the identity
can still be revoked alone, without --purge-data. It is refused the same way
while an upload there has data outside the data prefix, under
/&lt;base&gt;/writers/&lt;id&gt;/uploads/&lt;upload-id&gt;/: a release before v0.44.0 stored an
upload to s3://BUCKET//&lt;base&gt;/writers/&lt;id&gt; there, and a v0.44.0-v0.51.1
resume of one stored its manifest under the data prefix. The refusal names
the root, the objects there, and what to run first: the delete of the
upload when its manifest is its own, not one copied or moved from another
upload ID, and records the prefix with the leading slash, and the root is
one S3 listed and the delete deletes, as it deletes
/&lt;base&gt;/writers/&lt;id&gt;/uploads/&lt;upload-id&gt;/ for /&lt;base&gt;/writers/&lt;id&gt;. That
deletes them too and records that in the budget store. For any other root it
is the scuttle of the root. The base is
required, so one fleet's purge can't reach another's data. Data an agent wrote from a signed
config, at writers/&lt;id&gt;/ in the bucket root, is shared by every fleet with that
writer name; it is reported, not deleted. When a budget store exists, what
S3 confirms the purge deleted closes the accrual ledger's entries of the
writer's uploads, those recorded with no location (before v0.52.0) by upload
ID, booking the rest of a storage class's minimum storage duration for data
deleted before it ends, and warns if that takes or keeps a cost budget over
its limit.

This is the fleet-writer counterpart to 'cargoship scuttle' (which wipes bucket data).

Examples:
  cargoship ghostship scuttle lab-nas-1
  cargoship ghostship scuttle lab-nas-1 --purge-data s3://backups/nas --yes

```
cargoship ghostship scuttle WRITER_ID [flags]
```

### Options

```
  -h, --help                help for scuttle
      --profile string      AWS profile to use (not CPU profiling, which is --cpu-profile)
      --purge-data string   Also delete this writer's S3 data + config under s3://BUCKET/BASE (irreversible; needs --yes)
  -r, --region string       AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --yes                 Confirm the irreversible --purge-data deletion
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

