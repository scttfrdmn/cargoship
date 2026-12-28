## cargoship access-check

Report the access-control posture of a target bucket

### Synopsis

Report whether the bucket CargoShip writes to (or reads from) is exposed:
public access, wildcard-principal grants in the bucket policy or ACL, object
ownership, and the scoping of the default SSE-KMS key policy.

This is a read-only posture report — it makes no changes and always exits 0 when
it can reach the bucket (findings are informational). A bucket that doesn't
exist, credentials S3 refuses, or an S3 that answers none of the checks, is a
bucket it can't reach: it writes no report for it and exits 1. It is
deliberately scoped to user/group access controls, not a general security audit.

Each check degrades gracefully: if the calling principal lacks permission for a
check, that check reports "unknown" with the IAM action it needs, and the rest
of the report still runs. Checks are bucket-level (a prefix is recorded for
context but S3 policy/ACL/BPA/ownership apply to the whole bucket).

Give several URLs and access-check reports on each in turn, once each: a URL
given twice is checked once, with a warning. With --format json and several
URLs, even one URL twice, it writes one JSON array of the reports, in the order
given; a bucket it can't reach has no report there, and its error is logged on
stderr. With one URL it writes the one JSON object. Every URL is parsed before
any bucket is checked. --bucket, --prefix and --kms-key-id apply to each URL: a
--prefix gives a URL with no prefix its own, and a flag that disagrees with a
URL is a usage error.

Examples:
  # Report on a bucket/prefix
  cargoship access-check s3://my-bucket/archives

  # Using flags, with a specific profile and region
  cargoship access-check --bucket my-bucket --region us-west-2 --profile prod

  # Machine-readable output
  cargoship access-check s3://my-bucket/archives --format json

  # Inspect a specific KMS key's policy instead of the bucket default
  cargoship access-check s3://my-bucket/archives --kms-key-id alias/cargoship

  # Two buckets, each reported on
  cargoship access-check s3://my-bucket/archives s3://my-other-bucket

Exit Codes:
  0 - Report produced (regardless of findings), for each URL given
  1 - Could not reach the bucket, or any bucket given (missing/invalid credentials, no such bucket)
  2 - Usage error


```
cargoship access-check [s3://bucket/prefix ...] [flags]
```

### Options

```
  -b, --bucket string       S3 bucket name
      --format string       output format: table or json (one JSON object, or with several URLs one array) (default "table")
  -h, --help                help for access-check
      --kms-key-id string   KMS key ID/ARN/alias to inspect, for every bucket given (default: each bucket's SSE-KMS key)
  -p, --prefix string       S3 prefix (for context; checks are bucket-level)
      --profile string      AWS profile (not CPU profiling, which is --cpu-profile)
  -r, --region string       AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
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

