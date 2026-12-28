## cargoship alerts test

Test alert notification delivery

### Synopsis

Send a test alert to verify notification configuration.

Tests all enabled channels or a specific channel if specified.
The test alert uses sample budget data to demonstrate formatting.

Examples:
  # Test all enabled channels
  cargoship alerts test

  # Test specific channel
  cargoship alerts test --channel email

  # Test with specific severity
  cargoship alerts test --severity critical


```
cargoship alerts test [flags]
```

### Options

```
      --channel string    Test specific channel (email, slack, webhook, cloudwatch)
  -h, --help              help for test
      --severity string   Alert severity (info, warning, critical) (default "warning")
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

