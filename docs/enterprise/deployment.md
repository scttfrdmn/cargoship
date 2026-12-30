# Deployment guide

Running CargoShip in production — CI/CD, EC2, cron, or a scheduled batch host.
This covers the IAM policy, system sizing, credential setup, workload-based
tuning, and a go-live checklist. For unattended backup agents on NAS hardware, see
[Fleet mode (ghostship)](/enterprise/ghost-ship).

## IAM permissions

Grant the minimum S3 actions plus the multipart actions CargoShip relies on:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "s3:PutObject", "s3:GetObject", "s3:DeleteObject",
        "s3:ListBucket", "s3:GetBucketLocation", "s3:GetEncryptionConfiguration",
        "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
        "s3:ListBucketMultipartUploads"
      ],
      "Resource": [
        "arn:aws:s3:::your-bucket-name",
        "arn:aws:s3:::your-bucket-name/*"
      ]
    }
  ]
}
```

If you upload with `--tag-chunks`, so that
[lifecycle templates](/guides/cost/lifecycle) can tier your chunks, add
`s3:PutObjectTagging`: S3 denies a tagged upload without it. A default upload
sends no tags and doesn't need it.

Add `kms:GenerateDataKey`, `kms:Decrypt`, and `kms:DescribeKey` for encryption
(see [Security model](/project/security)), `cloudwatch:PutMetricData` for metrics,
and the S3 lifecycle actions if you manage policies with
[`cargoship lifecycle`](/guides/cost/lifecycle).

## System sizing

| Tier | CPU | RAM | Network |
|------|-----|-----|---------|
| Minimum | 2 cores | 4 GB | 10 Mbps |
| Recommended | 8+ cores | 16 GB | 1 Gbps |
| High performance | 16+ cores | 32 GB+ | 10 Gbps |

CargoShip is statically linked with minimal dependencies. Memory scales with chunk
size × workers, so size RAM to your chosen concurrency. Allow HTTPS (443) egress to
S3 endpoints.

## Credentials

CargoShip uses the standard AWS credential chain — no CargoShip-specific setup.

```bash
# CI/CD: environment variables
export AWS_REGION=us-west-2
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...

# Local: named profile
export AWS_PROFILE=production AWS_REGION=us-west-2

# EC2: use an instance profile — nothing to configure
```

Without a region from `--region`, the environment or your profile, CargoShip uses the
config file's `aws.region`, then the bucket's own region.

The config file is read for only a few keys: `aws.region`, `aws.profile`,
`storage.default_storage_class`, `storage.kms_key_id`, `storage.sse_encryption`,
`security.require_encryption`, `cost_control.budget_store_location`,
`cost_control.require_live_pricing`, `cost_control.upload_history_location`,
`cost_control.pricing` and `magika.*`. See
[Which keys are read](/reference/configuration#which-keys-are-read). [`cargoship setup`](/guides/config/setup) writes them, or start from
`cargoship config --generate > new.yaml` (don't redirect it over an existing file).
See [Config files & precedence](/guides/config/files).

## Workload-based tuning

Leave [shard count on auto](/guides/features/sharding) unless you're benchmarking.
The main levers are compression level and network-matched concurrency.

- **Many small files** — group aggressively, high compression:
  `--compression-level 9`.
- **Mixed dataset** — omit `--compression-level` entirely. Content-aware
  selection picks per chunk, which a single pinned level cannot; tag `--project`
  for cost tracking.
- **Few large / already-compressed files** — pin a fast level:
  `--compression-level 1`.

Match parallelism to your uplink: residential broadband wants a small shard count,
a datacenter link can drive many. See [Performance tuning](/guides/features/optimization).

### Storage class by access pattern

| Class | Best for |
|-------|----------|
| STANDARD | Active data, frequent access |
| STANDARD_IA | Infrequent access (monthly) |
| GLACIER_IR / GLACIER | Long-term archive, rare access |
| DEEP_ARCHIVE | Compliance / cold archive (slow, cheap) |

Assign per chunk by file age with [tier-aware storage](/guides/features/tiering).

## Observability

Enable Prometheus metrics and OpenTelemetry tracing per run:

```bash
cargoship upload ./data s3://my-bucket/archives/ \
  --prometheus-addr localhost:9090 \
  --tracing --tracing-exporter otlp --tracing-endpoint http://localhost:4318
```

The metrics and pprof endpoints are unauthenticated, so CargoShip refuses to bind them
to a non-loopback address (such as `:9090`) unless you pass
`--allow-public-observability`. See
[Observability & tracing](/guides/features/observability) for the exporters and metric
names.

### Logs

Logs, warnings and the error line a command exits with go to stderr. stdout carries
each command's results and its `--json` output.

- **Interactive commands**, every command but the two agents, log in a text format for
  people: `8:33PM ERRO cargoship 🚢 : error executing command, quitting error="…"`.
  Its layout isn't a contract, so don't parse it. Since v0.52.0 an error raised before
  a command starts, such as an unknown flag, an argument count or an unknown
  `--context`, is logged the same way
  ([#1651](https://github.com/scttfrdmn/cargoship/issues/1651)). Before, it was logged
  as `2026/12/04 20:33:00 ERROR …`.
- **The agents**, [`ghostship run`](/enterprise/ghost-ship) and `fleet monitor`, log in
  logfmt: one record per line, as `key=value` pairs. It is their machine format. Read
  it with a logfmt parser, such as Loki's `| logfmt`. CloudWatch Logs Insights
  discovers fields only in JSON logs and AWS services' logs, so extract them with its
  `parse` command. A record looks like this:

```text
time=2026-12-07T16:47:09.123-08:00 level=WARN msg="config refresh refused; keeping last-good" component=ghostship writer_id=lab-nas-1 err="…"
```

| Field | Value |
|-------|-------|
| `time` | When the record was written: RFC 3339, with milliseconds and the zone offset. |
| `level` | `INFO`, `WARN` or `ERROR`. |
| `msg` | What happened, in words. |
| `component` | `ghostship` for `ghostship run`, `fleet-monitor` for `fleet monitor`. |
| `writer_id` | In `ghostship run`, on every record: the writer's ID, or `(single-writer)` for an agent run without one. In `fleet monitor`, on a record about one writer: that writer. |

Other keys follow, named for what they hold, such as `err`, `version` and `source`. A
value is quoted when it's empty, or when it has a space, a quote, an `=`, a control
character below U+0020 such as a newline or a tab, or a non-ASCII character that isn't
printable in it.

Within 0.x this format is stable only as far as this section says. The fields in the
table keep their names and meanings. A release may add keys, and may reword a `msg`, so
match on the fields, not on the wording.

Not every line an agent writes is logfmt, and these lines aren't part of the format:

- `ghostship run`'s startup lines, written before its logger exists, are plain text:
  `warning: …`, including the warning that it runs without the writer lock, and
  `config error: <field>: <message>`.
- The error line an agent exits with is in the interactive format.
- Lines logged by the library code a cycle runs, such as the S3 uploader's, are in the
  interactive format.

## Scheduled runs

- **Back up a directory repeatedly with `cargoship sync`**, which uploads only new and
  changed files as a new version. `upload` in cron makes a full new upload every run.
- **If you do run `upload` from a script, pass `--resume`.** Without a terminal there is
  no resume prompt, so an interrupted upload is otherwise abandoned (and billed) and the
  next run starts over.
- **Check the exit code.** `1` is a runtime failure, `2` a bad command line, and `75` a
  restore still waiting on Glacier. See [Exit codes](/reference/exit-codes).
- **Budgets** are checked by `upload`, `sync` and `resume` (against `--project` and the
  global ceiling) and by every fleet cycle, since v0.46.0. A budget store that exists but
  can't be read stops the run (`--ignore-budget` overrides).

## Go-live checklist

- [ ] IAM policy applied and verified (`aws sts get-caller-identity`).
- [ ] The bucket exists, and its region is the one you pass (or leave to the bucket).
- [ ] `cargoship config --validate-detailed` passes, with no unread keys you meant to set.
- [ ] A test upload round-trips: `upload`, then `verify --deep` (plain `verify` reads only
      the manifest), then `restore --all` into an empty directory.
- [ ] Budget and alerts configured if spend needs bounding
      ([Budgets](/guides/cost/budgets)).
- [ ] Encryption enabled if data is sensitive (`--kms-key-id --encrypt-manifest`).
- [ ] Monitoring wired up (Prometheus / CloudWatch) for scheduled runs.

## See also

- [Install](/start/install) · [AWS setup & credentials](/start/aws-setup).
- [Security model](/project/security).
- [Troubleshooting](/reference/troubleshooting).
- [Fleet mode overview](/enterprise/).
- [Recovery & operations runbook](/reference/recovery).
