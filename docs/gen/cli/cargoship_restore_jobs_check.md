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
job's download then applies it. These flags need the ID of a pending job.

No flag lifts two of the job's files restoring to one path at its destination
(with --flatten, or on a filesystem that ignores case), or a selection that
names no file of its manifest (a content hash, DVC stage or commit it doesn't
hold). Then the check requests nothing, and marks the job failed, as its
download would, so 'restore jobs clean' removes it. For two files at one
path, run the restore again, to separate directories or without --flatten.

Exit status: 0 when every job checked is ready (or none is pending), 75 when
one is still waiting on its Glacier retrieval, and 1 when a job's check failed
or its download would be refused.

```
cargoship restore jobs check [job-id] [flags]
```

### Options

```
  -h, --help                    help for check
      --job-id string           Check only this specific job ID
      --keep-copy stringArray   Of a file one version records under two spellings of its Windows source root, as a v0.51.1 dataset prune could write it, restore the copy recorded as this path and leave the others out. Without it, copies not recorded as the same bytes are refused, naming each copy; of copies of the same bytes, it chooses the copy read. Give the path as recorded or in slash form (c:/data/x.txt), which every shell passes as it is. Repeatable, once for each such file; one that names no such copy is a usage error
      --newest-name-wins        When names from different versions differ only in case, Unicode normalization or (on Windows) trailing dots and spaces, and the destination can't tell them apart, restore the newer version's file and leave the older out (a rename, or two files; by default the restore is refused)
      --overwrite               Replace files that already exist at the destination (by default the restore is refused)
      --skip-existing           Keep files that already exist at the destination and restore the rest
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

