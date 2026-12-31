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

Since v0.57.0 --execute refuses, before it plans anything, a
chunk the manifest names as the upload's own that may be another's: one
outside the upload's own uploads/&lt;id&gt;/; or one whose key the balance reads
it at is in the root of another upload whose manifest is there, or in, or
beside, an upload root nested in the upload's own, or in an upload root
outside it the chunk is read in, that holds what CargoShip writes in an
upload's root (a manifest, a chunk, a file under files/, or, outside, a
multipart upload, or an object at a key no CargoShip run writes), as an
upload still storing there does before it saves its manifest. What such a
root outside holds of what a run writes there, a chunk exactly as a run
names one (shard-N/chunk-M or shard-N/chunk-rebalance-M, N and M without
leading zeros, .tar.zst or .tar), or a multipart upload of a balance's
chunk, may instead be this upload's own leftovers, from a balance that
failed before #1781, or the chunks a balance since v0.57.0 vacated there and
kept, which can't be told from another upload's under the same ID. The
refusal names every one, with the command that checks it, and the keys there
this upload reads, to keep. It says to keep each chunk too: another upload,
or a dataset's compacted version, may still name one a balance vacated
(#2781), so such an upload isn't balanced while they are there. For a
multipart upload, it says how to tell it is a leftover, and to leave them
all if any isn't, or you can't tell; only then does it give the command that
aborts each, by its exact key and upload ID, which removes no stored object
(#3079). A file under files/ or a manifest there, or a multipart upload of
one or of an upload's chunk, which no balance writes, is another upload's,
and refuses it outright, even where the manifest reads a chunk, as no
CargoShip manifest does. So does a multipart upload open at a key the
manifest reads a chunk at, and an object or a multipart upload at any other
key, or whose key or upload ID holds a control character or isn't UTF-8,
which the refusal shows escaped, with no command (#3079): the refusal names
the first ten of those, and gives no command that removes them. A multipart
upload elsewhere counts as an object at its key does. The key a chunk is
read at is its own when S3 lists it there; otherwise it is each other key a
balance may read it at (its pre-#1012 twin under PREFIX//, or its key before
#1637), and each is checked. --execute checks again, before it writes
anything, any other key S3 then gives a chunk at, listing afresh where it
is, and refuses as the check before the plan does. To tell, it lists the
upload's roots and each root a chunk may be read in (s3:ListBucket, and
s3:ListBucketMultipartUploads for a root outside the upload's), and refuses
when it can't, naming the prefixes to allow (#3010). --dry-run makes the
same check, a listing that fails included, before it plans, and plans all
the same: it shows its plan, then says --execute would be REFUSED, and why,
and exits 1. A manifest rewritten
by anyone who may write under the prefix can name another dataset's chunk,
which a balance moved into the upload and deleted, exit 0. No flag gets past
it. Just before --execute deletes the chunks it vacated, it keeps, naming
each, any outside the upload's own roots, as one it read at its key before
#1637 is, which another upload or a dataset's compacted version may store
there, and any in, or beside, an upload root nested in them that holds what
CargoShip writes in one (#2877); and all of them when it can't list those
roots. The rebalanced manifest names none of them, so no later balance
deletes them: check each, as the warning says, and remove it by hand.

The check can't see three things (#3079). The first is a manifest planted
under the upload's ID that names exactly the chunks an upload still storing
in a root outside has written there, until that upload stores anything else
there. The second is something stored where a chunk is read after the check
lists that root. The third is an upload root nested in the upload's own that
is beside a read key only once path.Join cleans it, if that root appears
after the plan. None of them lets it delete another upload's chunk unseen,
but the rebalanced manifest can then name another dataset's files. So before
--execute, check that the manifest is genuine: aws s3api head-object on it
shows when it was last written, and CloudTrail's PutObject events for its key
show who wrote it, which should be your own upload, sync or balance. Make
sure nothing else writes under the upload's root while it runs, or under the
bucket root's uploads/&lt;id&gt;/ for an upload under the prefix uploads. Run
--dry-run first.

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
it deletes nothing. A new chunk it keeps, or can't delete, is named in the
error. Don't delete one by hand: the manifest S3 may yet store names it.
Whichever way that write goes, chunks are left that no manifest names, and
billed: the chunks the run vacated that no other upload names, if S3 stores
it, or its new chunks, if it doesn't. The error gives the count and bytes of
each. When the write was conditional on the manifest the run read, run
balance --execute again to rebalance the upload from the manifest stored
then; it deletes neither. When it wasn't, as S3 gave no ETag for that
manifest, the write may still land and replace the manifest a run again
stores, which then names chunks that run deleted, so the error says to wait
first, until nothing under the upload's root has been written for 15
minutes.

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
manifest, there is nothing to condition the write on, so a balance that moves
files is refused before anything is written, exit 1, as its dry run says.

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

Since v0.55.0, --execute, --dry-run and --repair also judge the upload's
version chain as a read of it does, and as sync judges the chain it builds
on, by how its manifests and data are stored, before anything is planned or
written (https://github.com/scttfrdmn/cargoship/issues/2614): a plaintext
manifest of data under a KMS key must be stored under that key, as
CargoShip has stored one since v0.44.0. --execute and --repair --execute
refuse one that isn't, exit 1, with nothing changed: someone who may write
to the bucket but not use the key may have stored it, with its encryption
left out, to have balance rewrite the upload's chunks outside KMS and delete
the ones under the key. A dry run shows its plan, or its report, and says
the run would be refused, exit 1. --trust-plaintext-manifest takes such a
manifest as genuine, as readers read it with that flag, for reading only,
and --trust-manifest-key trusts a change of key, as readers do. A flag's
effect is per run: a run it lets a manifest through stores what it writes
of it (the rebalanced or repaired manifest) as that manifest is stored, so a
read without the flag refuses it after as before (refused, exit 1, where S3
reports no encryption for that manifest, which a dry run says too), and --execute refuses an
upload whose data is stored under a KMS key when --trust-plaintext-manifest
let its manifest through, as it would write its new chunks as the bucket
stores objects by default. So does --execute such a run when that default is
SSE-KMS or DSSE-KMS and the manifest isn't stored with it under its key: its
new chunks would be under the key and its manifest outside it, which every
read after, and balance without the flag, refuses. It reads the default then
(s3:GetEncryptionConfiguration), and a dry run says --execute would refuse,
exit 1. A run the flag lets nothing through is as one without it. A version the upload builds on that a release before v0.44.0
stored under /PREFIX/uploads/ is read there, as sync reads it; one that
isn't there, or isn't a manifest the chain can use (its bytes, read in
full, aren't one, or it records another upload or dataset), is refused, as
sync refuses it, and no flag gets past that: store that version's manifest
again, or write a full version (sync --force). Anything else that stops a
read of one, as when S3 or KMS refuses or throttles it, or its response is
cut short, where it is stored now or where a release before v0.44.0 stored
it, is no refusal: the run fails with that error, exit 1, a dry run too. So does a failed HEAD of how its data, or
a manifest a trust flag let through, is stored, where nothing is refused; a
HEAD of its data S3 denies is judged by the key its manifest records, as a
read judges it. This costs a GET of each manifest the version builds on, and
a HEAD or two of each version's data.

Since v0.55.0, --execute also judges each chunk it moves files out of, by
the HEAD that reads its storage class before anything is written, and
refuses, exit 1, with nothing changed, one stored under a KMS key its new
chunks wouldn't be stored under: it writes them as the bucket stores objects
by default, which it reads then (s3:GetEncryptionConfiguration), and
resolves a key that default names by an alias, or the AWS managed key aws/s3
it stands for when it names none, with kms:DescribeKey, once a run, to
compare. The guard judges an upload by a few of its objects, and an upload
whose first chunks are outside KMS and the rest under a key, as a resume
before v0.51.0 that added the key left one, had the rest rewritten outside
the key. A dry run says --execute would refuse, and exits 1. One that can't
tell, as when S3 fails a read or the role may not make it, says the storage
class is unknown, and why, which --execute would fail on, and goes on: it
says every refusal it found, exit 1 for any. A signal interrupts a dry run,
exit 130 or 143, as it does --execute.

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
      --accept-unresolved            With --repair, mark the version checked although some moved files can be neither vouched for nor repaired, recording them as unresolved; the mark also lets dataset prune and delete remove the version, and balance rebalance it. With --execute or --dry-run, rebalance an upload with moved files whose order can't be told (ORDER UNKNOWN)
      --dry-run                      Show rebalancing plan without executing
      --execute                      Execute rebalancing (modifies data)
  -f, --format string                Output format (table, json); json reports the analysis, or --repair's report, not --dry-run or --execute (default "table")
  -h, --help                         help for balance
      --profile string               AWS profile to use (not CPU profiling, which is --cpu-profile)
      --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --repair                       Repair the files a balance before v0.52.0 moved that hold another version's bytes, pointing each back at its original chunk (#1940); a dry run unless --execute
      --tag-chunks                   Write every chunk and direct-mode object with the tag cargoship-object=chunk that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged)
      --threshold float              Imbalance threshold: the largest shard over the average (max/avg ratio), 1 or more (default 2)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
      --yes                          With --execute, don't ask before deleting chunks younger than their storage class's minimum storage duration, which S3 bills as an early deletion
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

