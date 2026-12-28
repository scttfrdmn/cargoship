## cargoship fleet monitor

Watch a fleet and alert when a writer goes stale or unhealthy (#630)

### Synopsis

Periodically read every writer's heartbeat under a fleet prefix and fire a
stale-writer alert for any writer that has not checked in within the freshness
threshold — a writer that is down, stuck, or offline can't report on itself, so this
runs on the control side. Each pass also evaluates budgets, so both fleet-freshness
and budget alerts go out through the same configured channels (see 'cargoship alerts').

S3_URL is as for 'fleet status': s3://BUCKET for agents run with --config-url.

A writer with objects under writers/&lt;id&gt;/ but no usable heartbeat (none, or one
that doesn't parse, or an id no agent can have, #2305) can't report its
freshness, so it is stale too, with one exception. An agent writes its first heartbeat when its first backup ends, so a
new writer is in its first backup, not stale, while it has no heartbeat, no
completed backup, and has written an object within the threshold. Once its
uploads stop for longer than the threshold, it is stale. A first backup can't
resume, so each restart starts another upload. Two restarts (a reboot and a
container update) are tolerated; a writer with four or more uploads and no
final manifest, the one in progress and three restarts, is stale whatever
their age, as the agent may be crash-looping (#1614).

A writer's age is taken from the earlier of the heartbeat's updated_at, on the
writer's clock, and when S3 stored it, on S3's, so a writer whose clock runs
ahead can't look fresh (#1418).

A writer whose heartbeat reports a cycle longer than half the threshold is
given twice its cycle instead, at most 7 days, so one that backs up every 6h
isn't stale between cycles (#1612). The cycle is its signed config's
scan_interval (scan_interval_seconds), or, for an agent with no signed
config, the cycle it runs (cycle_interval_seconds). An agent before v0.52.0
reports neither, so for such a fleet give --threshold more than its longest
scan_interval.

A writer that checks in on time can still be failing, so a fresh heartbeat is
checked too, and alerted on as unhealthy (#1420), when:
  - it reports a config_error: its last config pull was refused, and it runs
    the last config it adopted;
  - a source has had no successful backup for longer than the threshold, or
    has none recorded (an agent records successes only since it started);
  - it lists no sources;
  - its clock ran more than 5m ahead of S3's when it wrote the heartbeat.
A source that failed its last cycle but succeeded within the threshold is
logged as degraded, not alerted on.

A writer that isn't unhealthy, but whose last cycle warned, is alerted on as
warned (#2327): a source's cycle worked around a problem without failing, such
as files it left out because they vanished or changed while it read them
(#1766), which the next cycle stores unless they change again. 'fleet status'
shows such a writer HEALTHY yes, with the warning as its LAST ERROR (amber). A
writer's config_warning (#1612), which says why it doesn't cycle on the
interval it was given, is logged, not alerted on, and so is a source's note.

Without --once, the monitor remembers the instance_id each writer's heartbeat
carries, which an agent draws each time it starts (#1613). A new one is logged
as a restart. One that comes back after another is two agents running as one
writer, taking turns writing its heartbeat, so the writer is alerted on, and
stays unhealthy until the threshold has passed since one last came back. The
monitor sees only the heartbeat that is there when a pass reads it, so whether
it notices two agents depends on when it samples: it must read one agent's
heartbeat, then the other's, then the first's again. Two agents that write at
nearly the same time, or a monitor that checks much less often than they
cycle, can go unnoticed for a long time: an alert means two agents, but no
alert doesn't mean one.

--interval is how often the monitor checks the fleet, 1m or more: a shorter
one is raised to 1m, with a warning. A --once run makes one pass, so it
refuses --interval, exit 2 (#2316).

A pass that finds no writer at all fails and alerts too (#1421): the URL is
usually wrong. For a prefix below the bucket root it prints the bucket-root
URL that --config-url agents report under. --allow-empty accepts an empty
fleet, for one whose agents haven't reported yet.

The monitor can't check a writer it can't read, so it alerts on that too
(#2304), with or without --once:
  - a writer whose heartbeat exists but can't be read: for lack of
    s3:GetObject on writers/&lt;id&gt;/status.json or, for a fleet with a KMS key,
    kms:Decrypt on that key (#1212), or for another error, such as throttling;
  - a pass whose listing of the writers fails, such as with no s3:ListBucket.
    Such a pass still checks the budgets.
An alert names the permission only when AWS refused the request (AccessDenied);
for any other error it names the error. It alerts as well on a pass whose
budget check fails (#2352): the budget store can't be read, a budget can't be
checked, or a budget alert failed to send, so no budget alert would go out.
Each pass logs "fleet check complete" with how many writers it found, and how
many were stale, unhealthy, unreadable and warned.

Alerts are de-duplicated by the alert cooldown: a writer alerts at most once per
cooldown window for each condition. The cooldown is kept in a file in this host's
data directory, so --once runs from cron share it; it is per host or container, and
one whose data directory isn't kept starts each run with none. With no alert channel
configured, this still logs the fleet
state on every pass. Runs on an interval; --once does a single pass (for cron), and
exits 1 when a writer is stale, unhealthy, unreadable or warned, the writers
can't be listed, no writer is found, or an alert or budget check fails.

Examples:
  cargoship fleet monitor s3://backups/nas --threshold 2h --interval 15m
  cargoship fleet monitor s3://backups/nas --once

```
cargoship fleet monitor S3_URL [flags]
```

### Options

```
      --allow-empty          Accept a fleet with no writers yet, instead of failing the check and alerting
  -h, --help                 help for monitor
      --interval duration    How often to check the fleet (default 15m0s)
      --once                 Run a single check and exit (for cron / testing)
      --profile string       AWS profile for the S3 target (not CPU profiling, which is --cpu-profile)
      --region string        AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --threshold duration   Age since last check-in after which a writer is considered stale, or twice the cycle its heartbeat reports when that is longer (default 2h0m0s)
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

