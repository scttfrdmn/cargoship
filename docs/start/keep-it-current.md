---
prev:
  text: Verify & restore it
  link: /start/verify-and-restore
next:
  text: Clean up
  link: /start/cleanup
---

# Keep it current

One upload is a snapshot. A backup is something that keeps up with your data. This
step turns the round trip you just proved into a repeatable one: **sync** only what
changed, then put it on a **schedule**.

Replace the paths and bucket URL with your own throughout.

## Sync only what changed

`cargoship sync` compares your directory against the previous upload's manifest and
uploads only new and modified files:

```bash
cargoship sync ./my-data s3://my-bucket/archives
```

The first run has nothing to compare against, so it uploads everything (a *full*
sync). Every run after that is *incremental* — it reads the last manifest, computes a
delta, and skips unchanged files. Each sync writes a new manifest that chains to the
previous one, so your history stays restorable version by version. If you already
uploaded this directory to this prefix with `cargoship upload`, the first sync builds
on that upload instead of starting over.

A file counts as changed when its size or modification time differs from the last
version. Contents aren't hashed, so an edit that keeps both is missed; `--force`
re-uploads everything.

::: warning The previous version is found by absolute path
`sync` looks for the newest manifest under the prefix whose recorded source is the
same **absolute** path as this run's (a relative path is resolved first). Sync the
same data from a different path, such as a moved directory or a different mount
point, and it finds nothing, so it uploads everything as a new dataset. Use the same
absolute path in every scheduled run. If a previous manifest exists but can't be
read, `sync` fails and uploads nothing.
:::

Look before you leap:

```bash
cargoship sync ./my-data s3://my-bucket/archives --dry-run
```

`--dry-run` prints what would be uploaded and exits without transferring anything.

Useful flags:

| Flag | Why |
| --- | --- |
| `--dry-run` | Preview the delta; upload nothing. |
| ~~`--checksum`~~ | **Not implemented; rejected with an error** ([#678](https://github.com/scttfrdmn/cargoship/issues/678)). Detection is size+mtime only — use `--force` to re-baseline a tree whose timestamps you do not trust. |
| `--track-deletes` | Record files deleted locally, so restores reflect removals (opt-in; default is additive). |
| `--allow-empty-source` | Sync a source that holds no files. Without it, such a sync is refused (exit `1`), since an unmounted share looks empty (since v0.51.0). |
| `--max-delete-percent N` | With `--track-deletes`, the largest share (1-100) of the previous version's files one sync may record deleted. Since v0.53.0 it is also the share of the source's files a sync may [leave out](#when-a-sync-leaves-files-out) because they vanished, were replaced or changed while it read them. Default `50`; `100` turns the caps off. A sync over either cap is refused, exit `1`, and writes no version. |
| `--force` | Ignore the previous manifest and do a full sync. |
| `--project ID` | Count the sync against a [budget](/guides/cost/budgets). |
| `--kms-key-id KEY` | Store data and manifests with SSE-KMS under your key; add `--encrypt-manifest` to encrypt the manifests too. |
| `-q, --quiet` | Minimal output, for cron and scripts. |

Restoring works exactly as in the previous step, and understands the version chain.
Restoring the URL of any version restores the whole dataset as of that version, not
just the files that sync uploaded. To pick a version by number or date, name the
dataset instead:

```bash
cargoship dataset list s3://my-bucket/archives          # dataset IDs and version counts
cargoship restore s3://my-bucket/archives ./restored-v3 --all \
  --dataset-id 20260721-a1b2c3d4e5f60718 --version 3
```

`--as-of YYYY-MM-DD` instead of `--version` restores the newest version made on or
before that day, in your local time zone. See [Incremental sync](/guides/sync) and
[dataset versioning](/guides/inspecting#datasets-and-versions).

## Put it on a schedule

### Cron (simplest)

`sync` is exit-code correct and quiet-able, so it drops straight into cron. Nightly
at 02:00:

```bash
# crontab -e
0 2 * * * /usr/local/bin/cargoship sync /home/me/my-data s3://my-bucket/archives --quiet >> /var/log/cargoship.log 2>&1
```

Use an absolute binary path and an absolute source path, and make sure the AWS
credentials the cron user sees are the ones you configured in
[AWS setup](/start/aws-setup) (cron has a minimal environment — `AWS_PROFILE` may
need setting in the crontab).

Alert on a non-zero exit, but tell these three apart:

- **A failed sync** (exit `1`) writes no version. There's nothing to resume
  after one: the next run compares against the last good version and uploads
  what's still missing.
- **A sync that left files out** (exit `1`, since v0.53.0) wrote its version,
  without the files that changed while it read them. See
  [When a sync leaves files out](#when-a-sync-leaves-files-out) below.
- **An interrupted sync** (exit `130` or `143`, since v0.54.0) was stopped by
  `SIGINT` or `SIGTERM`, as a `systemctl stop`, a shutdown or a timeout sends
  it (`timeout` itself exits `124` then, unless given `--preserve-status`). It
  wrote no version, but it keeps what it stored, its partial manifest and its
  resume state, and its error names the way on: `cargoship resume <upload-id>`
  continues it. The next scheduled run doesn't: it uploads the changes as a new
  upload, and leaves the interrupted one's objects stored, and billed, until
  `cargoship delete` removes them (see
  [Deleting an interrupted upload](/guides/resuming#deleting-an-interrupted-upload)).
  A sync run with `--trust-manifest-key` or `--trust-plaintext-manifest` that
  builds on a version needs them on the resume too, and its error names them:
  `cargoship resume <upload-id> --trust-manifest-key OLD_KEY_ARN` (since
  v0.55.0, [#2620](https://github.com/scttfrdmn/cargoship/issues/2620)).
  A sync stopped before its first write stored nothing, and says that running
  it again is all it takes. One stopped after it saved its resume state but
  before it stored anything says so too: its `cargoship resume <upload-id>`
  starts the upload over, as running it again does, and
  `cargoship resume clean <upload-id>` removes the state (since v0.55.0,
  [#2627](https://github.com/scttfrdmn/cargoship/issues/2627)).

::: warning When a scheduled sync fails
Since v0.51.0 these refusals stop a scheduled `sync` with exit `1`, every run, until
you deal with them (see [An empty or shrinking source is refused](/guides/sync#an-empty-or-shrinking-source-is-refused)):

- **An empty source.** A share that isn't mounted looks empty, so a sync of a
  source that holds no files is refused. Mount it; if the directory really is
  empty, pass `--allow-empty-source`.
- **A mass deletion.** With `--track-deletes`, a sync that would record more than
  50% of the previous version's files deleted is refused, since a partly mounted
  source looks the same. If the deletions are real, pass `--max-delete-percent 100`
  for that run.
- **A version changed under it.** A sync fails when the version it builds on is
  deleted, or rewritten by `dataset prune`, while it runs. The next run builds on
  the dataset as it is then.
- **Data objects of an older version are gone** (since v0.53.0,
  [#2196](https://github.com/scttfrdmn/cargoship/issues/2196)). After an
  interrupted `delete --allow-dependents`, a lifecycle rule or a removal by
  hand, a sync refuses to build on a version whose dataset reads files from
  objects that are missing, and names the objects and the files that don't
  restore. Run `cargoship sync --force` once, to upload every file as a full
  version. A file the source no longer holds can't be uploaded again.
- **A change of KMS key** (since v0.54.0,
  [#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). A sync builds
  only on encrypted manifests (`--encrypt-manifest`) sealed under its own
  `--kms-key-id` or a key it is told to trust, and judges a version it seals
  over a plaintext one by the key of the data below. So where manifests are
  encrypted, or a sync starts encrypting them, a move to a new key, with
  `--kms-key-id NEW` or an alias re-pointed at a new key, is refused on each
  run, naming both keys. Pass `--trust-manifest-key OLD_KEY_ARN` on each
  run, and on the `cargoship resume <upload-id>` of an interrupted one, while
  a version under the old key is in the chain, or run `cargoship sync
  --force --kms-key-id NEW --encrypt-manifest` once: later runs build on that
  full version and need no flag. If the old key is the account's `aws/s3` key,
  write the full version rather than trust it. See
  [Envelope-encrypt the manifest](/guides/features/encryption#envelope-encrypt-the-manifest).

A failed sync also deletes the objects it stored, so the role cron runs it as needs
`s3:DeleteObject` on the prefix. Without it the objects stay, billed, under
`uploads/<id>/`; `cargoship delete` removes them by the upload's URL (see
[Deleting an interrupted upload](/guides/resuming#deleting-an-interrupted-upload)).
See [Recovery](/reference/recovery#sync-exits-non-zero) for each message.
:::

::: tip Scheduling `upload` instead?
`sync` is the command for schedules. If a script re-runs `cargoship upload` after an
interruption, add `--resume`: without a terminal to ask, `upload` doesn't resume on
its own, and starts a new upload instead.
:::

macOS launchd and systemd timers work equally well; there's nothing CargoShip-specific
about them.

### When a sync leaves files out

Since v0.53.0 ([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)) a
file that vanishes, is replaced or changes while `sync` reads it is **left
out** of the version. The sync stores and records every other file, writes its
version, names each file it left out on stderr (`left out N file…`), and exits
`1`. With `--json`, its result lists them in `skipped_files`. So an exit `1`
with `skipped_files` means "stored without these files", not "nothing stored".

- The version doesn't record those files as deleted, so the version before
  still restores their earlier copies.
- The next run stores them, if they hold still then. A file that is written
  all the time, such as a live database or VM image, is left out every night:
  back it up from a filesystem snapshot or a dump instead (see
  [Backing up live data](/guides/backing-up-live-data) and
  [Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload)).
- If more than `--max-delete-percent` (50% by default) of the source's files
  are left out, the sync writes no version and fails, since a share unmounted
  while the sync reads it looks the same.

To tell the two kinds of exit `1` apart, have cron run a wrapper that reads the
`--json` result:

```bash
#!/usr/bin/env bash
out=$(/usr/local/bin/cargoship sync /home/me/my-data s3://my-bucket/archives --quiet --json)
status=$?
if [ "$status" -eq 1 ] && jq -e '.skipped_files' <<<"$out" >/dev/null; then
  echo "sync stored without: $(jq -r '[.skipped_files[].path] | join(", ")' <<<"$out")" >&2
elif [ "$status" -ne 0 ]; then
  echo "sync failed: $(jq -r .error <<<"$out")" >&2
fi
exit "$status"
```

### Unattended agents (a fleet)

If you're scheduling backups on machines you don't want to babysit — a NAS, lab
servers, a room full of workstations — use **ghostship** instead of hand-rolled cron.
It runs the same sync engine as a supervised, unattended agent and adds what a fleet
needs:

```bash
cargoship ghostship run ./my-data s3://my-bucket/archives \
  --writer-id my-box --interval 1h
```

Each agent writes only under its own `writers/<id>/` prefix (here
`s3://my-bucket/archives/writers/my-box/`), reports a heartbeat you read with
`cargoship fleet status s3://my-bucket/archives`, and can pull a **signed** config
from S3 instead of a local file. It can run as a **delete-free** identity that can't
list or read other writers' data. That identity can still overwrite objects in its
own prefix, so turn on S3 Versioning and Object Lock if its history must be
tamper-proof (`cargoship fleet lock-status` checks). Agents encrypt with
`--kms-key-id` like `sync`. See the [fleet tutorial](/enterprise/fleet-tutorial) for
the full walkthrough, or the [ghostship reference](/enterprise/ghost-ship).

::: tip Which do I want?
One machine you administer → **cron + `sync`**. Several machines backing themselves up
unattended, sharing one bucket → **a ghostship fleet**.
:::

## Watch the cost

Scheduled backups run without you watching, so set the guardrails once:

```bash
cargoship budget set my-project --cost 100 --volume 500 --period monthly   # $100 a calendar month / 500 GB in all
cargoship budget status my-project
cargoship budget status --global                          # the org-wide ceiling
```

A new budget counts its cost per calendar month (UTC) unless you pass `--period`
(`yearly`, or `fixed` with `--start` and `--end` for a grant's dates); the volume
quota has no window and counts everything recorded for the project.
Pass the same project to the scheduled job (`cargoship sync ... --project my-project`).
`upload`, `sync`, `create upload`, `migrate`, `resume` and `ghostship run` refuse a run that would exceed a
configured quota *before* moving bytes, and record what each run stored. A global
ceiling (`budget set --global`) applies to every run, with or without `--project`. A
ghostship writer's budget is its writer id. "Spend" here is CargoShip's estimate,
at AWS list prices or net of your
[contract pricing](/guides/cost/pricing#contract-pricing) when
`cost_control.pricing` is set (budgets are enforced on the net figure), not your
AWS bill. Alerts can reach you by email, Slack, webhook or
CloudWatch (`cargoship alerts configure`). See [Budgets & quotas](/guides/cost/budgets).


## Next

- [Clean up](/start/cleanup) — remove the test upload safely.
- [Incremental sync](/guides/sync) — the full sync reference.
- [Fleet tutorial](/enterprise/fleet-tutorial) — unattended agents, end to end.
