## cargoship alerts

Manage budget alert notifications

### Synopsis

Configure and test budget alert notifications.

Budget alerts support multiple notification channels:
- Webhooks (HTTP POST with JSON payload)
- CloudWatch (AWS CloudWatch metrics and alarms)
- Email (SMTP with TLS encryption)
- Slack (webhook integration with rich formatting)

Features:
- Configure multiple notification channels
- Test alert delivery before enabling
- View current alert configuration
- Enable/disable specific channels

Examples:
  # Show current alert configuration
  cargoship alerts config

  # Configure email notifications. The SMTP password isn't saved: set
  # CARGOSHIP_SMTP_PASSWORD in the environment of every process that sends alerts
  cargoship alerts configure email \
    --smtp-host smtp.gmail.com \
    --smtp-port 587 \
    --smtp-username alerts@example.com \
    --smtp-from "cargoship@example.com" \
    --recipients admin@example.com,ops@example.com

  # Configure Slack notifications. The webhook URL isn't saved either: set
  # CARGOSHIP_SLACK_WEBHOOK_URL in the environment of every process that sends alerts
  cargoship alerts configure slack \
    --webhook-url "https://hooks.slack.com/services/T00/B00/abc123" \
    --channel "#cargoship-alerts" \
    --username "CargoShip Monitor"

  # Test alert delivery
  cargoship alerts test

  # Enable/disable specific channels
  cargoship alerts enable email
  cargoship alerts disable slack


```
cargoship alerts [flags]
```

### Options

```
  -h, --help   help for alerts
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

