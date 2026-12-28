## cargoship ghostship sign-config

Sign a ghostship config with an ed25519 private key (#614)

### Synopsis

Produce a detached signature over a ghostship config so agents can verify it
came from the operator. The config is validated first — a config with validation
errors is refused, so you never sign a broken config. So is a config with an
unknown key (each is named with its path and line), since the agent would ignore
it: a misspelled exclude_patterns would exclude nothing. So is a config that sets
include_patterns, min_age or recursive on a watch path: the agent doesn't
implement them, and backs up every file under the path whatever they say. So is
one that sets a setting only the legacy ghost-ship daemon reads, such as
s3_config.concurrency, optimization_config or max_concurrent_jobs (#1462; see
'ghostship validate-config' for the list).

The signature is bound to one writer and the control prefix it pulls from
(BASE/fleet/&lt;id&gt;/ in --config-url), so the config verifies only there (#1027): a
copy under another writer's prefix, or in another bucket, is refused. The writer
is --writer-id, else the config's writer_id, else its id.

Writes a signature sidecar (default CONFIG_FILE.sig) that travels with the config.
Bump the config's 'version' field before signing: each rollout is identifiable in
writer heartbeats, and an agent refuses a version lower than the one it runs, or
a different config under the same version. A config with no version is signed
with a warning: once an agent adopts it, its next change needs version: 1.

Example:
  cargoship ghostship sign-config ghost_ship.yaml --key config-signing-private.pem \
    --config-url s3://backups/nas

```
cargoship ghostship sign-config CONFIG_FILE [flags]
```

### Options

```
      --config-url string   The fleet's s3://BUCKET/BASE, as given to 'ghostship run --config-url' (required): the signature is bound to BASE/fleet/<id>/
  -h, --help                help for sign-config
      --key string          Path to the ed25519 private key PEM (required)
  -o, --output string       Write the signature to this path (default CONFIG_FILE.sig)
      --writer-id string    Writer to bind the signature to (default: the config's writer_id, else its id)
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

