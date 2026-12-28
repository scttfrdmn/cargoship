## cargoship restore jobs check

Check Glacier restore status for pending jobs

### Synopsis

Poll S3 for each pending job and mark jobs as 'ready' when all their chunks
are accessible. If a job ID is given, only that job is checked.

A chunk whose restored copy has expired is requested again, which is billed
again. Before that, the check makes the checks the job's download would make
first, with the job's settings: when that download would be refused as a
whole, nothing is requested.

A refusal a flag lifts leaves the job pending, and names the flag:
--overwrite or --skip-existing for a file already there, --newest-name-wins
for an older version's name for a newer version's file, or --keep-copy for
copies of one file recorded under two spellings of its source root. Give it
to the check of that job, as in 'cargoship restore jobs check &lt;job-id&gt;
--overwrite'. The check records it with the job, as the restore records its
own, makes the checks with it, and requests the retrieval again, and the
job's download then applies it. These flags need the ID of a pending job. A
job saved before v0.43.0 with a relative output directory can't be checked
with them: its download names a directory with --output, and applies only
its own --overwrite or --skip-existing there.

No flag lifts two of the job's files restoring to one path at its destination
(with --flatten, or on a filesystem that ignores case), or a selection that
names no file of its manifest (a content hash, DVC stage or commit it doesn't
hold). Then the check requests nothing, and marks the job failed, as its
download would, so 'restore jobs clean' removes it. For two files at one
path, run the restore again, to separate directories or without --flatten.

Whether the destination ignores case or Unicode normalization, or makes 8.3
short names, is found by writing a probe file there. When that fails, as on a
destination briefly full or read-only, the check assumes the platform's usual
answer. Two files at one path only by such an answer leave the job pending,
and the check names the probe's error: check it again once the destination
can be written, or run the restore again to another destination, as some
probes fail on a destination however often they are made.

Exit status: 0 when every job checked is ready (or none is pending), 75 when
one is still waiting on its Glacier retrieval, and 1 when a job's check failed
or its download would be refused.

```
cargoship restore jobs check [job-id] [flags]
```

### Options

```
  -h, --help                    help for check
      --job-id string           Check only this specific job ID (or give it as the argument; the two must agree)
      --keep-copy stringArray   Recorded with the job as given, for its download, which restores the copy recorded as this path of a file one version records under two spellings of its Windows source root, and leaves the others out. Give the path as recorded or in slash form (c:/data/x.txt). Repeatable, once for each such file. The check doesn't validate it: one that names no such copy refuses the checks it makes before it requests a retrieval again, and the download refuses it as a usage error
      --newest-name-wins        When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --overwrite               Replace files that already exist at the destination (by default the restore is refused)
      --skip-existing           Keep files that already exist at the destination and restore the rest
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

