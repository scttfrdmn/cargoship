## cargoship restore jobs

Manage queued Glacier restore jobs

### Synopsis

List, check, download, and clean restore jobs created when Glacier/Deep Archive
objects need time to be retrieved before they can be downloaded.

When 'cargoship restore' requests a Glacier restore without --wait, it saves a
job to $XDG_DATA_HOME/cargoship/restore-jobs/ (~/.cargoship/restore-jobs/ when
XDG_DATA_HOME is unset) and prints a job ID. Use these subcommands to track the
job and trigger the download once the objects are ready.

```
cargoship restore jobs [flags]
```

### Options

```
  -h, --help   help for jobs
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

