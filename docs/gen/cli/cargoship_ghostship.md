## cargoship ghostship

Fleet mode: run CargoShip as unattended, writer-isolated backup agents

### Synopsis

Ghostship groups the commands for running CargoShip as a fleet of unattended
backup agents that share one S3 bucket without colliding (writer isolation, #520).

Subcommands:
  init              Scaffold a deployable, write-only writer bundle (--mint provisions IAM)
  scuttle           Revoke a minted writer's IAM identity (optionally purge its data)
  run               Run an unattended, writer-isolated incremental backup on a schedule
  iam-policy        Emit the least-privilege IAM policy for one writer
  validate-config   Check a ghostship config (and optionally its scope) before deploy
  config-keygen     Generate an ed25519 keypair for signing fleet configs
  sign-config       Sign a config so agents can verify it

```
cargoship ghostship [flags]
```

### Options

```
  -h, --help   help for ghostship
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

