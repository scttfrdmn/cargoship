## cargoship alerts disable

Disable alert notification channel

### Synopsis

Disable a specific alert notification channel.

Supported channels:
- email
- slack
- webhook
- cloudwatch

Examples:
  # Disable email notifications
  cargoship alerts disable email

  # Disable Slack notifications
  cargoship alerts disable slack


```
cargoship alerts disable <channel> [flags]
```

### Options

```
  -h, --help   help for disable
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

