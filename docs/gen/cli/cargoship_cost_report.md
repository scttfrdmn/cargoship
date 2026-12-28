## cargoship cost report

Generate cost report

### Synopsis

Generate detailed cost report for a time period or compliance report.

Standard mode (default):
  Shows total costs, breakdown by service/region, trends, and recommendations.

Compliance mode (--format compliance):
  Generates an NSF or NIH data-management compliance report for a specific
  budget/project, including data provenance, reproducibility info, and DMP.

Examples:
  # Monthly report
  cargoship cost report --period month

  # Export report to file
  cargoship cost report --period month --output report.json

  # NSF compliance report
  cargoship cost report --budget my-project-id --grant NSF-2024-12345 --format compliance

  # NIH compliance report (text)
  cargoship cost report --budget my-project-id --grant R01-GM123456 --format compliance --agency NIH --text


```
cargoship cost report [flags]
```

### Options

```
      --agency string   Funding agency for compliance report (NSF or NIH) (default "NSF")
      --budget string   Budget/project ID for compliance report
      --format string   Output format: compliance (enables compliance report mode)
      --grant string    Grant/award number (e.g., NSF-2024-12345, R01-GM123456)
  -h, --help            help for report
      --output string   Output file path (default: stdout)
      --period string   Report period (today, week, month, last_month) (default "month")
      --text            Render compliance report as human-readable text (default: JSON)
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --json                         Output as JSON
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

