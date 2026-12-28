## cargoship context

Manage CargoShip execution context

### Synopsis

Manage CargoShip execution context, the operational mode the CLI runs in.

Context determines the operational mode:
- local: Local filesystem operations and archive creation
- repl:  Interactive shell mode with command discovery

A context never hides commands: help and shell completion list every command
in every context.

The current context is cached in ~/.cargoship-context and persists between
sessions. context switch and context reset change it. The global --context
flag sets the context for one command without saving it, and the interactive
shell runs in the repl context for its session without saving it.

```
cargoship context [flags]
```

### Examples

```
  # Show current context
  cargoship context

  # Switch to repl context
  cargoship context switch repl

  # List available contexts
  cargoship context list

  # Reset to default (local) context
  cargoship context reset

  # Show context with details
  cargoship context show
```

### Options

```
  -h, --help   help for context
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

