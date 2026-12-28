## cargoship fleet lock-status

Audit a fleet bucket's immutability posture (versioning, Object Lock, lifecycle hygiene)

### Synopsis

Report whether a fleet bucket can resist a stolen delete-capable credential and
whether failed-upload hygiene is in place — read-only, it never changes the bucket.

Because the ghostship agent is delete-free by design, the ransomware backstop lives in
the bucket itself: S3 Versioning + Object Lock protect history even if a delete-capable
credential is compromised, and a lifecycle AbortIncompleteMultipartUpload rule cleans up
failed uploads the agent won't. This command checks all three and suggests remediation.

S3_URL is as for 'fleet status' (s3://BUCKET for --config-url agents). Object Lock and versioning are
bucket-level. The lifecycle check passes only for an enabled AbortIncompleteMultipartUpload
rule that covers the agents' &lt;base&gt;/writers/ prefix, with no tag or size filter; a rule
scoped to other objects doesn't clean up the writers' uploads.

Exit codes, for cron and CI: 0 when no finding is CRITICAL, 1 when one is (or the
audit can't run at all), 2 for a usage error. WARN and UNKNOWN (a check that couldn't
complete, e.g. access denied) exit 0 unless --fail-on lowers the bar: --fail-on unknown
also fails on UNKNOWN, and --fail-on warn on any finding that isn't OK. The report is
printed, or written to stdout with --json, whatever the exit code.

Examples:
  cargoship fleet lock-status s3://backups/nas
  cargoship fleet lock-status s3://backups/nas --json
  cargoship fleet lock-status s3://backups/nas --fail-on warn   # CI: fail on anything not OK

```
cargoship fleet lock-status S3_URL [flags]
```

### Options

```
      --fail-on string   Lowest severity that exits 1: critical, unknown (a check that couldn't complete) or warn (default "critical")
  -h, --help             help for lock-status
      --json             Emit the posture report as JSON
      --profile string   AWS profile for the S3 target (not CPU profiling, which is --cpu-profile)
      --region string    AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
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

