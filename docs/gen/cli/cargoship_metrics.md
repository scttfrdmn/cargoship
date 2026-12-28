## cargoship metrics

Test CloudWatch metrics integration

### Synopsis

Test CloudWatch metrics integration for CargoShip observability.

This command allows you to test the CloudWatch metrics publishing functionality
to ensure proper integration with AWS monitoring services.

Examples:
  # Test metrics publishing
  cargoship metrics --test

  # Test with custom namespace and region
  cargoship metrics --test --namespace "CargoShip/Prod" --region us-east-1

```
cargoship metrics [flags]
```

### Options

```
  -h, --help               help for metrics
      --namespace string   CloudWatch namespace for metrics (default "CargoShip/Test")
      --region string      AWS region for CloudWatch (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1)
      --test               Send test metrics to CloudWatch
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

