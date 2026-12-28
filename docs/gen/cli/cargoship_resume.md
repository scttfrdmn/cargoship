## cargoship resume

Manage resumable uploads

### Synopsis

Manage resumable uploads including listing, resuming, and cleaning up old states.

The resume command allows you to:
- List all resumable uploads with their progress
- Resume a specific interrupted upload by ID
- Clean up old state files to free disk space

Examples:
  # List all resumable uploads
  cargoship resume list

  # Resume a specific upload
  cargoship resume 20261201-a1b2c3d4e5f60718

  # Clean up state files older than 24 hours
  cargoship resume clean --older-than 24h

  # Clean up all completed uploads
  cargoship resume clean --completed

State files are stored in ~/.cargoship/state/
Each state file contains upload progress, configuration, and file hashes.


```
cargoship resume [upload-id] [flags]
```

### Options

```
  -h, --help                         help for resume
      --ignore-budget                Skip the pre-resume budget/volume cap check, including the refusal when the budget store can't be loaded (#991, #1078)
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

