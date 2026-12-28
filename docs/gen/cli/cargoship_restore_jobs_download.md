## cargoship restore jobs download

Download files from a ready restore job

### Synopsis

Download the files for a restore job whose Glacier restore has completed.
The job must be in 'ready' status (run 'restore jobs check' first if unsure).

A job saved by 'restore --overwrite' or 'restore --skip-existing' does the same
with files already at the destination, unless the download passes either flag,
which replaces it, and says so when it does. That applies to the job's own
directory only. A download with --output naming another directory applies only
its own flags, so it refuses files already there unless it passes one; the job
then names that directory, and no longer records the restore's flag. A job
saved before v0.52.0 doesn't record them: its download refuses such files
unless it passes one, and the job stays ready.

A job saved by 'restore --allow-relocated' downloads the copied or moved
upload as that restore read it. A job saved before v0.52.0 doesn't record the
flag: its download is refused, and the job stays ready for a run with
--allow-relocated.

Likewise a job saved by 'restore --allow-mixed-roots' downloads a version whose
files don't share one source root. A job saved without it, as every job
before v0.52.0 was, is refused for such a version, and stays ready for a run
with --allow-mixed-roots.

Two files that restore to one path at the destination (with --flatten, or on
a filesystem that ignores case) fail the job, as nothing written could hold
both. Whether the destination ignores case or Unicode normalization, or makes
8.3 short names, is found by writing a probe file there. When that fails, as
on a destination briefly full or read-only, the download assumes the
platform's usual answer. Two files at one path only by such an answer leave
the job ready instead: the error names the probe's, and says to download it
again once the destination can be written, or to another destination with
--output, as some probes fail on a destination however often they are made.

```
cargoship restore jobs download <job-id> [flags]
```

### Options

```
      --allow-mixed-roots            Download a version whose chain's versions were uploaded from different source directories, or a prune compacted such a chain: files a newer version replaced come back, and an older directory's files are written under their whole path
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
  -h, --help                         help for download
      --keep-copy stringArray        Of a file one version records under two spellings of its Windows source root, as a v0.51.1 dataset prune could write it, restore the copy recorded as this path and leave the others out. Without it, copies not recorded as the same bytes are refused, naming each copy; of copies of the same bytes, it chooses the copy read. Give the path as recorded or in slash form (c:/data/x.txt), which every shell passes as it is. Repeatable, once for each such file; one that names no such copy is a usage error
      --newest-name-wins             When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --output string                Restore into this directory instead of the one saved with the job
      --overwrite                    Replace files that already exist at the destination (by default the restore is refused)
      --skip-existing                Keep files that already exist at the destination and restore the rest
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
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

