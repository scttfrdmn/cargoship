## cargoship context switch

Switch to a different execution context

### Synopsis

Switch to a different execution context.

Available contexts:
- local: Local filesystem operations and archive creation
- repl:  Interactive shell mode with command discovery

```
cargoship context switch <context> [flags]
```

### Examples

```
  cargoship context switch local
  cargoship context switch repl
```

### Options

```
  -h, --help   help for switch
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

