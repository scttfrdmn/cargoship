## cargoship restore jobs check

Check Glacier restore status for pending jobs

### Synopsis

Poll S3 for each pending job and mark jobs as 'ready' when all their chunks
are accessible. If a job ID is given, only that job is checked.

Exit status: 0 when every job checked is ready (or none is pending), 75 when
one is still waiting on its Glacier retrieval, and 1 when a job's check failed.

```
cargoship restore jobs check [job-id] [flags]
```

### Options

```
  -h, --help            help for check
      --job-id string   Check only this specific job ID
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

