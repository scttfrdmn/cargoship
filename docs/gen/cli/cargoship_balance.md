## cargoship balance

Analyze shard balance for an uploaded dataset

### Synopsis

Analyze and rebalance shard distribution for a CargoShip upload.

This command downloads the manifest for an upload and analyzes the distribution
of files across shards. It identifies imbalanced shards and can automatically
rebalance them by redistributing files.

An upload is considered imbalanced if the largest shard is more than 2x the average
shard size (configurable with --threshold).

Since v0.55.0 balance counts and moves only the upload's own files. A version
dataset prune compacted lists the files of the versions it merged, each in a
shard of the upload that stored it: balance leaves them where they are, and
the analysis says how many (#2659). Before, it took their shard IDs for the
version's own, moved some of them, writing their bytes again under the
version's root and deleting the other upload's chunks it vacated, and never
counted one in a shard past the version's shard count. It refuses, before
reading a chunk or writing anything, a compacted or an incremental version whose
manifest names an object whose key names no upload under its prefix
(uploads/&lt;id&gt;/): it can't tell whether that entry is the version's own or
another version's, and it deletes the chunks it vacates. It tells a compacted
version by the entries of the versions it merged, by what a compaction since
v0.55.0 records in its manifest, and by the backup dataset prune keeps beside
it (manifest.json.gz.pre-compact.bak), which it HEADs for a manifest with such
a key that records no compaction. A HEAD that fails other than as a missing
object's leaves that unknown: the analysis warns and goes on, a dry run says
--execute would be refused, shows no plan, and exits 1, and --execute
refuses, exit 1; --repair and --repair --execute do the same only for a
repair that changes the manifest, and otherwise warn and go on. S3 answers a
HEAD of a missing key with 403 to a caller without s3:ListBucket on the
bucket, so a role that balances such a version needs s3:ListBucket. Every
entry of an upload, or of a full version a sync stored, is its own, whatever
its key.

--execute writes the new chunks in the storage class of the chunks they come
from. It refuses, before writing anything, an upload whose chunks it reads are
in GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier (restore them
first) or in more than one class (an --auto-tier upload). It deletes the chunks
it vacates, and S3 bills deleting a chunk before its class's minimum storage
duration (30 days for STANDARD_IA and ONEZONE_IA, 90 for GLACIER_IR) for the
days remaining: --dry-run estimates that charge, and --execute asks before it
(--yes skips the question; with no terminal to ask on, it refuses, exit 2).

With a budget store, --execute records what it did once the updated manifest
is stored. The new chunks open an accrual entry of their own, named by their
chunk IDs, at the current price, with a fresh minimum storage duration and
the balance's requests. What S3 confirms deleted of the chunks it vacated
closes the entry each was in, booking any early deletion: the upload's own,
or an earlier balance's. It warns when that takes or keeps a cost budget
over its limit, and never refuses. A balance whose manifest isn't stored
records nothing, and budget reconcile counts any new chunks it kept in the
upload's own entry, reported as unattributed.

When --execute fails before the updated manifest is stored, it deletes the
new chunks it wrote, and the previous manifest stays as it was. Each run's
new chunks have keys of their own, so its cleanup can't delete another run's,
and a retry writes new ones. When the manifest's write fails but S3 may still
store it (no answer, a timeout, or a 5xx), or the manifest can't be read back,
the new chunks are kept. A new chunk it keeps, or can't delete, is named in
the error: once the upload's manifest doesn't name it, delete it.

SIGINT (Ctrl-C) or SIGTERM stops --execute too. Before the updated manifest's
write, at the question or while it writes chunks, it deletes the new chunks it
wrote, leaves the manifest as it was, and exits 130 for SIGINT or 143 for
SIGTERM. A signal while the write is in flight reads the manifest back, as a
write with no answer does: when S3 stored it, the balance stands, as below;
when S3 refused the write, or it was never sent, the new chunks are deleted;
otherwise S3 may still store it, so the new chunks are kept and named. Either
way the manifest read back is as it was, and it exits 130 or 143. Once the
manifest is stored, the balance stands: it finishes removing the chunks it
vacated (given up to a minute after the signal), warns that the signal arrived
after the manifest was stored, and exits 0, or 1 when what follows fails. A
signal that arrives as the run fails on its own doesn't make that failure an
interruption: it exits 1 with the run's own error, and says the signal
arrived. A second signal ends it at once, which can leave the new chunks it
wrote, named by nothing, or, once the manifest is stored, the chunks it
vacated.

--execute stores the updated manifest only if it is still the one the run
read (an S3 conditional write), so of two overlapping runs on one upload only
the first to store its manifest succeeds. The other finds the manifest
changed: it deletes the new chunks it wrote and no vacated chunk, leaves the
manifest as the first run stored it, and exits 1, saying another balance
changed the manifest and to run balance again. When another command, such as a
prune of the version or a delete, removed the upload meanwhile, it says so, and
that there is nothing to run again. When the store gave no ETag for the
manifest, there is nothing to condition the write on: it is a plain one, and
balance warns that it can't check for another run.

--repair repairs what a balance of a release from v0.31.0 to v0.51.1 did to
a version prune had compacted (#1940). Such a balance could read a file it
moved from another version's chunk, and store those bytes as the file
(#1930). --repair checks each file such a balance moved, as verify --deep
does, and points each one that holds another version's bytes (MISBALANCED)
back at its original chunk: the chunk of the version that holds it with the
bytes its per-file checksum records or, with none, with its size and mtime
(to the second). Restore then reads its own bytes and header again. With no
checksum, a file is pointed back only when the chunk it was moved into
provably holds another version's bytes: a size other than the file's, or the
bytes of another copy of the file the version lists. A same-size copy stored
in the same second can be another version's once the file's own chunk is
gone, and the moved file may hold its own bytes. That proves what the chunk
it was moved into holds, not that the copy pointed back at is the file's
own, which its size and mtime still pick: with its own chunk gone, a file
stored again at the same size within a second is pointed at another
version's copy, and the version marked, when its content went back to an
older version's, or the chunk it was moved into holds another size. Where
that matters, keep per-file checksums (the default, unless
--no-file-checksums): with them, --repair picks the copy by its bytes. It
writes no data object, and the chunk the file was moved into stays listed,
so prune and delete reclaim it.
A file its content vouches for records its original chunk, so it isn't
checked again. Once each moved file is cleared or repaired, the version is
marked checked, and a second run changes nothing. A file it can neither vouch
for nor repair (an UNRESOLVED or ORDER UNKNOWN file, or a MISBALANCED one it
can't repair) leaves the version unmarked; --accept-unresolved marks it
checked with those recorded as unresolved. A version marked checked isn't
checked again, so the mark also lets dataset prune and delete, which refuse
a version with such files since v0.54.0 (#1940), remove it and the chunks
those files' repair would need, and a balance without --repair rebalance it;
verify --deep reports the files the mark records.

Since v0.54.0, --execute and --dry-run check the upload for such files
first, as dataset prune and delete do (#2450), unless --threshold calls it
balanced, when nothing is moved. Since v0.55.0 neither is one that no move
of a whole file makes less imbalanced, which a balance leaves as it is
(#2658). An upload with a file verify --deep fails (MISBALANCED or
UNRESOLVED) is refused, before anything is written, until
--repair --execute repairs it or marks it checked: a balance deletes the
chunks it vacates, which can hold such a file's own bytes, the ones its
repair reads. One with a file whose order can't be told (ORDER UNKNOWN) is
refused until --accept-unresolved, and then rebalanced with the file still
reported by verify --deep. A dry run shows its plan, and says the balance
would be refused, exit 1, as it does of a copied or moved upload, which
--execute refuses.

--execute, --dry-run and --repair refuse, exit 1, an upload read from its
encrypted manifest whose content records no manifest encryption: CargoShip
seals only a manifest that records it, so another writer stored it (#2463).
Since v0.55.0 --repair of a compacted or an incremental version whose manifest
names an object whose key names no upload under its prefix keeps the shard
statistics the manifest records, and says so, rather than recount them from
the version's own entries, which can't count that object. It moves each file
it repairs in them, out of the shard it was counted in and into the one a
recount counts it in, and prints each move. It still repairs and marks it.

--repair is a dry run unless --execute. --execute stores the repaired
manifest only if it is still the one the run read, removes a pre-#1012 copy
of it, as --execute does, and reads it back to check it. Run on a version
already marked, it removes a pre-#1012 copy a failed run left. It keeps a
copy S3 stored after the manifest, and says why: a release before v0.44.0
may have stored it since, as the only manifest that names its chunks. A dry
run exits 1 when it finds a MISBALANCED or an UNRESOLVED file; --execute
exits 1 when an UNRESOLVED file, or a MISBALANCED one it can't repair, is
left that the version's mark doesn't record. An ORDER UNKNOWN file is a warning, exit 0, as
in verify --deep. --format json reports what it found and did.

Examples:
  # Analyze shard balance only (read-only)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718

  # Show what would be rebalanced without executing
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --dry-run

  # Execute rebalancing (redistributes files across shards)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --execute

  # Check with custom threshold (3x instead of 2x)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --threshold 3.0

  # Output as JSON
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --format json

  # Show what --repair would repair, then repair it (#1940)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --repair
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --repair --execute

```
cargoship balance <s3://bucket/prefix/uploads/upload-id> [flags]
```

### Options

```
      --accept-unresolved   With --repair, mark the version checked although some moved files can be neither vouched for nor repaired, recording them as unresolved; the mark also lets dataset prune and delete remove the version, and balance rebalance it. With --execute or --dry-run, rebalance an upload with moved files whose order can't be told (ORDER UNKNOWN)
      --dry-run             Show rebalancing plan without executing
      --execute             Execute rebalancing (modifies data)
  -f, --format string       Output format (table, json); json reports the analysis, or --repair's report, not --dry-run or --execute (default "table")
  -h, --help                help for balance
      --profile string      AWS profile to use
      --region string       AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --repair              Repair the files a balance before v0.52.0 moved that hold another version's bytes, pointing each back at its original chunk (#1940); a dry run unless --execute
      --tag-chunks          Write every chunk and direct-mode object with the tag cargoship-object=chunk that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged)
      --threshold float     Imbalance threshold: the largest shard over the average (max/avg ratio), 1 or more (default 2)
      --yes                 With --execute, don't ask before deleting chunks younger than their storage class's minimum storage duration, which S3 bills as an early deletion
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

