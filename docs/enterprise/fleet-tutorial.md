# Tutorial: stand up a fleet

This is an end-to-end, task-oriented walkthrough for running CargoShip in **fleet
mode**: unattended, write-only backup agents (`cargoship ghostship run`), with one
control machine you operate from and any number of boxes (NAS, lab servers,
workstations). Each box backs up its own data to a shared S3 bucket without being
able to read, decrypt, or delete anyone else's. For the concepts and reference
detail behind each step, see [Fleet mode (ghostship)](/enterprise/ghost-ship).

By the end you will have: a signing key, one deployed writer backing up on a schedule
from a signed config it pulls from S3, fleet-wide visibility, and a tested recovery
path.

## Model in one picture

- **Control machine** (you): holds the config-signing **private** key and a
  delete-capable identity for retention. Signs configs, watches the fleet, prunes.
- **Each writer**: holds only a **write-only** IAM identity and the signing **public**
  key. Pulls its signed config from S3, backs up its own `writers/<id>/` prefix, and
  reads back only its own manifests, by exact name.
- **The bucket**: one bucket, two prefixes per writer — `<base>/fleet/<id>/`
  (operator-written config, agent-read-only) and `writers/<id>/` (agent-written data).
  The data prefix is at the **bucket root**, not under the base
  ([#958](https://github.com/scttfrdmn/cargoship/issues/958)), so this tutorial points
  the read-side commands at `s3://backups`.

Trust rests on absence: the writer's policy has no `s3:DeleteObject`, no `kms:Decrypt`
of its own (only the one S3 makes on its behalf, for an SSE-KMS multipart upload and to
decrypt the manifests it reads), and no access to other writers. It can list its own
prefix and read its own manifests by exact name; it can't read any chunk or
direct-upload file, delete anything, or reach another writer. With
`encrypt_manifest: true` it can't open its manifests. A compromised writer can create or
overwrite objects in its own prefix; step 8 makes that history tamper-resistant.

## 0. Prerequisites

- CargoShip installed on the control machine and on each writer box ([install](/start/install)).
- An S3 bucket for the fleet, and (recommended) a dedicated KMS key.
- On the control machine, AWS credentials that can create the writer identities (or
  your own IAM tooling).

## 1. Create the fleet signing key (once)

The operator signs every config; agents verify against the public half.

```bash
cargoship ghostship config-keygen --out ./fleet-keys
# writes ./fleet-keys/config-signing-private.pem (keep secret)
#    and ./fleet-keys/config-signing-public.pem
```

Keep the private key on the control machine (a secrets manager is ideal). The public
key is safe to distribute — it only lets an agent *verify*.

## 2. Scaffold a writer bundle

`init` generates everything one writer needs, and makes **no AWS calls**:

```bash
cargoship ghostship init s3://backups/nas \
  --writer-id lab-nas-1 \
  --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd-1234 \
  --public-key ./fleet-keys/config-signing-public.pem \
  --out ./lab-nas-1
```

The `./lab-nas-1/` bundle contains:

| File | Purpose |
| --- | --- |
| `iam-policy.json` | The **write-only** IAM policy for this writer. |
| `bucket-lifecycle.json` | Bucket rule that aborts incomplete multipart uploads. Apply once per bucket — the writer's own IAM cannot ([#715](https://github.com/scttfrdmn/cargoship/issues/715)). |
| `config.yaml` | Config skeleton — fill in `watch_paths`, then sign + upload. With `--kms-key-arn` it already sets `s3_config.kms_key_id`, so the agent stores data and manifests SSE-KMS under the fleet key. |
| `config-signing-public.pem` | The public key the agent verifies against. |
| `compose.yaml` | Runs the agent in signed config-over-S3 (pull) mode; credentials mount as a **file**, never env. |
| `README.md` | These steps, specialized for this writer. |

## 3. Create the writer identity

Attach `iam-policy.json` to a new IAM user (or role) — with your own tooling, Terraform,
or the console. That policy grants exactly: `s3:PutObject` and `s3:PutObjectTagging`
(used only with `tag_chunks: true`, for the lifecycle chunk tag) on `writers/lab-nas-1/*`,
`s3:ListBucket` scoped to it and to its rooted twin, `/writers/lab-nas-1/*`, which no
release writes (the agent lists one key there, to refuse an upload a release before v0.58.0
stored there), read-only `s3:GetObject` on its config and signature by
exact key, `nas/fleet/lab-nas-1/config.yaml` and `nas/fleet/lab-nas-1/config.yaml.sig`
(under the fleet base), and on the writer's own manifests by exact name,
`writers/lab-nas-1/uploads/*/manifest.json.gz` and the five other manifest names
(denied on a direct upload's files), `s3:GetEncryptionConfiguration` on the bucket, which
reads its default encryption and no object data, and on the fleet key
`kms:GenerateDataKey` plus `kms:Decrypt` only through S3 (`kms:ViaService`), which AWS
requires for an SSE-KMS multipart upload. Nothing else. [Ghost Ship](/enterprise/ghost-ship) lists the six names and the
only data they still reach: a file of a direct upload made before v0.44.0 whose
name is exactly one of them.

Put the resulting access key + secret in `./lab-nas-1/aws-credentials` (standard AWS
credentials-file format, mode 0600). `compose.yaml` mounts it read-only into the
container; step 6 makes it readable by the container's user.

::: warning Writers provisioned before v0.46.0
Their policy has no `kms:Decrypt` through S3, so they can't write SSE-KMS data under
the fleet key, and a policy from `ghostship iam-policy` before v0.46.0 scoped data under
the base rather than the bucket root. Regenerate it (`ghostship iam-policy
s3://backups/nas --writer-id lab-nas-1 --write-only --kms-key-arn …`, identical to what
`init` emits) and replace the attached policy before you set `kms_key_id`.
:::

::: tip Let CargoShip mint it (turnkey)
If your control-machine credentials have `iam:Create*` and `iam:GetUser`, re-run init with `--mint` and
CargoShip provisions the identity for you — it creates the IAM user, attaches the
write-only policy, creates an access key, writes `./lab-nas-1/aws-credentials`, and runs
the #529 access preflight:

```bash
cargoship ghostship init s3://backups/nas --writer-id lab-nas-1 \
  --kms-key-arn arn:… --public-key ./fleet-keys/config-signing-public.pem \
  --out ./lab-nas-1 --mint
```

Decommission the writer later with `cargoship ghostship scuttle lab-nas-1` (deletes the
key, policy, and user; add `--purge-data s3://backups/nas --yes` to also delete its config).
Scuttle reads the user first, so your credentials need `iam:GetUser` too. It refuses,
deleting nothing, a writer ID whose IAM user is another writer's: IAM names ignore case,
so `LAB-NAS-1` finds `lab-nas-1`'s user. With `--purge-data` it leaves that user
untouched and purges only `LAB-NAS-1`'s config.
Its backups are under `writers/lab-nas-1/` at the bucket root, a path every fleet in the
bucket with that writer name shares. The purge reports them and prints the
`cargoship scuttle` command that deletes them, rather than deleting them itself. Without
`--mint`, init makes no AWS calls — you attach the policy yourself.
:::

::: tip Write-only trade-off
The agent reads its own manifests, never its data, so it diffs against the version chain
in S3. With `encrypt_manifest: true` it can't open them (its `kms:Decrypt` is only through
S3), so it diffs against its local manifest cache (keep the `cargoship-state` volume), and
lists the cached version before building on it: if you deleted that version, the next
cycle uploads the source in full instead
([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)). If you'd rather it read
encrypted manifests too (at the cost of granting the writer read-back + `kms:Decrypt` on
its own prefix), emit the non-strict policy with
`cargoship ghostship iam-policy s3://backups/nas --writer-id lab-nas-1 --kms-key-arn …`
(no `--write-only`).
:::

## 4. Fill in, validate, and sign the config

Edit `./lab-nas-1/config.yaml` — set `watch_paths` to what this box backs up:

```yaml
format_floor: v0.58   # every config for v0.58.0 and later carries this line
id: lab-nas-1
writer_id: lab-nas-1
version: 1
encrypt_manifest: true          # optional: envelope-encrypt manifests (hides file names)
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd-1234   # set by init --kms-key-arn
  storage_class: STANDARD       # default for every watch path
watch_paths:
  - path: /volume1/Documents
  - path: /volume1/Research
    storage_class: STANDARD_IA
    exclude_patterns: [".aws", ".ssh", "*.tmp"]
scan_interval: 1h               # how often the agent backs up (1m or more); a change applies from the next cycle
```

`s3_config.kms_key_id` stores every data object and manifest SSE-KMS under the fleet
key; without it they get the bucket's default encryption. `encrypt_manifest: true` also
envelope-encrypts each manifest and packs every file into chunks, so no object key names
a file. A later config that drops either one is refused unless it sets
`allow_scope_expansion: true`. The writer's heartbeat (`writers/<id>/status.json`) is
stored SSE-KMS under the same key, so the identity that reads the fleet in step 7 needs
`kms:Decrypt` on it.

`exclude_patterns` is how you keep things out of the archive — a NAS recycle bin can be
most of a volume, and `.aws`/`.ssh` should never be backed up at all. A bare pattern
matches any path segment, so it excludes a directory and everything under it. See the
[`watch_paths` reference](/enterprise/ghost-ship#watch-paths-reference) for the full
matching rules. Don't set `include_patterns`, `min_age` or `recursive`: they **aren't
implemented**, so `sign-config` refuses a config that sets them
([#710](https://github.com/scttfrdmn/cargoship/issues/710)).

Validate before you sign (no AWS calls):

```bash
cargoship ghostship validate-config ./lab-nas-1/config.yaml
```

Sign it (this refuses to sign a config with validation errors, or with a key the agent
would ignore, such as a misspelled `exclude_patterns`):

```bash
cargoship ghostship sign-config ./lab-nas-1/config.yaml \
  --key ./fleet-keys/config-signing-private.pem --config-url s3://backups/nas
# writes ./lab-nas-1/config.yaml.sig, bound to writer lab-nas-1 at s3://backups/nas/fleet/lab-nas-1
```

`--config-url` is required, and is the same `s3://BUCKET/BASE` the agent is started
with. The signature covers the writer id and that control prefix, so the config
verifies only for this writer: a copy under another writer's prefix is refused, though
the whole fleet shares one key. Bump `version` on every change, since a writer refuses a
version lower than the one it already runs, including after a restart. Agents older than
v0.46.0 can't verify these bound signatures, so upgrade every agent before re-signing an
existing writer's config.

## 5. Upload the signed config to the control prefix

```bash
aws s3 cp ./lab-nas-1/config.yaml     s3://backups/nas/fleet/lab-nas-1/config.yaml
aws s3 cp ./lab-nas-1/config.yaml.sig s3://backups/nas/fleet/lab-nas-1/config.yaml.sig
```

## 6. Deploy the writer

First, once per bucket and from the control machine, apply the bundle's lifecycle rule
so interrupted multipart uploads are cleaned up (the writer can't do this itself):

```bash
cargoship lifecycle --bucket backups --import ./lab-nas-1/bucket-lifecycle.json
```

This merges the rule into the bucket's existing rules.

::: danger Don't use `put-bucket-lifecycle-configuration` on a shared bucket
`aws s3api put-bucket-lifecycle-configuration` **replaces** every lifecycle rule on the
bucket, deleting rules other teams rely on. Use `cargoship lifecycle --import`, which
merges.
:::

Then, on the box, with the bundle (and its `aws-credentials`) present:

1. **Mount the data read-only.** In `compose.yaml`, replace the commented placeholder
   with one read-only mount per `watch_paths` entry, at the same path the config names:
   ```yaml
       volumes:
         # …the three mounts init wrote…
         - /volume1/Documents:/volume1/Documents:ro
         - /volume1/Research:/volume1/Research:ro
   ```
2. **Make the credentials readable by the container user.** The agent runs as uid
   65532, and `aws-credentials` is 0600 and owned by whoever ran `init`:
   ```bash
   sudo chown 65532:65532 ./lab-nas-1/aws-credentials    # keep the mode 0600
   ```
   Without this the agent starts with no credentials and crash-loops on an error that
   names EC2 IMDS, not the file.
3. **Start it:**
   ```bash
   docker compose -f ./lab-nas-1/compose.yaml up -d
   ```

The agent pulls `fleet/lab-nas-1/config.yaml`, **verifies the signature** against the
baked public key, validates it, and starts backing up every `scan_interval`. An unsigned,
wrong-key, or tampered config is refused and nothing is backed up. Every cycle it
re-pulls and re-verifies; if a refresh fails it **keeps running the last-good config**
and reports the problem in its heartbeat.

Prefer a plain config file (no S3 pull)? `cargoship ghostship run --config
./lab-nas-1/config.yaml` works too — you lose signature verification and hot-reload.
Its data also lands at `writers/lab-nas-1/` in the bucket root.

## 7. Watch the fleet

From the control machine (read-only — bucket read/list, plus `kms:Decrypt` on the fleet
key for a KMS fleet). The agents write their heartbeats at the bucket root, so point the
commands there:

```bash
cargoship fleet status  s3://backups                # every writer: host, release, config version, age, health
cargoship fleet status  s3://backups --json         # also delta_source, each source's upload_id
cargoship fleet monitor s3://backups --once         # alert on stale, unhealthy or warned writers, or none
cargoship dashboard     s3://backups                # TUI; press 6 for the 🚢 Fleet tab
```

Once the agent has finished its first backup, `fleet status` shows a row for it:

```
WRITER     HOST       INSTANCE  VERSION  CONFIG  AGE  HEALTHY  SOURCES  UNFINISHED  HELD  LAST ERROR
lab-nas-1  lab-nas-1  6f1c2a9e  0.54.0   v1      2m   yes      2        0           0     -
```

- **VERSION** is the cargoship release the agent runs, so an agent that missed an
  upgrade stands out.
- **HEALTHY** is `yes`; `NO`, with the reason as its **LAST ERROR**; or `NO (stale)`
  for a writer that hasn't checked in within `--threshold` (default `2h`, or twice
  its cycle when that is longer), whatever its last heartbeat says. That is how
  `fleet monitor` judges it, so give `fleet status --threshold` the `--threshold` you
  give the monitor.
- A writer can be `yes` with a **warning** as its LAST ERROR (`warning: …`): amber.
  Its last cycle worked around a problem without failing. On a busy share the usual
  one is `warning: this cycle left out N files that vanished, were replaced or
  changed while they were read (…)`: the cycle stored every other file, and the next
  one stores those as they are then. Files that change on every cycle are never
  stored, so back them up from a snapshot (see
  [What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload)).
  `fleet monitor` alerts on a warning.
- **CONFIG** is the config `version` it runs (`-` for an agent with no versioned
  config). After a rollout, every writer should show the new version; one that
  doesn't refused it, and shows `HEALTHY NO` with the reason as its **LAST ERROR**
  (`config_error` in `--json`).
- **HOST** is the container's host name, which the compose file sets to the writer
  ID. **INSTANCE** starts the id the agent drew when it started, so it changes on a
  restart; one that keeps flipping between two values is two agents running as one
  writer. **SOURCES** counts the watch paths.
- **UNFINISHED** counts the uploads the writer's failed cycles left, with no final
  manifest and their objects billed until `cargoship delete` removes them. `--json`
  names them in `unfinished_uploads`. **HELD** counts the failed cycles' resume
  states the agent keeps, which `cargoship resume` can finish. Both are since
  v0.52.0, and `-` for an agent before then, which doesn't report them. See
  [What a failed cycle leaves](/enterprise/ghost-ship#what-a-failed-cycle-leaves).
- **LAST ERROR** is the first of these that applies: the writer's clock running ahead
  of S3's, a failing source's error (`source PATH failed` when it left none), a
  refused config pull, a source's warning (`warning: …`), or a source's note
  (`note: …`). A dash means none. A note, since v0.52.0, needs no action now and
  never makes a writer `HEALTHY NO` or `fleet monitor` alert; see
  [Monitoring](/enterprise/ghost-ship#monitoring).

`fleet status` on `s3://backups/nas` (the fleet base) finds no writers: it says so
and suggests the bucket root, where agents started with `--config-url` report.

`fleet monitor` fires a stale-writer alert (and evaluates budgets) through the channels
you configure with `cargoship alerts`; run it on a schedule from the control machine.
Since v0.51.0 it also alerts on a writer that checks in on time but is **unhealthy**
(a refused config, a source with no recent successful backup, no sources, or a clock
running ahead of S3's), and on a pass that finds **no writers at all**, unless you pass
`--allow-empty`. Since v0.54.0 it alerts on a writer whose last cycle **warned**
(amber, such as one that left files out), on a writer whose heartbeat it **can't
read** (for a KMS fleet, usually no `kms:Decrypt`), and on a pass whose **listing of
the writers fails**, since it can't check those writers. All are sent as stale-writer
alerts, each at most once a day per writer; see
[What fleet monitor alerts on](/enterprise/ghost-ship#what-fleet-monitor-alerts-on).
With `--once` it exits 1 when a writer is stale, unhealthy, unreadable or warned, the
writers can't be listed, no writer is found, or an alert or budget check fails, so cron
or a CI job can report it.

`fleet status` exits 1 only when a heartbeat exists but can't be read, which for a KMS
fleet usually means the reading identity lacks `kms:Decrypt`. An unhealthy or stale
writer (`HEALTHY NO`), or one that warned, doesn't change its exit code; use `fleet
monitor --once` for a check that fails on one. A writer with data but no heartbeat, or one that doesn't parse, is listed
as unhealthy and counts as stale, except a new writer still in its first backup (see
[Monitoring](/enterprise/ghost-ship#monitoring)). The alert secrets (`CARGOSHIP_SMTP_PASSWORD`,
`CARGOSHIP_SLACK_WEBHOOK_URL`, `CARGOSHIP_WEBHOOK_URL`) must be in that job's
environment; they are never saved. Each writer reports the **config version** it is
running (the `CONFIG` column), so a bad rollout is visible fleet-wide.

## 8. Confirm the immutability backstop

The agent can't delete, but a stolen *control* credential could. Protect history with
S3 Versioning + Object Lock, and verify it (read-only):

```bash
cargoship fleet lock-status s3://backups
```

It reports versioning, Object Lock (mode + retention), and the abort-incomplete-MPU
lifecycle rule, with remediation for anything missing, and exits `1` on any `CRITICAL`
finding, so you can schedule it as a check. The lifecycle rule counts only if
it covers the agents' `writers/` prefix with no tag or size filter; the
`bucket-lifecycle.json` you applied in step 6 covers the whole bucket. See the retention
and immutability section of [Fleet mode](/enterprise/ghost-ship).

## 9. Add more writers

Repeat steps 2–6 with a new `--writer-id` (e.g. `lab-nas-2`); the lifecycle rule is
already in place. One signing key covers the whole fleet; each writer is isolated under
its own prefix. `fleet status` lists them all.

## 10. Change a config safely

Edit, **bump `version`**, re-sign, and re-upload — the running agent adopts it on the
next cycle and reports the new version in `fleet status`'s `CONFIG` column. A writer
whose `CONFIG` stays at the old number refused the config; it shows `HEALTHY NO`, with
the reason as its `LAST ERROR` (`config_error` in `--json`). Two guardrails:

- **Check the change** before deploy:
  ```bash
  cargoship ghostship validate-config new.yaml --baseline deployed.yaml
  ```
  `WIDENS-SCOPE:` lines show anything that would broaden what the writer reads.
  `ERROR:` lines, and exit code `1`, mark what the agent would refuse outright:
  - a `version` below the deployed one;
  - a different config under the deployed `version` (you forgot to bump it);
  - an old-format signature after a bound one.
- **Widening is refused by default.** Adding a watch path, or broadening a matcher,
  requires `allow_scope_expansion: true` in the (signed) config;
  otherwise the agent keeps the last-good config and flags `config_error`. Set that flag
  deliberately on the rollout that widens.

## 11. Recover a writer's data

Recovery is independent of the box that wrote it — you need only bucket read + the
decryption key. Full runbook in [Fleet mode](/enterprise/ghost-ship#disaster-recovery-restore-a-writer-to-a-new-box);
in short:

```bash
cargoship fleet status s3://backups --json      # sources[].upload_id
cargoship restore s3://backups/writers/lab-nas-1/uploads/<upload-id> ./restored --all
```

Restore into an empty directory: it refuses to replace files that already exist.

Restore uses a **break-glass** role (bucket `GetObject`/`ListBucket` + `kms:Decrypt`),
never the write-only agent identity. See [verify and restore](/start/verify-and-restore)
for verification.

## Retention (control-side only)

The agent is delete-free, so pruning old versions runs from the control machine:

```bash
cargoship dataset list  s3://backups/writers/lab-nas-1                 # find the dataset id
cargoship dataset prune s3://backups/writers/lab-nas-1 --dataset-id <id> --keep-last 30 --dry-run
```

Drop `--dry-run` once the preview looks right.

`dataset prune` needs delete permission the writer deliberately lacks — keep it to an
operator role.

## Where to go next

- [Fleet mode (ghostship)](/enterprise/ghost-ship) — concepts + reference for every step here.
- [Deployment guide](/enterprise/deployment) and [QNAP / NAS deployment](/enterprise/qnap).
- [Recovery & operations runbook](/reference/recovery).
