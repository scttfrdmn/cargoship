## cargoship restore

Restore specific files from a CargoShip archive using hash, path, commit, or DVC stage

### Synopsis

Restore targeted files from a CargoShip archive without downloading the whole dataset.

Restoration modes (pick exactly one; --file can repeat):
  --hash        : Restore a single file by its MD5 content hash
  --file        : Restore one or more files by path: the recorded path, a
                  unique path suffix, or a unique file name
  --git-commit  : Restore all files from a specific git commit
  --dvc-stage   : Restore all files produced by a DVC pipeline stage
  --all         : Restore every file in the upload (disaster recovery)

A mode given empty (--file "", --hash "", --git-commit "" or --dvc-stage "")
is a usage error, and nothing is restored or created.

Glacier/Deep Archive support:
  --tier        : Retrieval tier. GLACIER: expedited (1-5 min), standard (3-5 h),
                  bulk (5-12 h). Deep Archive: standard (within 12 h), bulk
                  (within 48 h); it has no expedited tier.
  --wait        : Block until Glacier restoration completes before downloading
  --dry-run     : Show what would be restored (size, cost) without downloading

  Without --wait, a restore whose chunks are still archived requests their
  retrieval, saves a restore job, and exits 75 with nothing restored yet;
  finish it with 'cargoship restore jobs download JOB_ID'.

Budget controls:
  --max-restore-cost : Abort if estimated retrieval cost exceeds this USD limit
                       (above 0; leave it out for no cap)

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so restore
refuses it and writes nothing from it; --trust-plaintext-manifest accepts one
you know is genuine. One written before v0.44.0 gets a warning.

An incremental version whose chain's versions record different source
directories (an upload --incremental --prev-manifest of a parent uploaded from
another directory) is refused: files are matched by their whole path, so a
file a newer version replaced would come back, and an older directory's files
would be written under their whole path. --allow-mixed-roots restores it
anyway. Then a newer version whose source ignores case hides an older
version's file at the same path without case, even one whose own root keeps
case, as /data/dir, uploaded from macOS, hides /Data/dir/x, uploaded from
Linux (#2796): the restore leaves it out without a word, and restore
--version of the older version still finds it. Restore, list and verify name
each directory and its versions. So is
a version a prune compacted from such a chain, whose files aren't all under
the source root its manifest records; restore, list and verify name that root
and a file outside it.

Examples:
  # Restore a file by its MD5 hash
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --hash d8e8fca2dc0f896fd7cb4cb0031ba249

  # Restore specific files by path
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --file data/train.csv --file models/model.pkl

  # Restore all files from a DVC pipeline stage
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage preprocess

  # Restore an ENTIRE upload — disaster recovery. Needs only read access + the
  # decryption key, not the box (or writer id) that produced it.
  cargoship restore s3://my-bucket/prefix/writers/lab-nas-1/uploads/20261201-a1b2c3d4e5f60718 ./out --all

  # Restore from Glacier with standard retrieval tier, wait for completion
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage train --tier standard --wait

  # Dry-run: show estimated cost without restoring
  cargoship restore s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./out \
    --dvc-stage train --dry-run


```
cargoship restore S3_URL OUTPUT_DIR [flags]
```

### Options

```
      --all                          Restore every file recorded in the upload's manifest (disaster recovery); cannot be combined with --hash/--file/--git-commit/--dvc-stage
      --allow-mixed-roots            Restore a version whose chain's versions were uploaded from different source directories, or a prune compacted such a chain: files a newer version replaced come back, and an older directory's files are written under their whole path
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
      --as-of string                 With --dataset-id: restore the newest version made on or before this day (YYYY-MM-DD, in the local time zone)
      --dataset-id string            Restore a version of this dataset (S3_URL is then the bucket/prefix); see 'cargoship dataset list'
      --dry-run                      Show what would be restored without downloading
      --dvc-stage string             Restore all files produced by this DVC pipeline stage
      --file stringArray             File path(s) to restore (repeatable): the recorded path, a unique path suffix, or a unique file name
      --flatten                      Write restored files by basename into the output dir instead of recreating their directory structure
      --git-commit string            Restore all files from this git commit SHA
      --hash string                  MD5 content hash of the file to restore
  -h, --help                         help for restore
      --json                         Output restore statistics as JSON
      --keep-copy stringArray        Of a file one version records under two spellings of its Windows source root, as a v0.51.1 dataset prune could write it, restore the copy recorded as this path and leave the others out. Without it, copies not recorded as the same bytes are refused, naming each copy; of copies of the same bytes, it chooses the copy read. Give the path as recorded or in slash form (c:/data/x.txt), which every shell passes as it is. Repeatable, once for each such file; one that names no such copy is a usage error
      --max-restore-cost float       Abort if the estimated retrieval cost exceeds this USD amount (more than 0; default: no cap)
      --newest-name-wins             When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --no-verify                    Skip restore-time checksum verification (faster, but won't detect corrupted stored data)
      --overwrite                    Replace files that already exist at the destination (by default the restore is refused)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --restore-days int32           Days to keep a Glacier restored copy available (1 or more) (default 7)
      --skip-existing                Keep files that already exist at the destination and restore the rest
      --tier string                  Glacier retrieval tier: expedited (1-5 min; not for DEEP_ARCHIVE), standard (default; 3-5 h, Deep Archive within 12 h), bulk (5-12 h, Deep Archive within 48 h)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
      --version int                  With --dataset-id: the version ordinal to restore (default: latest)
      --wait                         Block until Glacier restoration completes before downloading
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

