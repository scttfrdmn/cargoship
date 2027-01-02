## cargoship fleet status

Show the last-known status of every writer in a fleet

### Synopsis

List every writer that has reported under the given fleet prefix, with its
host (HOST), the start of the instance id its agent draws each time it starts
(INSTANCE; --json has the whole instance_id), the cargoship version it runs
(VERSION), the fleet config version it runs (CONFIG, "-" for an agent run
without a versioned config), how long ago it last checked in (AGE), whether it
is healthy (HEALTHY), how many sources it backs up (SOURCES), how many
unfinished uploads its failed cycles left (UNFINISHED, below), and how many
resume states of failed cycles it holds (HELD, below). Upgrade an
agent whose VERSION is behind before re-signing its config with a newer
release. An INSTANCE that changes between runs is a restart; one that flips
between two values is two agents running as one writer (see 'fleet monitor').

A writer is HEALTHY NO when a source failed its last cycle, its heartbeat lists
no sources, its last config pull was refused (a config_error: it runs the last
config it adopted), or its clock ran ahead of S3's (below). LAST ERROR is the
first that applies of: the clock skew, a failing source's error ("source PATH
failed" when it left none), the refused config pull, a source's warning
("warning: ...", for a writer that is still healthy, such as a cycle that left
files out, which 'fleet monitor' alerts on), and a source's note
("note: ..."). A note is a standing condition that needs no action now, such
as a manifest cache entry written before v0.52.0 that records no chain, until
it expires: it never makes a writer HEALTHY NO, and 'fleet monitor' doesn't
warn or alert on it. In --json a source's note is "note", kept beside its
"warning". The table shows what a writer wrote with characters that don't
print dropped; --json has it as written.

AGE is from the earlier of the heartbeat's updated_at, on the writer's clock,
and when S3 stored it, on S3's (#1418). A writer whose clock ran more than 5m
ahead of S3's is HEALTHY NO, with the skew as its LAST ERROR. In --json,
"stored_at" is when S3 stored the heartbeat.

A writer whose AGE is over --threshold (default 2h), or over twice the cycle
its heartbeat reports when that is longer, is stale, as 'fleet monitor' judges
it: HEALTHY "NO (stale)", whatever its last heartbeat says (#2207). In --json,
"stale" is true for it, and false for a writer that checked in on time.

A cycle that fails keeps what it stored, since a writer can't delete, and its
local resume state, which HELD counts: 'cargoship resume' can finish it. The
agent never resumes it. Once a later cycle of the same watch path completes,
or once more than 3 have failed in a row, the agent removes the older states,
but not one saved in the last 15m, as a resume that is running saves it, and
their uploads are UNFINISHED: each has no final manifest, and its objects stay
billed until 'cargoship delete s3://BUCKET/PREFIX/uploads/&lt;id&gt;' removes them.
In --json, "failed_cycle_states" is HELD, "unfinished_upload_count" counts the
UNFINISHED, and "unfinished_uploads" names the newest 100. The agent stops
reporting an upload once nothing is left under it, or it has a final manifest,
checking 25 at its first cycle and daily after (#1907). A writer with no
usable heartbeat reports neither: "-", with neither field in --json.

S3_URL is the prefix the agents' writers/&lt;id&gt;/ prefixes are under, not a
writers/&lt;id&gt;/ sub-prefix itself. For agents run as 'ghostship run SOURCE_DIR
S3_URL' (or 'cargoship sync --writer-id'), that is the S3_URL they back up to.
Agents run with --config-url write their data and heartbeats at the bucket
root, s3://BUCKET/writers/&lt;id&gt;/, so give s3://BUCKET for them (#958). When a
prefix below the bucket root has no writers, the command says so and suggests
the bucket root (on stderr with --json).

A writer with objects under writers/&lt;id&gt;/ but no heartbeat, or one that
doesn't parse or names another writer, is listed after the others as HEALTHY
NO, with the reason, when its newest object was written, and whether it has
finished a backup. A new writer is like this until its first backup ends; see
'fleet monitor' for when it counts as stale. In --json such a writer has
"heartbeat": "missing", "unparseable", or "wrong_writer_id" (with
"heartbeat_writer_id", the writer it names), "last_activity" and
"completed_backup", and no "updated_at". An object under a writer where a
release before v0.58.0 stored its uploads (writers/&lt;id&gt;//uploads/) is named,
as the format floor refuses it, and isn't counted a backup; in --json,
"pre_floor_upload" (#3167). A writer whose last cycle S3 denied the listing
of one key in those trees, or in its rooted twin (/writers/&lt;id&gt;/), has a
warning naming the s3:ListBucket grant it needs and the one statement of the
writer policy v0.58.0 emits that grants it, to add to the writer's policy, and
in --json "pre_floor_unchecked", the prefixes denied.
A writer id is the one its key names, and a key
under writers/ whose id no agent can have (one 'ghostship run --writer-id'
would refuse) is listed so too, as HEALTHY NO, with its id made printable and
why it was refused (#2305). Its heartbeat isn't used. In --json it has
"heartbeat": "invalid_writer_id" and "invalid_writer_id", the reason. These
rows don't change the exit code. A heartbeat that exists but can't be read (a
fleet with a KMS key needs kms:Decrypt on it) is reported after the others,
and the command exits 1.

Examples:
  cargoship fleet status s3://backups/nas
  cargoship fleet status s3://backups/nas --json

```
cargoship fleet status S3_URL [flags]
```

### Options

```
  -h, --help                 help for status
      --json                 Emit the fleet status as JSON
      --profile string       AWS profile for the S3 target (not CPU profiling, which is --cpu-profile)
      --region string        AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --threshold duration   Age since last check-in after which a writer is stale (HEALTHY NO (stale)), or twice the cycle its heartbeat reports when that is longer, as for fleet monitor (default 2h0m0s)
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

