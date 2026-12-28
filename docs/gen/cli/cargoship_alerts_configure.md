## cargoship alerts configure

Configure alert notification channels

### Synopsis

Configure specific alert notification channels.

Supported channels:
- email:    SMTP email notifications with TLS
- slack:    Slack webhook notifications
- webhook:  Custom HTTP webhook
- cloudwatch: AWS CloudWatch integration

Each channel takes only its own flags: --smtp-* and --recipients are email's,
--webhook-url slack's and webhook's, --channel and --username slack's, and
--namespace cloudwatch's. Another channel's flag exits 2.

Secrets aren't saved. --smtp-password and --webhook-url are used only by this
command; every process that sends alerts reads them from its environment:
CARGOSHIP_SMTP_PASSWORD (email), CARGOSHIP_SLACK_WEBHOOK_URL (slack) and
CARGOSHIP_WEBHOOK_URL (webhook).

Examples:
  # Configure email (the password comes from CARGOSHIP_SMTP_PASSWORD)
  cargoship alerts configure email \
    --smtp-host smtp.gmail.com \
    --smtp-port 587 \
    --smtp-username alerts@example.com \
    --smtp-from "cargoship@example.com" \
    --recipients admin@example.com,ops@example.com

  # Configure Slack
  cargoship alerts configure slack \
    --webhook-url "https://hooks.slack.com/services/..." \
    --channel "#cargoship-alerts"

  # Configure a custom webhook
  cargoship alerts configure webhook --webhook-url "https://alerts.example.com/hook"


```
cargoship alerts configure <channel> [flags]
```

### Options

```
      --channel string         Slack channel (e.g., #cargoship-alerts)
  -h, --help                   help for configure
      --namespace string       CloudWatch namespace (default "CargoShip/Budget")
      --recipients strings     Email recipients (comma-separated)
      --smtp-from string       From email address
      --smtp-host string       SMTP server hostname
      --smtp-password string   SMTP password, for this command only: not saved, so set CARGOSHIP_SMTP_PASSWORD where alerts are sent (a password on the command line also lands in shell history)
      --smtp-port int          SMTP server port (default 587)
      --smtp-use-tls           Use TLS encryption (default true)
      --smtp-username string   SMTP username
      --username string        Slack bot username (default "CargoShip Monitor")
      --webhook-url string     Webhook URL, required for slack and webhook; for this command only: not saved, so set CARGOSHIP_SLACK_WEBHOOK_URL (slack) or CARGOSHIP_WEBHOOK_URL (webhook) where alerts are sent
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

