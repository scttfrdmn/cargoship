## cargoship dataset prune

Delete old versions of a dataset, keeping the newest N (garbage collection)

### Synopsis

Reclaim storage by deleting old versions of a dataset, keeping the newest N.

Only objects no kept version still references are removed. Each kept version
whose parent is pruned (the oldest kept version, or the oldest of each branch
when the dataset has forked) is first rewritten self-contained (compaction) so
the pruned versions' manifests can be removed without breaking it; the original
is backed up to a ".pre-compact.bak" object first, and the rewrite is verified
before anything is deleted.

An interrupted upload (one with a partial manifest only) that builds on a
version prune would remove, or names an object it would delete, stops the
prune, in a dry run too: resume it, or delete it, first. So does one whose
partial manifest can't be read; the refusal names the delete that removes it.

When a budget store exists, what S3 confirms it deleted closes the pruned
versions' entries in the accrual ledger, and those of the versions an earlier
prune deleted whose objects it deletes, booking the rest of a storage class's
minimum storage duration for data deleted before it ends. A version whose
objects a kept version still names stays open on what is left, by a listing
made after the prune. If that early deletion takes or keeps a cost budget
over its limit, prune warns; it doesn't refuse.

WARNING: deletion is IRREVERSIBLE. Use --dry-run to preview. A dataset that
holds any version with an encrypted manifest (--encrypt-manifest) isn't
supported, whatever --keep-last would keep; 'dataset versions' marks those
versions in its MANIFEST column. Nor is compacting a mixed chain: one
whose versions, from the kept version back to its full version, were partly
stored as direct uploads and partly packed into chunks
(https://github.com/scttfrdmn/cargoship/issues/1269). A full version's mode
follows the whole source tree's file count and size, unless upload's
--direct-upload, --force-direct-upload, --direct-upload=false or
--direct-upload-threshold-mb 0 chooses it. A flag that only shapes chunks
(--shard-count, --shard-strategy, a --compression-level other than 0,
--enable-dedup, --frame-size) packs a small tree into chunks too: in upload
since v0.51.0, and in a full version of sync or ghostship run since v0.52.0.
Since v0.52.0 an incremental of upload, sync or ghostship run keeps its
dataset's mode, so a dataset's mode changes only at a full version, except that
a file over 5 GiB, which no single object holds, packs an incremental of a
direct dataset into chunks, and upload's four flags above choose an
incremental's mode outright too. Such a prune is refused. A kept range that
starts at a full version compacts nothing, so it prunes whatever mode the older
versions were stored in. A plain upload starts a dataset of its own, so it is
no full version of an upload --incremental chain's dataset; sync --force of the
same directory to the same destination writes one.

A kept version whose chain's versions were uploaded from different source
directories (an upload --incremental --prev-manifest of a parent from another
directory) isn't compacted, so the prune is refused, in a dry run too: the
compacted manifest would merge both into one, with one root. Restore refuses
such a chain, and --allow-mixed-roots compacts it anyway; readers still name
the files outside the root it records, and restore refuses it without the
same flag.

A file that a pruned version holds and no kept version does leaves the backup
with the prune, which names each one, in a dry run too: a file a version
recorded deleted (sync --track-deletes), or one a full version left out. When
every kept version records that its sync doesn't track deletes, the dataset
promises that a file deleted from the source stays in the backup, so a prune
that drops a file no version recorded deleted is refused, in a dry run too;
--allow-dropping-files prunes it anyway. A version written before v0.52.0
records neither, so it only warns.

```
cargoship dataset prune S3_URL --dataset-id ID --keep-last N [flags]
```

### Options

```
      --allow-dropping-files   Prune a dataset whose kept versions don't track deletes even though files that only the pruned versions hold leave the backup
      --allow-mixed-roots      Compact a kept version whose chain's versions were uploaded from different source directories into one manifest (restore then refuses it, and readers warn, without the same flag)
      --dataset-id string      Dataset ID to prune (from 'cargoship dataset list')
      --dry-run                Preview what would be pruned without deleting
      --force                  Skip the confirmation prompt
  -h, --help                   help for prune
      --keep-last int          Keep the newest N versions; delete older ones (required, >= 1)
  -r, --region string          AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

