## cargoship dataset diff

Compare two versions of a dataset (added/removed/modified files)

```
cargoship dataset diff S3_URL --dataset-id ID --from V --to V [flags]
```

### Options

```
      --dataset-id string            Dataset ID (from 'cargoship dataset list')
      --from string                  Baseline version: a number (v2 → 2), a date (YYYY-MM-DD, local time: the last version made by the end of that day), or an upload ID
  -h, --help                         help for diff
      --json                         Output as JSON
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --to string                    Target version: a number, a date (local time) or an upload ID; default HEAD (latest)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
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

