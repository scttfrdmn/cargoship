## cargoship dataset versions

List the versions of one dataset, newest first

```
cargoship dataset versions S3_URL --dataset-id ID [flags]
```

### Options

```
      --dataset-id string   Dataset ID to list versions of (from 'cargoship dataset list')
  -h, --help                help for versions
      --json                Output as JSON
  -r, --region string       AWS region (default: the config file's aws.region, else AWS_REGION / profile, else the bucket's region)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --memory-limit string          Set a memory limit for the run. This will slow things down, but will less likely to OOM in certain situations. Avoid this unless you are having memory issues.
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
      --profile                      Enable performance profiling. This will generate profile files in a temp directory
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

