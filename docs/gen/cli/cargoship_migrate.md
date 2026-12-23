## cargoship migrate

Convert a single tar.zst archive in S3 into a sharded CargoShip upload

### Synopsis

Download a traditional tar.zst archive from S3 and re-upload its files
as a CargoShip upload: compressed chunks spread over shards (S3 prefixes),
with a manifest.

The migrate command:
1. Downloads the traditional archive from S3
2. Extracts files to a temporary location, and stops once the 4 KiB blocks
   its files take pass 90% of the free space there (an archive's size says
   nothing of what it decodes to). On ext2, ext3 and ext4, which have a
   fixed number of inodes, and on a type migrate doesn't know that reports
   some free, it also stops once the files, directories and symlinks it
   creates pass 90% of the free inodes there; on ext2, ext3 and ext4 with
   none free, it refuses. Elsewhere (XFS, btrfs, ZFS, APFS, HFS+, NTFS),
   and on a type it doesn't know, each file, directory, symlink and hard
   link counts at least a block. It may refuse on a filesystem that stores
   tiny files inline (btrfs, ZFS); point --temp-dir elsewhere. It counts
   4 KiB blocks; a filesystem with larger clusters (exFAT, FAT, NTFS with
   64 KiB clusters, ext4 with bigalloc) takes more per small file than it
   counts, so leave room for that there, or point --temp-dir at one with
   4 KiB blocks
3. Re-uploads them as compressed, sharded chunks
4. Generates a manifest for selective extraction
5. Optionally deletes the original archive

Where the temp dir's filesystem reports no bytes free, migrate refuses before
it extracts anything (#2800). One that reports no size at all, as a FUSE mount
whose filesystem doesn't answer statfs does, has no known free space: migrate
warns and extracts with no byte limit there, as where the free space can't be
read.

It always packs into chunks, whatever the archive's size. upload and sync
store a small tree's files as one object each (direct mode); migrate re-packs
an archive, so it never does.

Examples:
  # Migrate archive with default settings
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded

  # Migrate and delete original
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --delete-original

  # Dry run to estimate migration
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --dry-run

  # Custom temp directory and shard count
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded \
    --temp-dir /mnt/fast-ssd --shard-count 16

  # Keep temp files for debugging
  cargoship migrate s3://bucket/archive.tar.zst s3://bucket/dataset-sharded --keep-temp


```
cargoship migrate SOURCE_ARCHIVE DESTINATION [flags]
```

### Options

```
      --compression-level int   Fixed zstd compression level for every chunk (1-22), overriding the per-chunk content-aware selection; 0 is content-aware
      --delete-original         Delete original archive after successful migration
      --dry-run                 Estimate migration without performing it
  -h, --help                    help for migrate
      --ignore-budget           Skip the pre-upload budget/volume cap check, including the refusal when the budget store can't be loaded (#1249, #1078)
      --keep-temp               Keep temporary files after migration
      --kms-key-id string       AWS KMS key ID or ARN: the migrated data and manifest stored with SSE-KMS; default: the config file's storage.kms_key_id
      --project string          Project ID the migration's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only
      --quiet                   Disable progress display
  -r, --region string           AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --shard-count int         Number of shards (S3 prefixes) to spread chunks over (1-100) (default 8)
      --skip-validation         Skip pre-flight validation checks
      --storage-class string    S3 storage class (STANDARD, INTELLIGENT_TIERING, GLACIER_IR, DEEP_ARCHIVE); the config file's storage.default_storage_class, when set, replaces this default (default "STANDARD")
      --temp-dir string         Temporary directory for extraction, which stops once the extracted files' 4 KiB blocks pass 90% of its free space, or, on ext2, ext3, ext4 and a type migrate doesn't know, its entries pass 90% of the free inodes (default: OS temp)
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

