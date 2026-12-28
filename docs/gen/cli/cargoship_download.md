## cargoship download

Download and extract files from a CargoShip upload

### Synopsis

Download and selectively extract files from a CargoShip upload using the manifest.

The download command provides efficient selective extraction by:
1. Downloading the manifest first (it lists files and chunks, not data)
2. Identifying which chunks contain the requested files
3. Only downloading and extracting necessary chunks (10x faster than full download)

Selective extraction options (give one; none downloads every file):
  --pattern    : Glob pattern, matched against the path relative to the
                 uploaded directory, the full path, or the file name
                 (e.g., "*.log", "data/*.csv")
  --files      : Comma-separated file paths, matched as restore --file matches:
                 the recorded path, a unique path suffix, or a unique file name
  --shard-ids  : Only download the files in these shards, numbered from 0 to
                 the upload's shard count minus 1 ('info --verbose' lists them)

One given empty (--files "", --pattern "", or an empty path in --files) is a
usage error, not a download of every file.

A --files path that matches no file gets a warning, and the other files are
downloaded. The download then counts it as a failed file and exits 1, as
restore --file does.

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so download
refuses it and writes nothing from it; --trust-plaintext-manifest accepts one
you know is genuine. One written before v0.44.0 gets a warning.

A version whose files don't share one source root (a chain uploaded from
different directories, or such a chain a prune compacted) gets a warning. A
download that would write a file outside the version's source root is
refused, as restore is, with no selector or with one (--pattern '*' selects
every file): such a file may be one a newer version replaced, and it would be
written under its whole path. A selection under the root gets the warning
only. --allow-mixed-roots downloads them anyway.

Examples:
  # Download all files from an upload
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored

  # Download files matching a pattern
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./logs \
    --pattern "*.log"

  # Download specific files
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./reports \
    --files "data/report.csv,data/summary.csv"

  # Download specific shards only
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored \
    --shard-ids 0,2,4

  # Dry run to see what would be downloaded
  cargoship download s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored \
    --pattern "*.csv" --dry-run


```
cargoship download S3_URL [OUTPUT_DIR] [flags]
```

### Options

```
      --allow-mixed-roots            Download files of a version whose chain's versions were uploaded from different source directories, or a prune compacted such a chain: files a newer version replaced come back, and an older directory's files are written under their whole path
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
      --dry-run                      Show what would be downloaded without actually downloading
      --files strings                Comma-separated file paths to download: the recorded path, a unique path suffix, or a unique file name (as restore --file)
      --flatten                      Write downloaded files by basename into the output dir instead of recreating their directory structure
  -h, --help                         help for download
      --keep-copy stringArray        Of a file one version records under two spellings of its Windows source root, as a v0.51.1 dataset prune could write it, restore the copy recorded as this path and leave the others out. Without it, copies not recorded as the same bytes are refused, naming each copy; of copies of the same bytes, it chooses the copy read. Give the path as recorded or in slash form (c:/data/x.txt), which every shell passes as it is. Repeatable, once for each such file; one that names no such copy is a usage error
      --newest-name-wins             When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --no-verify                    Skip restore-time checksum verification (faster, but won't detect corrupted stored data)
      --overwrite                    Replace files that already exist at the destination (by default the restore is refused)
      --pattern string               Filter files by glob pattern, matched against the path relative to the uploaded directory, the full path, or the file name (e.g., '*.log', 'data/*.csv')
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --shard-ids ints               Comma-separated shard IDs to download, from 0 to the upload's shard count minus 1 ('info --verbose' lists them)
      --skip-existing                Keep files that already exist at the destination and restore the rest
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
  -v, --verbose                      List each selected file before downloading, and every recorded failure after
      --workers int                  Chunks (or direct-mode objects) to download and extract in parallel (default 16)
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
```

