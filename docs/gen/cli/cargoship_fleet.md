## cargoship fleet

Observe a ghostship fleet from the control side (read-only)

### Synopsis

Inspect a fleet of unattended ghostship backup agents by reading the
heartbeats they write under writers/&lt;id&gt;/status.json.

These commands run on your control machine and only read the bucket — they do not
need any agent's write identity. See 'cargoship ghostship' for the agent side.

```
cargoship fleet [flags]
```

### Options

```
  -h, --help   help for fleet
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

