## cargoship resume list

List all resumable uploads

### Synopsis

List all resumable uploads with their current progress.

Displays:
- Upload ID and status
- Source directory and S3 destination
- Progress (files and bytes completed)
- Time since upload started
- Estimated completion (if applicable)

A state a release before v0.58.0 saved is refused (the format floor): the
list names it after the rest, with cargoship resume clean &lt;id&gt;, which
removes it, and fails (exit 1). So is one a later release saved, which the
list names with the way on: upgrade cargoship, which reads it.

State files are read from ~/.cargoship/state/


```
cargoship resume list [flags]
```

### Options

```
  -h, --help   help for list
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

