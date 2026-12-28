## cargoship sync

Incrementally sync directory to S3 (only upload new/changed files)

### Synopsis

Incrementally sync a local directory to S3 by uploading only new or modified files.

The sync command provides efficient incremental backups by:
1. Downloading the latest manifest for the source path (if exists)
2. Comparing local filesystem state against the manifest
3. Uploading only files that are new or have changed
4. Creating a new manifest that references the previous one

First sync uploads everything (like 'upload' command).
Subsequent syncs only upload changed files, saving time and bandwidth.
If a previous manifest exists but can't be read (access denied, throttling,
a corrupt manifest, a broken version chain), sync fails without uploading;
use --force for a deliberate full re-upload. A sync whose previous version is
deleted or rewritten while it runs (a delete, a dataset prune) records nothing,
deletes what it stored and fails; the next sync builds on the dataset as it is.

A SOURCE_DIR that is a symbolic link to a directory is followed, as find -H
does, and links inside the tree are skipped. Versions belong to the directory
the link points to, not to the link: when the link moves, sync warns and backs
up the new directory as its own dataset (or continues the one it has).

Change detection compares SIZE and MODIFICATION TIME against the previous
manifest. Content is not hashed, so an edit that preserves both size and mtime is
not detected. Use --force for a full re-upload when you need certainty.

--force uploads every file again as a full version that reuses nothing stored
before. It stays in the source's dataset as its newest version, so restore and
prune see one history; earlier versions are kept until you prune them.

A previous version of a chain that records two source roots, as an
upload --incremental of another directory recorded before v0.52.0, isn't built
on: restore refuses that chain, and any version built on it. A sync with
changes to the files of its own root uploads a full version of the dataset
instead, as --force does, and says why on stderr, even under --quiet. One with
no changes writes nothing, and says that the newest version restores only
with --allow-mixed-roots.

--exclude keeps the paths a pattern matches out of the scan, so they aren't
backed up, as a ghostship watch path's exclude_patterns does. Pass the same
patterns on every sync of a source: a sync without one backs up what it
excluded as new files.

A source directory that holds no files is refused, since an unmounted share
or a missing container bind mount looks exactly like one: a first sync of it
would store nothing, and a later one would record every file deleted (with
--track-deletes) or report no changes. Pass --allow-empty-source when an empty
directory is expected. A sync that would record more than --max-delete-percent
(default 50) of the previous version's files deleted is refused too, and so is
a full version (--force, or in place of a chain of two roots) that would leave
out more than that share of the dataset's files under its source root: they
drop out of the dataset whether or not deletes are tracked. The files of
another root, which a scan of this one never holds, aren't counted; the sync
names them on stderr.

Examples:
  # First sync: uploads all files
  cargoship sync /home/photos s3://my-bucket/backups

  # Second sync: only uploads new/changed photos
  cargoship sync /home/photos s3://my-bucket/backups

  # Dry run to see what would be synced
  cargoship sync /home/photos s3://my-bucket/backups --dry-run

  # Upload everything again as the dataset's next (full) version
  cargoship sync /data s3://my-bucket/backups --force

  # Store data and manifests under a KMS key, with the manifest envelope-encrypted
  cargoship sync /data s3://my-bucket/backups --kms-key-id alias/backups --encrypt-manifest

Once a dataset is encrypted, a sync without the same options is refused rather
than writing its next version under weaker encryption; --force starts a new full
version instead.

JSON output (--json):
  stdout is one JSON object, printed when the run ends; everything else goes
  to stderr. Fields: upload_id, bucket, prefix (with any writers/&lt;id&gt;/),
  manifest_key, files, bytes and chunks (what this upload's manifest records:
  the changed files only, for an incremental run), direct, storage_class
  (empty with auto_tier), skipped {symlinks, special}, and previous_upload_id
  for an incremental run. sync adds dataset_id and version, and deleted with
  --track-deletes. sync and upload --incremental add sync_type (full or
  incremental) when they have changes, and full_version_reason when they
  store a full version in place of one built on what is stored (upload's,
  in place of a chain with a version held rooted). When there is nothing to
  upload, upload_id is empty,
  unchanged is true, and direct is how the version it follows stores its
  files. When the upload --resume would resume already completed,
  already_completed is true, upload_id and manifest_key are that upload's, and
  files, bytes and chunks are 0: nothing was uploaded. A sync --dry-run sets
  dry_run, with or without changes; files and bytes are the changes it would
  upload, and direct is whether it would store them one object a file. On
  failure the object is {"error", "exit_code", "upload_id" once the run has
  one}, and the exit code is the same as without --json. A command line that
  can't be parsed, as one with an unknown flag or a flag value of the wrong
  type, prints its error on stderr only, and exits 2. A run that left out
  files that vanished, were replaced or changed while they were read stored
  and recorded the rest: its object is the result, with skipped_files [{path,
  reason (vanished, replaced or changed), detail}], error and exit_code 1.
  An upload --resume that found objects at keys a direct upload before
  v0.44.0 stored its files at, which no manifest names, keeps them, and adds
  legacy_kept {objects, bytes, by_class {&lt;class&gt;: {objects, bytes}},
  keys_file}: they stay billed until removed by hand. keys_file is omitted
  when the file of their keys couldn't be written. create upload --resume
  adds the same legacy_kept to its JSON line; sync doesn't resume, so it has
  none.


```
cargoship sync SOURCE_DIR S3_URL [flags]
```

### Options

```
      --allow-empty-source           Sync a source directory that holds no files (refused by default: an unmounted share looks empty)
      --checksum                     NOT IMPLEMENTED (#678): rejected if set. Change detection is size+mtime; use --force for a full re-upload
      --compression-level int        Fixed zstd compression level for every chunk (1-22), overriding the per-chunk content-aware selection; 0 is content-aware
      --dry-run                      Show what would be synced without uploading
      --encrypt-manifest             Encrypt the manifest with KMS envelope encryption (requires --kms-key-id); every file is then packed into chunks
      --exclude stringArray          Don't scan or back up paths matching this pattern, as a ghostship watch path's exclude_patterns: matched relative to SOURCE_DIR, a pattern without / matches any path segment (a directory and all under it). Repeatable
      --force                        Upload every file again as a full version of the same dataset (reuses nothing stored before)
  -h, --help                         help for sync
      --ignore-budget                Skip the pre-sync budget/volume cap check, including the refusal when the budget store can't be loaded (#991, #1078)
      --json                         Print one JSON result object on stdout when the run ends (progress and logs go to stderr)
      --kms-key-id string            AWS KMS key ID or ARN for encryption (data and manifests stored with SSE-KMS); default: the config file's storage.kms_key_id
      --max-delete-percent int       Refuse a sync that records more than this share (1-100) of the previous version's files deleted, or a --force version that drops more than this share of the dataset's files. It is also the largest share of the source's files a sync may leave out because they vanished, were replaced or changed while it read them. 100 turns these caps off (default 50)
      --no-file-checksums            Disable per-file content checksums (faster, but 'verify --deep' can't confirm per-file integrity, and a resume takes a stored file as unchanged on its size and modification time alone)
      --project string               Project ID the sync's volume and cost count against ('cargoship budget set <project>'); empty = the global ceiling only
  -q, --quiet                        Quiet mode (minimal output)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --shard-count int              Number of shards for parallel uploads (1-100) (default 10)
      --shard-strategy string        Shard distribution strategy (round-robin, hash, size, type, directory) (default "round-robin")
      --storage-class string         S3 storage class (STANDARD, GLACIER_IR, DEEP_ARCHIVE) (default "STANDARD")
      --tag-chunks                   Write every chunk and direct-mode object with the tag cargoship-object=chunk that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged)
      --track-deletes                Track deleted files in manifest
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
      --writer-id string             Writer identity for fleet isolation: objects go under writers/<id>/. 'auto' derives a stable per-host id; empty = single-writer layout. Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused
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

