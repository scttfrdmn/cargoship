## cargoship ghostship validate-config

Validate a ghostship config, and optionally check it doesn't widen scope

### Synopsis

Validate a ghostship config file before deploying it. Reports errors (an
invalid config) and warnings (permitted settings that likely aren't what was
meant, e.g. delete_after_archive on a broad rule, which nothing acts on: no
cargoship agent deletes a source file).

An unknown key, such as exclude_pattern where exclude_patterns was meant, is a
warning naming the key's path and line: the agent would ignore it. So is
include_patterns, min_age or recursive on a watch path: the agent doesn't
implement them, and backs up every file under the path whatever they say. So
are the settings only the legacy ghost-ship daemon reads (#1462): s3_config's
use_transfer_acceleration, concurrency, multipart_threshold,
multipart_chunk_size and http_transport, optimization_config,
max_concurrent_jobs, worker_pool_size, reporting_enabled and report_interval.
--strict fails on any of them, and sign-config refuses to sign a config that
has one.

When CONFIG_FILE.sig (or --signature, which must exist) does, it fails on a
signature in format 1, the old, unbound format, or one this release doesn't
read, which every agent refuses: re-sign it with sign-config --config-url.

With --baseline, also checks CONFIG_FILE against the currently-deployed config
as an agent running it checks a pulled config. It reports how CONFIG_FILE widens
what a writer reads (new/broadened watch paths, recursive flips, added
includes, removed excludes), which needs
allow_scope_expansion. It fails on what the agent refuses outright: a version
below the baseline's, a different config under the baseline's version, and a
signature it refuses, as above. It warns of a move of s3_config.kms_key_id,
with encrypt_manifest, that trust_manifest_keys doesn't cover: every cycle would
refuse the chain sealed under the baseline's key (--strict fails on it).
A weaker encryption is a widening too: s3_config.kms_key_id removed, or moved
from a customer managed key to the AWS managed key alias/aws/s3 (or its alias
ARN), which every principal in the account may use through S3, or
encrypt_manifest turned off.

Read-only: no AWS calls, no network.

Examples:
  cargoship ghostship validate-config ghost_ship.yaml
  cargoship ghostship validate-config new.yaml --baseline deployed.yaml --strict

```
cargoship ghostship validate-config CONFIG_FILE [flags]
```

### Options

```
      --baseline string     Path to the currently-deployed config; report how CONFIG_FILE widens watch scope vs it, fail on a rollback or a reused version, and warn of a KMS key move trust_manifest_keys doesn't cover
  -h, --help                help for validate-config
      --public-key string   Verify the config's detached signature against this PEM ed25519 public key (fails if invalid)
      --signature string    Path to the signature sidecar, which must exist (default CONFIG_FILE.sig, when it exists); its format is checked with or without --public-key
      --strict              Treat unknown keys, warnings and scope-widenings as failures (non-zero exit)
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

