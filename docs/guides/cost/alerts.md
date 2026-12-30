# Alerts & notifications

When a [budget](/guides/cost/budgets) crosses its alert threshold, its hard
limit, or is projected to pass that limit within 30 days, CargoShip can notify
you over four channels:
email (SMTP), Slack, custom webhooks, and AWS CloudWatch. Alerts are delivered
independently — one channel failing doesn't block the others.

::: warning A cost alert isn't judged on the budget's window
A cost alert compares the project's cumulative recorded spend with the limit:
the figures of `budget status`'s cost section, its 30-day projection included.
The [budget gate](/guides/cost/budgets#the-budget-gate) enforces the limit on
the budget's [window](/guides/cost/budgets#budget-windows), from the accrual
ledger. So an upload can be refused with no alert sent first, and an alert can
fire while the gate still lets uploads through
([#1478](https://github.com/scttfrdmn/cargoship/issues/1478) moves the status
to the ledger). A volume alert is judged on the volume quota's own figure,
which is what's enforced.
:::

Alerts aren't sent by a background service. Budget alerts are checked by the
process that records spend, right after an `upload`, `create upload`, `migrate`,
`sync`, `resume` or
`ghostship run` cycle completes. Each such run checks the budget of the project
it recorded spend for, if that project has one, and the global budgets
(`budget set --global`), if any is set, as the budget store holds them when
the run records its spend: a long-running `ghostship run` checks a budget set
after it started. A run that finds a budget past a threshold sends each alert
unless the cooldown described below holds it back. It also logs each alert as a
warning on stderr, even with no channel configured. The log's cooldown is the
process's own, not shared with other processes: each `upload` warns about each
alert it finds, whatever a cron job or a daemon on the host has sent, and a
long-running `ghostship run` warns once per cooldown period, logging a repeat
within it at debug level.
Stale-writer alerts come from `cargoship fleet monitor`. Nothing is sent
between those runs.

::: warning Opt-in, off until you configure a channel
Every alert channel is **off until you configure it**, so CargoShip sends nothing
outbound by default. `alerts configure <channel>` turns that channel **on
immediately**; `alerts disable` turns it off again. Test a channel
(`alerts test --channel …`) right after configuring it. See
[Security best practices](#security) below.
:::

Each channel takes only its own flags:
- `--smtp-*` and `--recipients` for `email`
- `--webhook-url` for `slack` and `webhook`
- `--channel` and `--username` for `slack`
- `--namespace` for `cloudwatch`

Since v0.54.0, another channel's flag is a usage error (exit `2`), and nothing
is saved. Before, it was accepted and dropped: `alerts configure cloudwatch
--smtp-host …` exited `0`
([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)). A flag given its
default asks for nothing, so it is taken: `alerts configure cloudwatch
--smtp-use-tls` (the default is `true`) runs, and `--smtp-use-tls=false`, which
asks for plain SMTP, exits `2`. Before v0.56.0 both exited `2`
([#2893](https://github.com/scttfrdmn/cargoship/issues/2893)).

::: danger Secrets aren't saved: set them in the environment
`--smtp-password` and `--webhook-url` are used only by the command you type them
into; they are never written to disk. Every process that sends alerts (the
`upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run`
processes, and `fleet monitor`) must find them
in its environment instead:

| Variable | Channel |
|---|---|
| `CARGOSHIP_SMTP_PASSWORD` | email |
| `CARGOSHIP_SLACK_WEBHOOK_URL` | Slack |
| `CARGOSHIP_WEBHOOK_URL` | custom webhook |

Without them, Slack and webhook channels can't deliver, and nor can email to a
server that needs a password; you just won't see the alert arrive. Typing `--smtp-password` on a command line also puts the password in your
shell history; prefer setting the variable from a secrets manager.
:::

For the full flag list, see the [cost command reference](/reference/commands/cost).

## Alert types and severities

Alerts fire on these conditions:

| Type | Fires when |
|------|-----------|
| `cost_threshold` | Spend crosses the cost alert threshold (e.g. 80%) |
| `volume_threshold` | Volume crosses the volume alert threshold (e.g. 75%) |
| `cost_over_budget` | Spend exceeds the maximum budget |
| `volume_over_quota` | Volume exceeds the maximum quota |
| `budget_projection` | At the burn rate over the project's history, spend passes the budget within 30 days |
| `volume_projection` | At the volume rate over the project's history, volume passes the quota within 30 days |
| `stale_writer` | Sent by `fleet monitor`, per writer: a fleet writer's heartbeat is overdue, or a writer with data has none or an unparseable one. Since v0.51.0 also a writer that checks in but is unhealthy (a refused config, a source with no successful backup within `--threshold`, no sources, or a clock more than 5 minutes ahead of S3's), and a pass that finds no writers at all, unless `--allow-empty` is passed. Since v0.54.0 also a writer whose heartbeat exists but can't be read (no `s3:GetObject`, no `kms:Decrypt`, or another error), a pass whose listing of `writers/` fails, so no writer can be checked ([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)), and a writer that checks in healthy but whose source's last cycle warned, with severity `warning` ([#2327](https://github.com/scttfrdmn/cargoship/issues/2327)). Since v0.54.0 also a pass whose budget check fails: the budget store can't be read, a budget can't be checked, or a budget alert failed to send, so no budget alert would go out ([#2352](https://github.com/scttfrdmn/cargoship/issues/2352)). See [What fleet monitor alerts on](/enterprise/ghost-ship#what-fleet-monitor-alerts-on). |

Each carries a severity: `info` (below threshold), `warning` (past threshold,
under max), or `critical` (over max / action required). A cost alert's spend is
the net spend the budget is enforced on; with savings from
[contract pricing](/guides/cost/pricing#contract-pricing), the email and Slack
text add the list and savings (`$1125.45 net (list $1250.50, savings $125.05)`),
and the webhook JSON carries `current_spend_list_net`. Slack messages are
color-coded by severity.

Alerts cover each project budget and the org-wide ceiling (`budget set --global`,
cost and volume). A global alert has `is_global: true` and no project; global
alerts are on by default.

A budget's cost and volume are checked apart, and each sends its worst alert:
over the limit, else past the threshold, else projected to pass the limit. A
budget at 85% of its cost budget and over its volume quota sends the
`volume_over_quota` critical first, then the `cost_threshold` warning. Before
v0.52.0 the cost check came first and was the only one sent, so the volume
critical was never raised.

## Email (SMTP)

```bash
cargoship alerts configure email \
  --smtp-host smtp.gmail.com \
  --smtp-port 587 \
  --smtp-username alerts@example.com \
  --smtp-password "your-app-password" \
  --smtp-from "cargoship@example.com" \
  --recipients admin@example.com,finance@example.com
```

| Flag | Notes |
|------|-------|
| `--smtp-host` / `--smtp-port` | Server and port. `587` for TLS (STARTTLS), `465` for SSL |
| `--smtp-username` / `--smtp-password` | Auth credentials (the password isn't saved; set `CARGOSHIP_SMTP_PASSWORD`) |
| `--smtp-from` | From address |
| `--recipients` | Comma-separated recipient list |
| `--smtp-use-tls` | TLS on by default (`true`) |

::: details Provider-specific setup (Gmail, Office 365, AWS SES)
**Gmail** requires an App Password, not your account password. Enable 2-Step
Verification, then generate an App Password for "Mail" and use it as
`--smtp-password`.

**Office 365**: `--smtp-host smtp.office365.com --smtp-port 587`.

**AWS SES**: `--smtp-host email-smtp.<region>.amazonaws.com --smtp-port 587`,
using SES SMTP credentials. Verify the sender address/domain and move out of the
SES sandbox for production.
:::

## Slack

```bash
cargoship alerts configure slack \
  --webhook-url "https://hooks.slack.com/services/T00/B00/abc123" \
  --channel "#cargoship-alerts" \
  --username "CargoShip Monitor"
```

Create the webhook URL in your Slack workspace under **Incoming Webhooks**
(`https://api.slack.com/apps` → create app → activate Incoming Webhooks → add to
a channel). `--channel` and `--username` are optional overrides. The URL isn't
saved; set `CARGOSHIP_SLACK_WEBHOOK_URL` wherever alerts are sent.

## Custom webhook

Send alerts as an HTTP POST with a JSON body to any endpoint:

```bash
cargoship alerts configure webhook \
  --webhook-url "https://your-server.com/api/alerts"
```

The URL isn't saved; set `CARGOSHIP_WEBHOOK_URL` wherever alerts are sent. There
is no option for custom request headers, so authenticate the endpoint with a
secret in the URL or at a proxy in front of it.

The payload is a JSON `POST` with the alert type, severity, project ID, cost and
volume metrics, a recommendation, and an `action_required` flag:

```json
{
  "id": "alert-1733745000",
  "timestamp": "2026-07-21T10:30:00Z",
  "type": "cost_over_budget",
  "severity": "critical",
  "project_id": "genomics-2026",
  "max_budget": 1000.00,
  "current_spend": 1050.00,
  "budget_used_percent": 105,
  "threshold_percent": 80,
  "recommendation": "Halt operations or increase budget",
  "action_required": true
}
```

`budget_used_percent` and `threshold_percent` are percents: the share of the
budget used, and the budget's cost alert threshold (`--cost-alert 0.8` is 80).
A volume alert has `volume_used_percent` and `volume_threshold_percent`. A
threshold of 0, no threshold alert, is left out.

## CloudWatch

```bash
cargoship alerts configure cloudwatch --namespace "CargoShip/Production"
```

`--namespace` defaults to `CargoShip/Budget`. Each alert publishes one metric to
it, which you can alarm on with `aws cloudwatch put-metric-alarm`:

| Alert types | Metric | Unit | Dimensions |
|---|---|---|---|
| `cost_threshold`, `cost_over_budget` | `BudgetUsagePercent` | Percent | `AlertType`, `ProjectID` |
| `volume_threshold`, `volume_over_quota` | `VolumeUsagePercent` | Percent | `AlertType`, `ProjectID` |
| `budget_projection` | `BudgetProjectedPercent` | Percent | `AlertType`, `ProjectID` |
| `volume_projection` | `VolumeProjectedPercent` | Percent | `AlertType`, `ProjectID` |
| `stale_writer` | `WriterStaleSeconds` | Seconds | `AlertType`, `WriterID` |

The projected metrics are the projected spend or volume as a percentage of the
limit, so they are over 100 when the projection passes it. A global alert has
no `ProjectID` dimension. Requires `cloudwatch:PutMetricData` in your IAM policy.

## Test, enable, disable

Configuring a channel stores its settings (not its secrets) and turns it on. Test
it straight away; `alerts disable` turns a channel off without losing its
settings, and `alerts enable` turns it back on.

```bash
# Test all configured channels
cargoship alerts test

# Test one channel at a specific severity
cargoship alerts test --channel email --severity critical

# Enable / disable a channel
cargoship alerts enable email
cargoship alerts disable slack

# Review current configuration (secrets masked)
cargoship alerts config
```

A failed test prints the underlying error (e.g. SMTP `535 Authentication
failed`) with troubleshooting hints — much faster than waiting for a real alert
that never arrives.

A test passes only when every enabled channel delivered it, and it names those
channels. Since v0.51.0 it fails (exit 1) when no channel is enabled, and names
each enabled channel it couldn't try and why. The commonest reason is a Slack or
webhook URL that isn't in the environment: those URLs are never stored, so a
later process needs `CARGOSHIP_SLACK_WEBHOOK_URL` or `CARGOSHIP_WEBHOOK_URL`.
The test used to report success with nothing sent.

`alerts configure`, `enable` and `disable` print what they changed only once it's
saved. A Slack channel configured earlier no longer blocks saving the others in a
process without its URL. `alerts configure --smtp-port` must be 1-65535 (exit `2`);
before v0.52.0 any number was saved.

`alerts config` says, for an enabled Slack or webhook channel, whether its URL
variable is set where you run it, and warns when it isn't: without it, that
channel's alerts are skipped. Before v0.52.0 Slack always showed
`Webhook: (configured)`, and the webhook channel said nothing when its URL was unset.

Delivery errors name a Slack or webhook endpoint by scheme and host only, such
as `https://hooks.slack.com`. The path and query, which carry the webhook's
secret, never appear in an error or in `alerts config` output, so the logs of
a long-running `fleet monitor` stay safe to share.

::: tip Cooldown prevents spam
Alerts have a 24-hour cooldown, per project (or global budget, or fleet
writer), alert type and channel, so a project sitting just over a threshold
doesn't notify on every check. No command changes the cooldown.

Since v0.52.0 the cooldown is per alert type. An 80% `cost_threshold` warning no
longer holds back the project's `cost_over_budget` critical, and a writer's
`stale_writer` alert no longer holds back the budget alerts of the project with
the same name (a ghostship writer's budget project is its writer id). Each
global budget has a cooldown of its own: the `budget set --global` ceiling, and
the legacy monthly budget or the active budget period. A monthly budget's or a
budget period's cooldown is per period, so an alert sent at the end of one
month doesn't hold back the next month's. The `stale_writer`
alerts about a writer each have their own cooldown, one per condition (stale,
no usable heartbeat, unhealthy, unreadable heartbeat, warned), as do an
empty-fleet alert and a failed listing's alert. An unhealthy
alert doesn't hold back the writer's stale alert when its host stops reporting.

Since v0.52.0 a channel's cooldown is kept in a file, so the processes on one
host share it. Each `upload` or `fleet monitor --once` run from cron is held by
the alerts the runs before it sent. A long-running `fleet monitor` or
`ghostship run` re-reads the file when it changes, so it is held by an alert a
cron run sent after it started.

The file is in this host's data directory (`~/.cargoship/`, or
`$XDG_DATA_HOME/cargoship/`), one per budget store:
`alert_cooldowns-<hash>.json`, the hash naming the store (a local store's file,
or an `s3://` store's bucket and prefix). It is per host or container: a budget
store on NFS or EFS, or in S3, shares the budgets between hosts, but not the
cooldown. A host or container whose data directory isn't kept (a container
without a volume for it) starts each run with no cooldown and sends every alert
it finds. Each entry expires after the cooldown period of the process that sent
the alert. An entry dated in the future (the clock was set back) is dropped. A
file that can't be read is logged and holds nothing back. Since v0.57.0
([#3067](https://github.com/scttfrdmn/cargoship/issues/3067)) that includes a
file over 256 MiB, which is not read at all, so a planted multi-GB one can't
exhaust a process's memory; the next alert a channel delivers replaces it.
Deleting the file
clears every cooldown; a running process clears its own when it next checks.

The cooldown is tracked per channel and starts only when that channel delivers.
If an alert fails, for example because Slack is unreachable, the next check
retries it, and channels that already delivered aren't sent the alert again.
:::

## Troubleshooting

- **Email auth fails** — for Gmail confirm you're using an App Password; check the
  port (587 TLS vs 465 SSL) and that outbound SMTP isn't firewalled.
- **Slack test passes but no message** — verify the webhook URL and that the
  channel name includes `#`; regenerate the webhook if it was revoked.
- **No alert arrives at all** — check that the channel's secret variable
  (`CARGOSHIP_SMTP_PASSWORD`, `CARGOSHIP_SLACK_WEBHOOK_URL`,
  `CARGOSHIP_WEBHOOK_URL`) is set in the environment of the process that records
  spend, such as the cron job or the ghostship container, not just in your shell.
- **Webhook 401/403** — the webhook sends no custom headers; put the credential in
  the URL or authenticate at a proxy.
- **CloudWatch metrics missing** — confirm `cloudwatch:PutMetricData` permission
  and that `AWS_REGION` matches where you're looking.

## Security

::: tip
- **Test each channel as soon as you configure it**, since configuring turns it on.
- **Never commit credentials.** SMTP passwords and webhook URLs are secrets — pass
  them from a secrets manager through the environment variables above, not on a
  command line or in a checked-in file.
- **Use a dedicated sender** (`cargoship-alerts@…`) and a dedicated Slack channel,
  not a personal account or a busy general channel.
- **Keep TLS on** for email and HTTPS for webhooks; authenticate webhook
  endpoints and rotate credentials periodically.
- **Layer channels**: email for the record, Slack for team visibility, CloudWatch
  for monitoring integration.
:::

## See also

- [Budgets & volume quotas](/guides/cost/budgets) — the limits alerts fire on.
- [Cost management & reporting](/guides/cost/management) — forecasts behind projection alerts.
- Reference: [Cost, budget & alerts commands](/reference/commands/cost).
