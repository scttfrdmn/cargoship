## cargoship browse

Interactively browse and restore files from a CargoShip archive

### Synopsis

Open an interactive terminal UI to browse manifest contents and select files for restore.

Navigation:
  ↑/↓          Navigate file list
  space        Toggle selection on highlighted file
  enter        Confirm restore of selected files
  /            Enter incremental search mode
  d            Cycle DVC stage filter
  g            Cycle git commit filter
  a            Select all visible files
  c            Clear selection
  q / ctrl+c   Quit without restoring

Glacier/Deep Archive:
  --tier       Retrieval tier if files are archived: expedited, standard (default), bulk
  --wait       Block until Glacier restoration completes before downloading
  --max-restore-cost  Abort restore if estimated retrieval cost exceeds this USD limit
                      (above 0; leave it out for no cap)

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so browse
restores nothing from it; --trust-plaintext-manifest accepts one you know is
genuine. One written before v0.44.0 gets a warning.

A version whose chain's versions were uploaded from different source
directories, or a compacted chain of them, lists the older directories' files
under their whole path, with a file a newer version replaced among them. A
selection that holds any of them is refused, as download refuses it, before
anything is restored or retrieved; one of files under the version's own root
is restored with a warning. --allow-mixed-roots restores the selection anyway.

Examples:
  # Open the interactive browser
  cargoship browse s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 ./restored

  # Restore from Glacier with standard tier, wait for completion
  cargoship browse s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718 --tier standard --wait


```
cargoship browse S3_URL [OUTPUT_DIR] [flags]
```

### Options

```
      --allow-mixed-roots            Restore a version whose chain's versions were uploaded from different source directories, or a prune compacted such a chain: files a newer version replaced come back, and an older directory's files are written under their whole path
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
      --as-of string                 With --dataset-id: browse the newest version made on or before this day (YYYY-MM-DD, in the local time zone)
      --dataset-id string            Browse a version of this dataset (S3_URL is then the bucket/prefix); see 'cargoship dataset list'
  -h, --help                         help for browse
      --keep-copy stringArray        Of a file one version records under two spellings of its Windows source root, as a v0.51.1 dataset prune could write it, restore the copy recorded as this path and leave the others out. Without it, copies not recorded as the same bytes are refused, naming each copy; of copies of the same bytes, it chooses the copy read. Give the path as recorded or in slash form (c:/data/x.txt), which every shell passes as it is. Repeatable, once for each such file; one that names no such copy is a usage error
      --max-restore-cost float       Abort if the estimated retrieval cost exceeds this USD amount (more than 0; default: no cap)
      --newest-name-wins             When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --overwrite                    Replace files that already exist at the destination (by default the restore is refused)
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --restore-days int32           Days to keep a Glacier restored copy available (1 or more) (default 7)
      --skip-existing                Keep files that already exist at the destination and restore the rest
      --tier string                  Glacier retrieval tier: expedited (not for DEEP_ARCHIVE), standard (default), bulk
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
      --version int                  With --dataset-id: the version ordinal to browse (default: latest)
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

