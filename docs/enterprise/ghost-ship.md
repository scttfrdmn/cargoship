# Fleet mode (ghostship)

Fleet mode runs CargoShip as unattended, **write-only** backup agents. Each agent
(`cargoship ghostship run`) runs on a remote box — a NAS, lab server, or
workstation — and backs up that box's own directories to S3 on a schedule, with no
data round-trip through a central host and no inbound network.

A **fleet** is a set of these writers sharing one bucket and one config-signing
key. Each writer:

- writes only under its own `writers/<id>/` prefix;
- pulls a signed config from S3;
- can create, and **overwrite**, objects in its own prefix;
- can list its own prefix and read its own manifests by exact name (S3 decrypts
  them under the fleet key on its behalf), but can't read any chunk or
  direct-upload file, delete anything, or reach another writer. With
  `encrypt_manifest: true` it can't open its manifests.

To make a writer's history tamper-resistant, enable S3 Versioning and Object Lock
on the bucket, and check them with `cargoship fleet lock-status`.

For a step-by-step walkthrough, see the [fleet tutorial](/enterprise/fleet-tutorial).

::: warning Where a signed-config agent's data lands
An agent started with `ghostship run --config-url s3://BUCKET/BASE` reads its config
from `BASE/fleet/<id>/` but writes its data and heartbeat to `writers/<id>/` at the
**bucket root**, not under `BASE`
([#958](https://github.com/scttfrdmn/cargoship/issues/958)). So for those agents:

- point `fleet status`, `fleet monitor`, `fleet lock-status` and `dashboard` at
  `s3://BUCKET`;
- restore from `s3://BUCKET/writers/<id>/uploads/<upload-id>`;
- prune with `cargoship dataset prune s3://BUCKET/writers/<id> …`.

An agent started as `ghostship run SOURCE s3://BUCKET/BASE --writer-id ID` writes
under `BASE/writers/<id>/` instead. That form needs a writer id (`--writer-id`, `auto`
or `CARGOSHIP_WRITER_ID`) and exits `2` without one: it used to write to `BASE`
itself, where `fleet status` and `fleet monitor` never look
([#1448](https://github.com/scttfrdmn/cargoship/issues/1448)). This page uses the
signed-config form throughout.
:::

## How it works

Each agent runs `cargoship ghostship run` — CargoShip's real incremental-sync
engine (`cargoship sync`), scheduled and headless. Every cycle it scans its
`watch_paths`, uploads only what changed since its last manifest (chunked archives,
manifests and dataset versioning), and writes a heartbeat you read with
`cargoship fleet status`. Its config is pulled from S3 and signature-verified (see
[Signed config over S3](#signed-config-over-s3-pull-mode)), and the writer's IAM is
write-only and delete-free.

```yaml
# box.yaml — a ghostship sync config. Sign it and upload to <base>/fleet/<id>/; the
# agent pulls + verifies it. See the fleet tutorial for the full flow.
format_floor: v0.58   # every config for v0.58.0 and later carries this line
id: lab-nas-1
writer_id: lab-nas-1          # this box writes under writers/lab-nas-1/ (bucket root)
version: 1                    # bump on every change; reported in the heartbeat
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd   # optional: SSE-KMS under the fleet key
watch_paths:
  - path: /volume1/research-data
    storage_class: STANDARD_IA
    exclude_patterns: ["#recycle", ".aws", ".ssh", "@eaDir", ".DS_Store"]
  - path: /volume1/Documents
scan_interval: 1h             # how often the agent backs up (1m or more)
```

`s3_config.bucket` in the signed config decides which bucket the agent writes to.

`scan_interval` sets how often the agent runs a cycle. A pulled config that changes it
applies from the cycle that adopts it, without a restart
([#1612](https://github.com/scttfrdmn/cargoship/issues/1612)). `ghostship run --interval`
overrides it, and says so: a warning in the agent's log and in the heartbeat's
`config_warning`, which `fleet status --json` shows and `fleet monitor` logs. Without
either, the agent cycles hourly. `--interval` must be positive; one under `1m` runs
every minute, with a warning. Since v0.54.0, `--once`, which runs one cycle, refuses
`--interval`, exit 2, and so does `fleet monitor --once`
([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)).
`validate-config` and `sign-config` refuse a `scan_interval` below zero or under `1m`.
An agent already running such a config keeps backing up, with the same warning: below
zero, it cycles on `--interval`; under `1m`, every minute. Fix the config, bump its
`version` and re-sign it.

The heartbeat of an agent with a signed config reports that config's `scan_interval`
(`scan_interval_seconds`). `fleet monitor` gives a writer twice that, at most 7 days, when
it is longer than `--threshold` (default `2h`), so a writer signed with
`scan_interval: 6h` isn't stale between its cycles. A local `--interval` doesn't change
it: the allowance is what the operator signed. An agent with no signed config (`--config`,
or `SOURCE_DIR S3_URL`) reports the cycle it runs instead (`cycle_interval_seconds`). An
agent before v0.52.0 reports neither: for such a fleet, give `fleet monitor` a
`--threshold` longer than its longest `scan_interval`.

Before v0.52.0 the `compose.yaml` that `ghostship init` writes passed
`--interval 1h`, so a fleet deployed from it cycled hourly whatever its config said;
delete those two lines from an older bundle's `command:` for `scan_interval` to apply.

A writer id is 1 to 63 characters from `A-Z`, `a-z`, `0-9`, `.`, `_` and `-`, and can't
be only dots or contain `..`. It becomes a key segment, an IAM policy resource and an
IAM user name, so anything else (`*`, `?`, `${…}`, `.`) is refused rather than
widening the writer's scope. `--writer-id auto` derives a valid one from the host.
The ids `fleet` and `writers` are reserved: they name the layout's own segments
([#1424](https://github.com/scttfrdmn/cargoship/issues/1424)). For the same reason
the fleet base (`s3://BUCKET/BASE` in `init`, `sign-config --config-url`,
`run --config-url`, `run SOURCE_DIR S3_URL` and `iam-policy --writer-id`) can't have a `writers`
segment: with the base `writers`, every writer's control prefix, `writers/fleet/<id>/`,
would sit inside the data prefix of the writer named `fleet`, which that writer can write.
No command takes a base with a `.` or `..` segment (`s3://BUCKET/.`, `s3://BUCKET/a/..`)
([#1611](https://github.com/scttfrdmn/cargoship/issues/1611)): S3 keys are literal, but
the fleet's prefixes would resolve it, so `ghostship scuttle <id> --purge-data s3://BUCKET/.`
named the bucket root. Give the base without one; for the bucket root, where the `fleet`
commands take one, give `s3://BUCKET`.

`fleet status` and `fleet monitor` take a writer's id from its key,
`writers/<id>/status.json`, not from the heartbeat's `writer_id`
([#1423](https://github.com/scttfrdmn/cargoship/issues/1423)). A heartbeat whose
`writer_id` names another writer isn't used: the writer is listed as `HEALTHY NO`
("unusable heartbeat: it names writer …"), and `fleet monitor` alerts on it as
stale, as for one that doesn't parse.

Like a `writers` segment, a `fleet` segment with another after it is refused in the
fleet base ([#1610](https://github.com/scttfrdmn/cargoship/issues/1610)):
`s3://BUCKET/nas/fleet/w1` is fleet `nas`'s control prefix for writer `w1`, which
`ghostship scuttle w1 --purge-data s3://BUCKET/nas` cleans, so a fleet there would sit under
another fleet's writer. A base that ends in `fleet`, such as `s3://BUCKET/corp/fleet`,
is no writer's control prefix and is accepted. A base with `*`, `?` or `$` is refused
too ([#1613](https://github.com/scttfrdmn/cargoship/issues/1613)): the base goes into the
writer's IAM policy, where they are a wildcard or a policy variable, so
`s3://BUCKET/team*` would also grant fleet `teamB`'s writer of the same name.
`iam-policy` refuses them in a base it's given without `--writer-id` too, and `init` and
`iam-policy` refuse them in `--kms-key-arn`: `key/*` would grant the writer
`kms:GenerateDataKey` and `kms:Decrypt` on every key in the account.

Add `tag_chunks: true` at the top level, or pass `ghostship run --tag-chunks`, to
write every chunk with the `cargoship-object=chunk` tag. That tag is what
[lifecycle templates](/guides/cost/lifecycle) tier by. It's off by default, and
it uses the writer policy's `s3:PutObjectTagging` grant.

`archival_rules` — the legacy per-file model (match by pattern + minimum age, pick a
storage class, delete-after-archive) — are **advisory-only in sync mode**: `ghostship
run` does directory sync and ignores them. They remain in the config schema for the
dormant rule-based daemon, not the fleet.

## `watch_paths` reference

Each entry names one directory to back up. Only `path` is required.

| Field | Status | What it does |
|---|---|---|
| `path` | **works** | Absolute, clean path to back up: no `.` or `..` segment, no doubled or trailing separator. `validate-config` and `sign-config` refuse any other form (since v0.52.0, [#1614](https://github.com/scttfrdmn/cargoship/issues/1614)). An agent still runs a relative path it is given (in a config signed before that, or as `ghostship run SOURCE_DIR S3_URL`), and backs it up by its absolute path from its working directory, as `sync` does ([#1642](https://github.com/scttfrdmn/cargoship/issues/1642)). An agent before v0.52.0 recorded a relative or unclean path (`./data`, `/srv/./data`) in its manifests as written, while their files were under the cleaned path, so its next cycle saw every file as new (with `track_deletes`, as all deleted), and a restore wrote each under the whole path. Since v0.52.0 ([#1782](https://github.com/scttfrdmn/cargoship/issues/1782)) the agent records the path cleaned, and its next cycle finds a version recorded either way unchanged. One recorded absolute but unclean (`/srv/./data`) names the agent's root, so the cycle builds on it. One recorded relative (`./data`, `data/`, `../data`) names a relative root, another than the absolute path the agent backs up now, and restore and `dataset prune` refuse a chain of two roots. So the first cycle with a change uploads a full version of the dataset instead of building on it, and its heartbeat warning says why. Such an agent also keyed a relative path's manifest cache entry by the path as written, and an agent now keys it by the absolute path. So after the upgrade, a writer that can't read its manifests found no entry, and its cycle started a new dataset without saying so. Since v0.52.0 ([#1939](https://github.com/scttfrdmn/cargoship/issues/1939)) the cycle moves the entry to the absolute path's key, the entry the old agent would have found from the agent's working directory. While the move fails, the cycle refuses to back up the path. Mount it into the container read-only at the same path. |
| `exclude_patterns` | **works** | Patterns to omit (see below). |
| `storage_class` | **works** | Per-path S3 storage class, e.g. `STANDARD_IA`, `GLACIER_IR`. |
| `follow_root_symlink` | **works** (since v0.48.0) | `true` lets the agent back up a `path` that is a symbolic link to a directory, or has one in a directory above it, pinned to the directory it first resolves to. See [A watch path that is a symbolic link](#a-watch-path-that-is-a-symbolic-link). |
| `drop_encryption` | **works** (since v0.52.0) | `true` says the config drops this path's encryption on purpose. The next cycle with weaker encryption than the dataset it would continue starts a new dataset with a full version, and leaves the encrypted one as it is. Without it that cycle fails. See [Encryption](#encryption). |
| `allow_empty_source` | **works** (since v0.51.0) | `true` lets a cycle go ahead when `path` holds no files. Without it the cycle fails: an unmounted share, or the directory Docker creates for a missing bind-mount source, is empty, and with `--track-deletes` the cycle would record every file deleted. A cycle whose version is a full version records nothing of an empty source: one that continues the dataset (the version it would build on records another root, its chain has pre-v0.44.0 `//` chunks, the version its manifest cache builds on can't be built on, its expired manifest cache entry couldn't be re-validated, or its manifest cache entry is at an older schema), or one that starts a new dataset, as `drop_encryption` asks. Since v0.52.0 ([#1894](https://github.com/scttfrdmn/cargoship/issues/1894)) such a cycle fails with `track_deletes`, which can't record the files deleted there, and without it reports no changes with a heartbeat warning that names the cause and says the dataset still holds every file. A dataset that holds no files gets neither. See [An empty or shrinking source is refused](/guides/sync#an-empty-or-shrinking-source-is-refused). |
| `max_delete_percent` | **works** (since v0.51.0) | The largest share (`1`-`100`) of the previous version's files one cycle may record deleted, and, since v0.52.0, of the files the writer's last full version found, or the most a cycle found since, that a full version (after an expired manifest cache entry couldn't be re-validated, or its cached version was deleted) may be without. See [A full version is checked against the writer's last count](#a-full-version-is-checked-against-the-writer-s-last-count). Omitted means `50`; `100` turns the cap off. A cycle over the cap fails. Since v0.53.0 it is also the largest share of the watch path's files a cycle may leave out because they vanished, were replaced or changed while it read them ([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)). |
| `include_patterns` | **not implemented; refused** | The agent ignores it and backs up every file under `path` ([#710](https://github.com/scttfrdmn/cargoship/issues/710)). |
| `min_age` | **not implemented; refused** | The agent backs up files whatever their age. |
| `recursive` | **not implemented; refused** | The agent always walks `path` recursively. |

The single-source `ghostship run SOURCE_DIR S3_URL` has no watch path, so it takes
these two as flags instead: `--allow-empty-source` and `--max-delete-percent` (since
v0.52.0, [#1632](https://github.com/scttfrdmn/cargoship/issues/1632)). Its refusals
name the flags. With a config (`--config` or `--config-url`) the flags are a usage
error (exit `2`), since the config sets these keys on each watch path.

::: warning Don't set the three unimplemented fields
The agent ignores `include_patterns`, `min_age` and `recursive`: it backs up every
file under `path`, whatever they say. A config that set them used to pass
`validate-config` and get signed, so it looked like it filtered when it didn't. Now:

- `validate-config` warns about each one, naming its YAML path, its line and the
  watch path. `--strict` fails with exit `1`.
- `sign-config` refuses to sign the config, with exit `1`.
- These count whatever their value, including `recursive: true`, `min_age: 0s` and
  `include_patterns: []`. Remove the key.

```text
WARNING: watch_paths[0].min_age: not implemented (line 8), ignored: ghostship run backs up the files under watch path "/data" whatever their age; remove the key (#710)
```

A config signed with v0.49.0 or earlier that sets one still verifies and runs.
`ghostship run` warns about each key when it starts and when it adopts a pulled
config, as it warns about `archival_rules`. `ghostship run --strict` refuses the
config instead. To stop the warning, remove the keys, bump `version` and re-sign.

Use `exclude_patterns` for every exclusion. Include patterns, `**` and an
`--exclude` flag are [#1401](https://github.com/scttfrdmn/cargoship/issues/1401).
:::

### Settings only the legacy daemon reads

The config format is shared with the legacy `ghost-ship` daemon, which reads some
settings that `ghostship run` never does. They are refused the same way as the three
fields above: `validate-config` warns about each one (`--strict` fails),
`sign-config` refuses the config, and `ghostship run` warns, or refuses with
`--strict` ([#1462](https://github.com/scttfrdmn/cargoship/issues/1462)).

| Key | What `ghostship run` does instead |
|---|---|
| `s3_config.concurrency` | Sets its upload parallelism with `--shard-count`. |
| `s3_config.multipart_threshold`, `s3_config.multipart_chunk_size` | Packs files into chunks and sets its own part size. |
| `s3_config.use_transfer_acceleration` | Uploads through the bucket's regular endpoint. |
| `s3_config.http_transport` | Uses its default HTTP transport. |
| `optimization_config` | Nothing: it has no use for the legacy upload optimizer. |
| `max_concurrent_jobs`, `worker_pool_size` | Backs up its watch paths one at a time. |
| `reporting_enabled`, `report_interval` | Writes a heartbeat to `writers/<id>/status.json` every cycle (see [Monitoring](#monitoring)). |

The example configs in the repo no longer set them. A config signed before this
change that sets one still verifies and runs, with a warning per key. To stop the
warnings, remove the keys, bump `version` and re-sign.

### A watch path that is a symbolic link

`sync` and `upload` follow a source that is a symbolic link to a directory (since
v0.48.0). An agent doesn't, unless its config says so for that path: following a
link lets the agent read wherever the link points, and anyone who can change the
link on the box could then point a signed backup at other data.

A `path` with a link in **any** directory above it is followed through that link
just as much (#1417): `/volume1/share/docs`, where `share` is a link, reads wherever
`share` points. So the rules below apply to a link anywhere in the path, including
system links such as macOS's `/tmp` → `/private/tmp`. A `..` after a link climbs out
of the directory the link points to, as the OS reads it, so since v0.52.0 the agent
treats `/volume1/share/../secret` as reached through `share` too
([#1614](https://github.com/scttfrdmn/cargoship/issues/1614)); `validate-config` and
`sign-config` refuse such a path outright.

On Windows a **junction** or a **volume mount point** on the path is a link too
([#2205](https://github.com/scttfrdmn/cargoship/issues/2205)). Any user who can write
the parent directory can make a junction (`mklink /J`, no privilege needed), and
before v0.53.0 one wasn't seen, so the agent followed it without the key and never
pinned it. A volume mount point counts as well: it is the same kind of reparse point,
so the agent can't tell it from a junction, and a junction can name a volume too. To
watch a mounted volume without the key, watch it by its drive letter. The refusal
then says `is a junction, mount point or other reparse point to D`, or `resolves to D
through the junction, mount point or other reparse point L`. A followed junction is
pinned, and refused once it is repointed, as a symbolic link is.

The error then names the link and the directory the path resolves to:

```text
watch path /volume1/share/docs resolves to /volume2/share/docs through the symbolic link /volume1/share, and ghostship follows a symlinked watch path only when its config sets follow_root_symlink: true on it (#1359). ...
```

So:

- **Without `follow_root_symlink`**, a `path` that is a link fails every cycle with
  exit `1` under `--once`, and the heartbeat reports it (`ok: false`). The error names
  the directory the link points to and the key to set:

  ```text
  watch path /volume1/latest is a symbolic link to /volume1/runs/run-42, and ghostship follows a symlinked watch path only when its config sets follow_root_symlink: true on it (#1359). Set follow_root_symlink: true on this watch path in the signed config (it widens scope, so publish that version with allow_scope_expansion: true), or watch /volume1/runs/run-42 itself
  ```

- **With `follow_root_symlink: true`**, the agent follows the link, resolving every
  link in its path. Only `path` itself is followed: links inside the tree are still
  skipped. The first cycle backs up the directory and **pins** it. In pull mode
  (`--config-url`) the pin is saved in the writer's
  [baseline](#signed-config-over-s3-pull-mode), as `root_links` (watch path →
  directory), so a restart or a `--once` run keeps it. The directory is absolute, even
  for a relative `path` through a relative link. It is the directory itself, with every
  link resolved, those in the agent's working directory included, so repointing any of
  them is seen. Before v0.52.0 such a pin was saved
  relative, so it named a different directory from another working directory. A relative
  pin saved then is pinned again, absolute, when it names the same directory from the
  agent's working directory.
- **Once the link points anywhere else**, every cycle for that path is refused, and
  the baseline is left as it is. The error names both directories:

  ```text
  watch path /volume1/latest is a symbolic link to /volume1/runs/run-43, but this writer pinned it to /volume1/runs/run-42 when it first backed it up (#1359), so it refuses to back up /volume1/runs/run-43. Point the link back at /volume1/runs/run-42, or publish a config version with allow_scope_expansion: true, which lets this writer pin the link afresh
  ```

  A followed link that was replaced by a directory (so the path is no longer
  reached through any link) is refused the same way, as is a link that doesn't
  resolve or points at a file.
- **A followed path that is a directory, not a link,** is backed up as it is. Since
  v0.55.0 ([#2740](https://github.com/scttfrdmn/cargoship/issues/2740)), in pull mode,
  the first cycle that backs it up pins it to itself, saved in the baseline as
  `dir_pins` (see below) and logged at INFO as
  `msg="pinned a directory watch path to itself"`. The pin is the path itself, made
  absolute, not resolved again, so a link swapped in while the cycle checks the path
  isn't pinned; a link there by then is refused for that cycle. A followed path that is
  a file, not a directory, isn't pinned, and is refused as before.
  A link made there later is a move:
  it is refused like a link that moved, until a config version with
  `allow_scope_expansion: true`, and then logged at WARN and reported. Before, that
  link was pinned as a first pin, at INFO, wherever it pointed, `/etc` included, and
  backed up under a config without `allow_scope_expansion`. With a config file
  (`--config`) such a directory isn't pinned. Nor is a relative watch path, which a
  config signed before `sign-config` required absolute paths (#1614) may hold: the
  directory it names depends on the agent's working directory, so it is backed up as
  before, with `msg="a relative directory watch path is not pinned to itself"` logged
  once at WARN. Make the path absolute to have it pinned. If the baseline can't take
  the pin, the agent logs
  `msg="could not save a directory watch path's pin to itself, so it is not pinned"` at
  WARN, naming the baseline and the error, and backs the directory up unpinned, as
  before; the source's heartbeat `warning` says the directory isn't pinned, and the
  next cycle tries again. If the save failed because another agent process for the
  writer saved a newer baseline, the cycle is refused instead, and the next one
  reloads that baseline first.

```yaml
format_floor: v0.58
watch_paths:
  - path: /volume1/latest          # a link to the current run's directory
    follow_root_symlink: true
```

**Moving a pin.** Publish a new config version that sets `allow_scope_expansion:
true`. A writer that adopts a *changed* config with it drops its pins, and its next
cycle pins each followed link afresh. A new version without it keeps the pins of the
paths that still set `follow_root_symlink`. Removing the key, or the path, drops the
path's pin. Turning `follow_root_symlink` on for a path the writer already watches is
a scope widening, so that version needs `allow_scope_expansion: true` too, and
`validate-config --baseline` reports it as `WIDENS-SCOPE`. `validate-config` can't
see a moved link: the pin is the agent's own record, on the agent's disk.

The pins drop for every followed path, whatever the version widens, so a link that was
repointed on the box (to another share, say) is followed from that version on. Since
v0.55.0 ([#2712](https://github.com/scttfrdmn/cargoship/issues/2712)) the writer keeps
each dropped pin's directory in its baseline until the next cycle that backs the path up,
which compares the two and logs a move at WARN:

- A pin of another directory logs
  `msg="re-pinned a symbolic-link watch path to another directory"`.
- A path that is now a directory, not a link, logs
  `msg="a symbolic-link watch path is now a directory, not a link"` and is backed up as
  that directory. The writer pins the directory to itself, so a link made there later
  is a move like any other: it is refused until a config version with
  `allow_scope_expansion: true`. Before ([#2731](https://github.com/scttfrdmn/cargoship/pull/2731)),
  that link was pinned as a first pin, at INFO, wherever it pointed, `/etc` included.
  The baseline keeps this pin as `dir_pins`, apart from the links' `root_links`. An
  agent before v0.55.0 ignores `dir_pins`, so after a rollback it backs the directory
  up as it did before. If that agent then saves its baseline, it drops `dir_pins`,
  `repin_from` and `repins`, and after a return to v0.55.0 a link made there is pinned
  as a first pin, as before v0.55.0.

Both messages carry `directory` and `previous_directory`. The writer keeps the move in its
baseline. Every heartbeat entry for the source reports it, as `repinned_from`,
`repinned_to` and `repinned_at` (when the writer found it), with a `warning` that
`fleet status` shows and `fleet monitor` alerts on. This lasts until the writer adopts a
later config version, so a monitor that samples any heartbeat in between sees the move.
Publishing that version is how you acknowledge it. Either way the dropped pin is then
resolved, and the path is pinned to the directory it backs up, the link's or its own.

A re-pin to the same directory is logged at INFO and records nothing. Before, a re-pin was
logged at INFO, with the same text as a first pin, the heartbeat said nothing of it, and a
link that had become a directory was backed up without a word. If the link wasn't meant to
move, point it back and publish another version with `allow_scope_expansion: true`. If it
wasn't meant to become a directory, make it a link again and do the same: the directory
is pinned to itself, so the link is a move.

With a config file (`--config`) there is no baseline, so a pin lasts only as long as
the process: a restart pins the link afresh. `ghostship run SOURCE_DIR S3_URL` can't
opt in, so it refuses a `SOURCE_DIR` that is a link, or has one above it: pass the
directory the error names, or run from a config.

The backup itself belongs to the directory, as for
[`sync`](/guides/sync#a-source-that-is-a-symbolic-link): its manifest's
`source_path` is the directory and its `source_link` the watch path as
configured, and the heartbeat names the watch path.

**Checked again during the cycle.** The link check runs at the start of each cycle,
and the scan follows only after the cycle's S3 round trips. Since v0.53.0 the cycle
records the directory it checked, by device and inode (on Windows, volume and file
ID), and checks it again just before the scan, just after it, and just before the
upload ([#2206](https://github.com/scttfrdmn/cargoship/issues/2206)). If a link
appeared on the path in between, or the directory was replaced, the cycle stops and
stores nothing:

```text
watch path /volume1/share/docs is now reached through the link /volume1/share, which it wasn't when this cycle checked it, so the cycle stopped before the scan (#2206): it would back up another directory under this watch path's name. ...
```

Before v0.53.0, anyone who could write to a directory above the watch path could
swap it for a link in that window, and the cycle backed up the other tree under the
watch path's name. A swap put in place and taken away again between two of these
checks still was: the scans read the directory by its path. Since v0.54.0 the cycle
opens the directory once, just after its link check, and the directory it records
is the one that handle is open on, so no link can come and go between the two
([#2273](https://github.com/scttfrdmn/cargoship/issues/2273)). Each later check
compares the path with that directory. What the cycle stores is read through the
handle, following no link below it, whatever the path names by then:

- the delta scan's listing of the tree, and its stat of each entry;
- the probe of whether the source ignores case, which the version records;
- the upload's scan, and each read of a file's bytes: the archive, the compression
  probe, a direct upload, a resume's re-read, and the check after the upload that a
  deduplicated original is still as it was hashed.

Some reads still go by path, and none of them decides what bytes are stored:

- [Magika](/guides/features/magika), when it is on, is given each file's path, and its
  answer chooses only the compression level;
- the estimates that pick the transfer mode, the worker and shard counts, and the
  budget gate's object count read the sizes of the files by path.

A watch path that was itself a link as the cycle opened it, just after its check,
is refused (`… was a symbolic link when this cycle opened it …`), and so is one
that was a file, or on Windows a junction, then (`… was no directory when this
cycle opened it …`). A watch
directory the agent can see but not list is reported as unreadable
(`cannot read source directory … permission denied`), not as replaced. A walk
goes no deeper than a walk by path could: a path as long as `PATH_MAX` (4096
bytes on Linux, 1024 on macOS and the BSDs, 32,767 UTF-16 code units on Windows) is
reported and not walked into, so a
tree built deep inside the watch path can't use up the agent's file descriptors or
memory.

On Windows a directory above the watch path can't be renamed while a cycle
holds that handle (`Access is denied`): for the whole cycle now, where before
only during its scan and its reads.

### `exclude_patterns`

Matched against each entry's path **relative to `path`**, using
[`filepath.Match`](https://pkg.go.dev/path/filepath#Match) syntax (`*`, `?`, `[...]`,
none of which cross `/`). A pattern matches when it matches:

1. the whole relative path; **or**
2. for a pattern containing `/`, that path **or anything beneath it** (subtree); **or**
3. otherwise, **any single path segment** — which is what makes directory exclusion work.

Rule 3 is the important one: `#recycle` excludes the directory *and everything under
it*, because the first segment of `#recycle/2026/notes.txt` matches. A trailing slash
is optional (`cache/` is the same as `cache`).

`**` is deliberately **not** supported: per-segment matching already covers subtree
exclusion. Patterns like `erebus-work/**/*.log` are tracked in
[#710](https://github.com/scttfrdmn/cargoship/issues/710).

```yaml
format_floor: v0.58
watch_paths:
  - path: /volume1/homes/alice
    exclude_patterns:
      - "#recycle"        # the NAS recycle bin - often most of the volume
      - ".aws"            # never archive credentials
      - ".ssh"            # never archive private keys
      - "@eaDir"          # Synology thumbnail/index metadata, nested everywhere
      - ".DS_Store"
      - "*.tmp"           # basename glob, in any directory
      - "build/cache"     # one specific subtree
```

::: tip Credentials
`.aws` and `.ssh` are worth excluding on principle. A backup is a copy you will later
restore somewhere else, and an archive is only as private as the bucket it sits in.
:::

Exclusions apply to **both** the uploader and the change-detection pass, so excluded
files are not merely skipped — they stop being reported as new work on every cycle
([#716](https://github.com/scttfrdmn/cargoship/issues/716)). Excluded directories are
pruned rather than walked, so a large excluded tree costs nothing per cycle.

Since v0.52.0 `cargoship sync --exclude` takes the same patterns. A cycle refusal whose
way past is a new full version, such as `cannot read the previous backup state`, names
the `docker compose exec ghostship cargoship sync --force …` command to run, with each
of the watch path's patterns as an `--exclude`, and its encryption
([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Before, it named a bare `cargoship sync --force`,
which backed up the excluded files. If you ran that bare sync, its full version holds
the files the patterns keep out, and the command now named excludes them. When they
are most of the dataset, the deletion guard refuses that full version (`refusing to
upload a full version of … without N of the M files … (upload …; P%, over the 50%
cap)`), and names new excludes as a cause. Check that the files it would drop are the
ones the patterns keep out, then add `--max-delete-percent` to the command, once, a
little above the `P%` it reports: for 64%, `--max-delete-percent 70`. The guard still
refuses a run whose source is missing more than that, which `--max-delete-percent 100`
would let through, since 100 turns the check off.

A manifest under the writer's prefix that can't be read is the exception: since v0.52.0
the `cannot read the previous backup state` refusal for it names no full version
([#1849](https://github.com/scttfrdmn/cargoship/issues/1849)). Every cycle lists the
manifests there and is refused while one can't be read, since it may be the newest
version, so the full version went through and the next cycle failed the same way. Make
the manifest readable. A manifest a newer cargoship wrote (`this archive needs a newer
cargoship`) isn't damaged: run that cargoship, or a later one, and don't remove it. A
damaged one that can't be repaired can be removed by hand, which gives up its version
and every later version that builds on it, since none of them restores without it; the
refusal names those versions. Since v0.58.0 the next cycle then finds the manifest gone,
as a listing of that version's `uploads/<id>/` shows no `manifest.*` object, and uploads a
full version, which restores, with a heartbeat warning that names the version removed,
where before v0.58.0 it was refused on their broken chain; it is still refused while that
root holds a manifest object it can't read, or can't be listed
([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). `cargoship delete s3://…/uploads/<id>` removes
the rest of an upload's objects, and refuses one that a later version builds on, so
delete the versions given up first, in the order the refusal names them (the furthest
down the chain first, so none builds on one before it), or pass `--allow-dependents`, which makes the uploads its refusal names unrestorable.
While another manifest under the prefix can't be read, whether it, or a version whose
chain runs through it, builds on the one removed is unknown, so the refusal names those
as what the removal may also give up, and delete refuses on the same grounds. Pass
`--allow-unreadable` only once you know none of them builds on the upload. A newer
cargoship reads its own manifests, so when one of them sits beside a damaged one, run it
first: it names every version the removal gives up, or, beside a second damaged one,
more of them, and those it may also give up. If delete names other uploads that use the upload's objects (a compacted version or
a copy that names them, or an interrupted upload), leave those objects in place rather
than pass `--allow-dependents`.

Changing `exclude_patterns` for a path that is already backed up stops those files
being uploaded. If the agent runs with `ghostship run --track-deletes`, the next
cycle also records them as deleted. Delete tracking is a flag of `ghostship run`,
not a config key, and the `compose.yaml` that `init` writes doesn't pass it: add
`- --track-deletes` to the service's `command:` list to turn it on. Since v0.52.0
each version records which ([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)).
Without it, a file deleted locally stays in the backup, so `dataset prune` refuses
to remove the last versions that hold a file the kept versions don't, unless
`--allow-dropping-files`. A full version leaves such files out. A cycle uploads one when
the version its cache entry names was deleted, or when the entry expires: every 30 days
before v0.52.0, and since then only when the entry
[can't be re-validated](#an-expired-cache-entry-is-re-validated). Since v0.52.0 a cycle
with a change also uploads one when the version it would build on records a relative root, as
an agent before then recorded one (see the [`path` row](#watch-paths-reference)), and in place of
a chain of two source roots ([#1870](https://github.com/scttfrdmn/cargoship/issues/1870)). A file a cycle recorded
deleted while the agent ran with `--track-deletes` doesn't count: the prune names it and
goes ahead. Since v0.52.0 such a full version records the version it continues
([#1890](https://github.com/scttfrdmn/cargoship/issues/1890)): the one its cache entry
names, the writer's own last version, or, when the cycle read its versions from S3, the
version it replaces when that is the dataset's only head. So where two agents share a
writer id, a delete one agent recorded after it doesn't excuse a copy on the other agent's
fork. An entry an older CargoShip wrote names no version, and a forked dataset has more
than one head: the full version then records none, and continues nothing, so a delete
recorded after it excuses no copy before it. So does a cycle in place of a legacy-chunk
chain, which lists no versions: its full version records no `replaces_manifest_id`,
continuing its dataset but no version of it. A prune may then refuse to drop a file only
that chain's versions hold, until you remove those versions with `cargoship delete` or
pass `--allow-dropping-files`. See
[Tracking deletions](/guides/sync#tracking-deletions).

A `track_deletes:` key in a fleet config is one that nothing reads, and since
v0.47.0 such keys are reported rather than silently dropped (#1306):

- `ghostship validate-config` prints a `WARNING:` naming each one by its YAML path
  and line, with a "did you mean" hint when it looks like a misspelling, such as
  `exclude_pattern` for `exclude_patterns`. With `--strict` it fails (exit `1`).
- `ghostship sign-config` refuses a config with any unknown key (exit `1`), and
  writes no `.sig`.
- `ghostship run` warns about each one. With `ghostship run --strict` it refuses
  the config instead, and a refused pulled config falls back to the last-good one.
  If the last-good config has an unknown key too, it can't run under `--strict`
  either, but it still guards the pulled config against a rollback or a widening.
- A config signed before v0.47.0 that has unknown keys still verifies and runs,
  with a warning, until you fix it and re-sign.

See also [Signed config over S3](#signed-config-over-s3-pull-mode) below.

### An expired cache entry is re-validated

A writer that diffs against its manifest cache trusts the entry for 30 days, because the
cache can't see that an object it names was deleted, expired by a lifecycle rule, or lost.
Before v0.52.0 the writer then uploaded a full version. Without `--track-deletes`, that
version left out every file deleted locally since the last one, and once `dataset prune`
removed the versions before it, the backup no longer held those files, though the writer
was configured not to record deletes.

Since v0.52.0 ([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)) the cycle
checks the entry against what is stored instead, and refreshes it, so the cycle chains on
as before it expired, when both of these hold:

- **Every data object the entry names is listed,** at its key or at one a read finds it
  at. The cycle lists the writer's `uploads/` prefix, in its current and pre-v0.44.0
  forms, with no delimiter: one request per 1,000 objects, once every 30 days. A version
  whose objects are gone because `cargoship balance --execute` rewrote it, with only the
  chunks a balance stores in their place, counts as stored. The cycle builds on it as
  stored, and records what it listed of it, as it does for the version it builds on
  ([#1751](https://github.com/scttfrdmn/cargoship/issues/1751)). The entry is the dataset
  as of its version, so it doesn't name an older version's own `chunk-N` chunks once a
  later version replaced their files. Those count neither way: what the cycle recorded of
  the version says which are its own, or, with no record, their names do. A
  `chunk-rebalance-*` chunk must still be there.
- **The chain a restore of the entry's version reads is stored.** When the cycle can read
  the manifests, it reads them as a restore does, from the entry's version along each
  version's previous one, and needs exactly those. A version that `dataset prune`
  compacted builds on nothing, so the versions it pruned aren't needed. When it can't
  read them (a write-only role can't decrypt an encrypted manifest, and a role without
  `s3:GetObject` on them can't read a plaintext one), it judges the chain the entry
  records from the listing: it needs a manifest for each version, up to the first a prune
  compacted. The log line says when it stopped there. An entry that records no chain, as
  one written before v0.52.0 doesn't, can't be judged that way, so it gets a full version,
  which records one.
- **Each manifest is the one the writer stored**, when the cycle can't read the manifests
  ([#1830](https://github.com/scttfrdmn/cargoship/issues/1830)). The entry records the
  key, size and ETag S3 reported for each manifest of its chain when the writer stored it,
  and the listing must show the same object. A manifest written over, or replaced by a
  copy of another version's, gets a full version. A version a prune compacted is judged
  by the `.pre-compact.bak` the prune leaves beside its manifest, but only when the
  manifest is no longer the one recorded and the backup is its size, so a prune stopped
  between the two leaves the version's chain as it was. A manifest a balance rewrote is
  judged by its chunks, as above, when the balance left a chunk the entry names gone.

  Such a version keeps the manifest the writer first saw
  ([#1859](https://github.com/scttfrdmn/cargoship/issues/1859)). The first cycle that finds
  the version rewritten records its manifests and their sizes, before an expiry refreshes
  the entry, and every later record of it keeps them. Each cycle that builds on the
  version then holds it to them, within the entry's age and at an expiry: a manifest that
  isn't one of them gets a full version. Two things it allows:
  - a `chunk-rebalance-*` chunk that no record lists, stored since the record, as another
    balance stores;
  - a `.pre-compact.bak` beside the manifest, of the size of the one recorded, as a prune
    that compacted the version leaves. The entry's stamp of such a version's manifest may
    be from before the balance, when a cycle within the entry's age recorded it, so the
    record's size is what tells the compaction. The cycle that tells it records the
    compaction's manifests and sizes as it listed them, in place of the ones it first saw,
    before an expiry refreshes the entry. The backup stays, and it is a copy of the
    manifest recorded before, so a manifest put over the compaction later is neither the
    one recorded nor beside a backup of its size, and gets a full version. The record also
    marks the manifests as a compaction's: with the record's size now the compaction's and
    the entry's stamp from before the balance, the mark is what tells a later expiry that
    the version's chain ends there. That expiry checks the mark before the stamp, as the
    newer of the two, so a manifest put over the compaction is held to the record, whichever
    cycles, within the entry's age or at an expiry, recorded the balance and the compaction.

  What it can't see:
  - A record vouches for the manifest as the writer first saw it. A manifest written over
    the balance's before that first cycle, or on a host without the record, isn't seen.
  - Another balance of the version that kept every chunk the record lists: the cycle
    builds on it, and once the record lists that balance's chunks, the next cycle gets a
    full version. That is a cost, not a loss.
  - At an expiry, a manifest that isn't the one recorded, beside every chunk the entry
    names, gets a full version, whatever `chunk-rebalance-*` chunks are beside it. A
    balance that moves files out of chunks it keeps, or whose delete of a vacated chunk
    failed, leaves that. But a balance stopped after it stored its chunks and before it
    wrote its manifest leaves the same chunks, and a manifest then written over outside
    CargoShip lists the same, so the writer can't tell them apart. After such a balance
    the full version is a cost, not a loss. Each write-only writer whose dataset the
    balance kept every chunk of uploads one, at its entry's next expiry: 30 days after
    the last cycle with a change saved the entry, by default. That is once per such balance
    per writer, where v0.51.1 uploaded a full version at every expiry.
  - A manifest put over a compaction of the version before the writer next lists it: that
    cycle takes it for the compaction, records it, and builds on it, as with the balance's
    manifest before the first cycle.
  - A `dataset prune` stopped after it stored the backup and before it wrote the
    compaction leaves the backup beside the manifest recorded, which a listing doesn't
    tell from a compaction. A manifest put at the version's key after that, such as a copy
    of the one from before the balance, is taken for the compaction, recorded, and built
    on, and the dataset doesn't restore.

  On a store whose listings give no ETags, as some S3-compatible stores, and proxies in
  front of S3, don't give them
  ([#2070](https://github.com/scttfrdmn/cargoship/issues/2070)), the
  record holds the ETag a HEAD of each such manifest gives, one request a manifest, on such
  stores only, and each later check HEADs it again to compare. The write-only policy lets
  the writer HEAD its manifest objects. Where a HEAD gives none either, as when the role
  may not make one, a manifest of another size is still told from the one recorded, but
  one of the same size can't be: the first cycle that checks the record uploads a full
  version, and its heartbeat says the store gives no ETags. That is once per balance or
  compaction per writer. Before, the listing's empty ETag was taken for the one recorded,
  so a manifest written over the balance's was built on, and the dataset didn't restore.
  Where such a role's store gives no times in its listings either, the check at the
  cycle's manifest write can't tell a manifest of that size written over the version the
  cycle builds on, and the heartbeat says so
  ([#2111](https://github.com/scttfrdmn/cargoship/issues/2111)).

  [#1997](https://github.com/scttfrdmn/cargoship/issues/1997) tracks a mark a balance would
  leave for a listing to see, which would remove the first three. The last two are about
  a prune's backup, which no such mark tells apart.

  A refresh records what it listed. An entry that records no stamp of a manifest gets a full
  version, which records them: one written before v0.52.0, or written by an older
  release after a downgrade, which drops the stamps it doesn't know. So a downgrade
  costs one more full version, at the first expiry after the upgrade back.

Data objects are compared by key only, not by size. Before v0.52.0, the full version at
every expiry uploaded every file still in the source again, so it also replaced a data
object that had been overwritten in place with different bytes. A refresh doesn't upload
them, so it doesn't repair such an object: run `cargoship verify --deep` to find one. A
manifest's size and ETag show that its bytes changed, not that the new bytes are wrong.
Some copies give the same bytes a new ETag, so the manifest gets a full version, which
records the new one: a copy of an SSE-KMS object onto its own key, as S3 Batch Operations
re-encryption or `aws s3 cp` of an object onto itself makes, and any multipart copy. A
lifecycle transition keeps the ETag. Replication does too, except of an SSE-KMS object:
S3 gives its replica another ETag, so a manifest that replication writes over the
writer's from another bucket, as two-way replication can, gets a full version too.
So a manifest replaced after a compaction or a balance rewrote it, before the writer
listed it, passes as that rewrite. So does a manifest written over beside the
`chunk-rebalance-*` chunks of a balance killed before it wrote the manifest: nothing in
a listing tells them from a finished balance's
([#1859](https://github.com/scttfrdmn/cargoship/issues/1859)). A writer that can read
its manifests reads each one instead.

When something is missing, the role may not list the prefix, or the chain can't be
judged, the cycle uploads a full version as before. A dry run uploads nothing and says it
would. The heartbeat warning of that full version says why, and names each file of the
dataset that version leaves out: the first 20, then a count. A file whose data object is
still stored stays only in the older versions, until they are pruned. One whose data
object is gone is lost. The warning is in the heartbeat for that one cycle's interval
only, and `fleet monitor` doesn't alert on it, so check the agent's log, or the heartbeat
just after an expiry, for it.

### A full version is checked against the writer's last count

A writer that diffs against its manifest cache uploads a full version when the version its
entry names was deleted, and when an expired entry can't be
[re-validated](#an-expired-cache-entry-is-re-validated). Since v0.52.0 any writer uploads
one, at its next change, when the version it would build on records another root than its own
([#1782](https://github.com/scttfrdmn/cargoship/issues/1782)), or is of a chain whose older
versions already record another root, as an `upload --incremental --prev-manifest` of another
directory recorded before v0.52.0
([#1870](https://github.com/scttfrdmn/cargoship/issues/1870)). Restore refuses a version built on
either. The one in place of a version of another root is checked as a version built on it would
have been, and against the count as well. With no count recorded, or a record that can't be
used, it is checked against the dataset it replaces instead
([#1923](https://github.com/scttfrdmn/cargoship/issues/1923), and [below](#no-count-recorded)).
The one in place of a chain of two roots is checked against the count, not as a version
built on the chain would have been. With no count to check against (no manifest cache, a
fresh one, a record you deleted, or one that can't be used), it is checked as `cargoship sync`
checks it, against the dataset's files of its own root. Deleting the record doesn't get past a
refusal of it, so the refusal says to raise `max_delete_percent` for one cycle. Either way the cycle
diffs against the files of its own root, so `track_deletes` doesn't record the other root's
files deleted; the heartbeat names them apart. A refused cycle says why its version was a full one.
With `allow_empty_source` and `track_deletes`, an empty source on such a chain fails the cycle,
since a full version of no files records nothing.
A writer that reads its manifests numbers either after every version of the dataset stored. A
full version builds on
no earlier one, so every file its scan doesn't find drops out of the dataset, with or
without `--track-deletes`, and a later `dataset prune` deletes its data. Since v0.52.0
([#1639](https://github.com/scttfrdmn/cargoship/issues/1639)) the agent checks that full
version against how many files its own cycles found, not against the dataset: a
writer that doesn't track deletes keeps every path it ever saw in its dataset, so a drop
folder whose files come and go would be refused at every expiry.

Each successful cycle records its count in a file of its own beside the cache entry, in
the `cargoship-state` volume (`~/.cargoship/manifest-cache/<hash>.lastscan`, mode `0600`).
The record is anchored:

- **The anchor** is the count the writer's last full version found. A cycle that finds
  more raises it, before it uploads anything, so an agent that stops after the upload
  keeps the rise. A version that records deletions (with `--track-deletes`, which the
  cap accepted) lowers it by those deletions: those files are out of the dataset, so a
  full version without them leaves nothing out. A
  [refresh](#an-expired-cache-entry-is-re-validated) of an expired cache entry vouches for
  the dataset as a full version does, so it resets the anchor to its count, but only when
  that count is within the cap of the anchor. Nothing else lowers it.
- **A full version is checked against the anchor.** It may be at most `max_delete_percent`
  (default `50`) below it.
- **A cycle within the cap of the anchor** records its count.
- **A cycle further below the anchor** records nothing. Without `--track-deletes` such a
  cycle records no deletion and goes ahead. A writer that diffs against its manifest cache
  (a write-only role) leaves a heartbeat warning, on that cycle and on every cycle after it
  until the files are back. A drop counts from the anchor, not from the cycle before, so a
  share that loses its files in small steps can't walk the count down to what the full
  version at expiry then finds. A writer that reads its versions from S3 doesn't warn: it
  never uploads the full version the anchor guards.
- **An empty scan,** which goes ahead only with `allow_empty_source: true`, never moves
  the record.
- **Two agents that share the cache directory** don't write over each other's count:
  each cycle re-reads the record under an exclusive lock on `<hash>.lastscan.lock` beside
  it, so a rise one agent recorded stands. The lock file stays behind. Once a record is
  saved, the agent writes a mark into it, which marks that a record was written for the
  watch path here, so don't delete it: a record missing beside a marked lock is one you
  deleted, and one missing beside an empty lock, or without one, was
  [never recorded](#no-count-recorded).
  Two agents for one writer with local configs that share a cache can still race the
  guard's check before an upload, while an agent in pull mode can't, because the
  [baseline lock](#signed-config-over-s3-pull-mode) ([#1614](https://github.com/scttfrdmn/cargoship/issues/1614)) lets only one run per writer.

The warning looks like this:

```text
warning: the scan of /data found 40 files, 60 fewer than the 100 this writer's cycles found at 2026-12-01T09:30:00Z (60%, over the 50% cap). The full version this writer uploads when its expired manifest cache entry can't be re-validated, or when the version it cached is deleted, is checked against 100, so it is refused until the files are back, and this warning repeats each cycle until then. …
```

The full version is then refused until the files are back, and the cycle fails each
interval with an error that names the record's path. If the files really are gone, reset
the count once by deleting the record. The warning and the error name both commands. In
the container `init`'s `compose.yaml` runs, from the directory that holds `compose.yaml`:

```bash
docker compose exec ghostship rm '/home/cargoship/.cargoship/manifest-cache/<hash>.lastscan'
```

For an agent run without compose, `rm` the path the error names on the host that runs it.
An agent on Windows names `Remove-Item -LiteralPath`, quoted for PowerShell, in place of
both ([#2046](https://github.com/scttfrdmn/cargoship/issues/2046)). The next cycle uploads the full version and records the count it finds. Or raise the watch
path's `max_delete_percent` (`100` turns the check off) and re-sign the config.

A record that can't be read, which the heartbeat warns about, isn't taken as no count. Until a
cycle that goes ahead replaces it, the full version is checked against the dataset it
replaces, as `cargoship sync --force` checks one. A cycle whose scan the dataset would refuse
as a full version doesn't replace it, as with [no count recorded](#no-count-recorded). A
refusal names the record and how to
delete it, after which the next cycle uploads the full version
([#1923](https://github.com/scttfrdmn/cargoship/issues/1923)). With the record deleted, the full
version is checked only for an empty source. That holds only where its lock is marked, as a
cycle that saved the record marks it. With an unmarked lock, the writer reads as having
[no count recorded](#no-count-recorded) once the record is deleted, so the refusal says to
raise the cap for one cycle instead. The other exception is the full version in place of a
[chain of two roots](#a-full-version-is-checked-against-the-writer-s-last-count): with no
usable count it is always checked against the dataset, so its refusal doesn't name the record.
A link at the record's path is never followed.

<a id="no-count-recorded"></a>**No count recorded.** A record missing with no marked
`<hash>.lastscan.lock` beside it was never written here
([#1928](https://github.com/scttfrdmn/cargoship/pull/1928)). That is the case:

- on the first cycle of any kind after an upgrade from a release before v0.52.0, which
  recorded no count;
- after the `cargoship-state` volume was recreated;
- for a watch path whose spelling changed, as a relative one's does once the agent backs up
  its absolute path ([#1717](https://github.com/scttfrdmn/cargoship/issues/1717)), since
  `<hash>` is of the path;
- after an agent stopped, or the disk filled, between locking the record and saving it.

The full version is then checked against the dataset it replaces, as with no manifest cache.
If its files are really gone, raise the watch path's `max_delete_percent` for that one cycle,
and put it back once the full version is written: there is no record to delete. A cycle the
check refuses records nothing, so the next one is refused too, rather than passing against
the count of what is left.

Until a count is recorded, a cycle of any kind records one only when the dataset would take
its scan as a full version, within `max_delete_percent` of the dataset's files of its own
root. Without `track_deletes`, a partly mounted source whose remaining files are unchanged
is a cycle with no changes. It goes ahead, but records no count, and its heartbeat warns:
`the scan of … found N files, and M of the K files of the dataset as of upload … aren't among
them …`. The warning repeats each cycle until the files are back, so a missing mount shows
before a full version is needed, and that full version is checked against the dataset.

Check that the source is fully mounted before you start the upgraded agent. A writer
without `track_deletes` whose dataset still holds files deleted from the source long ago
([#1639](https://github.com/scttfrdmn/cargoship/issues/1639)) is refused on that first check
against the dataset even when the source is fully mounted, and warned of on each cycle
before it. The way past is the same: raise `max_delete_percent` for one cycle, and put it
back once the full version is written.

## Provisioning a writer (`init`)

`cargoship ghostship init` scaffolds a complete, deployable bundle for one writer —
a **write-only** IAM policy, a signed-config skeleton, a `compose.yaml` that mounts
credentials as a file (never env), and the baked config-signing public key:

```bash
cargoship ghostship config-keygen --out ./keys        # once per fleet
cargoship ghostship init s3://backups/nas --writer-id lab-nas-1 \
  --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd \
  --public-key ./keys/config-signing-public.pem --out ./lab-nas-1
```

By default it makes no AWS calls — attach the emitted `iam-policy.json` to a new IAM
identity with your own tooling. That policy is the genuine write-only footprint
(`ghostship iam-policy --write-only` emits it standalone).

**What the writer's policy grants:**

- `s3:PutObject` on the writer's own prefix, and `s3:PutObjectTagging`, used only with
  `tag_chunks: true` for the lifecycle chunk tag.
- `s3:ListBucket`, scoped to its own prefix, and since v0.58.0, in a statement of its
  own, `WriterListPreFloorTrees`, to its rooted twin, `/writers/<id>/*`
  (`/<BASE>/writers/<id>/*` for a writer whose data is under the base), which no release
  writes ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). The agent lists
  one key in each tree where a release before v0.58.0 may have stored its uploads, and
  refuses a cycle beside one stored there rather than take it for absent. It is a listing
  alone. A policy made before v0.58.0 lacks that one statement, and its writer warns of
  the denied listing every cycle, in its log and its heartbeat (`pre_floor_unchecked` in
  `fleet status --json`). The warning names the statement, with the writer's bucket,
  prefix and partition: add it to the writer's policy, and change nothing else in it (for
  a minted writer, its managed policy `cargoship-writer-<id>`). Its `--write-only` grants
  and KMS grants stay as they are. For a writer at the bucket root, in the aws partition,
  it is `{"Sid": "WriterListPreFloorTrees", "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": "arn:aws:s3:::BUCKET", "Condition": {"StringLike": {"s3:prefix": ["/writers/<id>/*"]}}}`.
- Since v0.58.0, `s3:ListBucket` in another statement of its own, `WriterListOtherSpellings`,
  to the `uploads/` trees under the other spellings of its prefix outside it:
  `./writers/<id>/uploads/*`, `writers//<id>/uploads/*` and `writers/./<id>/uploads/*`, and two
  more for each segment of a base. A release before v0.58.0 wrote under whichever
  spelling of a prefix it was given, so before each new version the agent lists one key
  of the new version's root in each, with the trees above, to check that its ID is
  unused ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). It is a listing
  alone. Under a policy without it S3 denies those listings, and the check goes on
  without a word.
- Read-only `s3:GetObject` on its config, by exact key: `BASE/fleet/<id>/config.yaml` and
  its signature, `config.yaml.sig`, the two objects an agent pulls
  ([#1610](https://github.com/scttfrdmn/cargoship/issues/1610)). Before v0.52.0 it was
  `BASE/fleet/<id>/*`, which also covered anything else stored there.
- Read-only `s3:GetObject` on its own manifests, by exact name
  ([#1561](https://github.com/scttfrdmn/cargoship/issues/1561), since v0.51.0). The
  resource is `writers/<id>/uploads/*/NAME`, one for each of `manifest.json.gz`,
  `manifest.json`, `manifest.encrypted.json.gz`, `manifest.encrypted.json`,
  `manifest.partial.json.gz` and `manifest.partial.encrypted.json.gz`. The manifests name
  the files it backs up, their sizes and checksums, which it has already. It reads them so
  that the agent diffs against what S3 holds, and to read back a manifest whose PUT
  response was lost.
- `s3:GetEncryptionConfiguration` on the bucket
  ([#3064](https://github.com/scttfrdmn/cargoship/issues/3064), since v0.57.0): the
  bucket's default encryption, which a config with no KMS key stores data under. It is
  bucket configuration and holds no object data. A writer that lost its manifest cache
  reads it to show that the default is a customer managed key before it starts a new
  dataset (see [Encryption](#encryption)).
- On the fleet key, `kms:GenerateDataKey`, and `kms:Decrypt` **only through S3**
  (`kms:ViaService`): AWS requires it for an SSE-KMS multipart upload, and S3 uses it to
  decrypt the manifests the writer reads.

**What it doesn't grant:**

- `s3:DeleteObject`, or any other delete: a compromised writer can't delete any data.
  `s3:PutObject` still lets it overwrite objects in its own prefix; Versioning keeps the
  old versions.
- `kms:Decrypt` of its own. So with `encrypt_manifest: true` it can't open its manifests,
  and the agent diffs against its local manifest cache instead. Before building on the
  version the cache names, it lists that version, and if a `cargoship delete` removed it,
  uploads a full version of the dataset instead of chaining to it.
- Reading any chunk, or a direct upload's files: an explicit deny covers
  `writers/<id>/uploads/*/files/*`. One exception: IAM's `*` matches across `/`, so a file
  of a direct upload made before v0.44.0, stored at `uploads/<id>/<path>` rather than under
  `files/`, is readable if its name is exactly one of the six manifest names. A file named
  anything else, such as `k8s/manifest.yaml`, isn't.
- Any access to another writer's prefix.

With `--kms-key-arn` the config skeleton also sets `s3_config.kms_key_id`, so the agent
stores data and manifests under the key (see [Encryption](#encryption)). It must be the
key's ARN, `arn:aws:kms:REGION:ACCOUNT:key/KEY-ID`, in any partition (`arn:aws-cn:kms:…`,
`arn:aws-us-gov:kms:…`). The policy's ARNs are then in the key's partition (see "The
policy's partition" below). A policy grants a KMS
key by its key ARN only, so `init` and `iam-policy` refuse a key id, an alias or an alias
ARN with exit `2` (`aws kms describe-key --key-id alias/NAME` prints the key ARN). Before
v0.52.0 they wrote one into the policy, which then granted no key, so every SSE-KMS write
was denied. A missing or invalid `--writer-id` exits `2` too; it exited `1`. The bundle README
walks through signing + uploading the config and `docker compose up -d`.

**`--mint` (turnkey provisioning).** If the control-machine credentials have
`iam:Create*` and `iam:GetUser`, `ghostship init --mint` provisions the identity live: it creates the IAM
user `cargoship-writer-<id>`, attaches the write-only policy, creates an access key,
writes `aws-credentials` (0600) into the bundle, and runs the #529 access preflight.
Decommission with **`cargoship ghostship scuttle <id>`** — it deletes the access keys,
detaches + deletes the cargoship-managed policy, and deletes the user (idempotent; only
the cargoship policy is deleted). It first reads the user, so the operator role needs
**`iam:GetUser`** (see the next paragraph). It deletes the policy's non-default versions first,
which IAM requires before it deletes a policy, so a policy edited in place no longer
stops `scuttle` before `--purge-data`
([#1613](https://github.com/scttfrdmn/cargoship/issues/1613)). A policy that another
principal also holds can't be deleted: `scuttle` still deletes the user and its keys, but
leaves the policy and its versions, and exits `1` naming it, so detach it from the others
and re-run ([#1704](https://github.com/scttfrdmn/cargoship/issues/1704)). `--purge-data s3://BUCKET/BASE --yes` additionally
deletes that writer's `<BASE>/fleet/<id>/` config and any `<BASE>/writers/<id>/` data. The
base is required, so the purge can't reach another fleet in the same bucket. Of
`<BASE>/fleet/<id>/` it deletes only `config.yaml` and `config.yaml.sig`, the two objects
the fleet keeps there, and names anything else it finds and leaves it: a fleet nested at
the base `<BASE>/fleet/<id>`, which earlier releases accepted, keeps its data. The
writer's own data under `<BASE>/writers/<id>/`, its `uploads/` and heartbeat, is deleted.
When any object there is under a `writers/` or `fleet/` directory, at any depth, the purge
is refused before anything is changed, the IAM identity included, and exits `1` naming up
to 10 of them ([#1699](https://github.com/scttfrdmn/cargoship/issues/1699)). Such objects
may be the data and configs of a fleet nested at a base under the writer's data prefix,
which `ghostship` refuses since [#1424](https://github.com/scttfrdmn/cargoship/issues/1424)
but earlier releases accepted. Run `ghostship scuttle <id>` without `--purge-data` to revoke the
identity alone. If the objects are the writer's own, a backed-up directory named `writers`
or `fleet`, delete them with `cargoship scuttle --bucket BUCKET --prefix <BASE>/writers/<id>`
after checking, then re-run the purge for the config. Releases from v0.54.0 to v0.57.x
refused the purge, too, while an upload under the data prefix had data under
`/<BASE>/writers/<id>/uploads/<upload-id>/`, where a release before v0.44.0 stored an
upload to `s3://BUCKET//<BASE>/writers/<id>`
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). Since v0.58.0 the purge
deletes nothing there: it lists one key in each of `<BASE>/writers/<id>//uploads/`,
`/<BASE>/writers/<id>/uploads/` and `/<BASE>/writers/<id>//uploads/`, and refuses,
before it revokes or deletes anything, while one holds an object, naming it and the
format floor, or while S3 denies that listing, naming the `s3:ListBucket` grant
([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). Remove such an upload
with the `cargoship delete` of the release that wrote it, then purge again. `fleet
status` names such an upload of a silent writer (`pre_floor_upload` in `--json`).
A purge that fails after deleting objects says how many it deleted.

**Writer IDs that differ only in case.** Writer IDs keep case, so `nas1` and `NAS1` are
two writers with two `writers/<id>/` prefixes. IAM user and policy names ignore case, so
`cargoship-writer-NAS1` finds `nas1`'s user. Before v0.55.0 a scuttle of `NAS1` deleted
`nas1`'s access key and user and left its policy orphaned
([#2711](https://github.com/scttfrdmn/cargoship/issues/2711)). Now `scuttle` reads the
user first (`iam:GetUser`). It refuses, deleting nothing, unless IAM stores the user's name
as `cargoship-writer-<id>` exactly. The refusal names the writer the user belongs to.
Such a writer can't have an IAM identity of its own, so with `--purge-data` the scuttle
warns that it has none to revoke and leaves the other writer's identity untouched. It
then purges the writer's data and config as usual. It deletes nothing beside the other
writer's user. Since v0.58.0 that includes a policy of the writer's own name that a mint
before v0.55.0 left there ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).
The scuttle names such a policy by its ARN, with the commands for it: delete it with
`aws iam delete-policy --policy-arn ARN`, once
`aws iam list-entities-for-policy --policy-arn ARN` shows that no principal holds it. An operator role without
`iam:GetUser` gets an error naming it, and nothing is deleted. For the same reason
`init --mint` refuses a writer ID that differs from an existing writer's only in case.
When a name it creates already exists, it reads the user to tell whose it is. Without
`iam:GetUser` it refuses with an error naming the permission, and deletes the policy it
had just created; before, it took the user it couldn't read for none of another writer's
and advised a scuttle.
The error names that writer and asks for an ID that differs in more than case. It no
longer advises a scuttle, which was the step that revoked the other writer. A policy of
the writer's own name that an earlier mint left beside the other writer's user is
deleted when no principal holds it. Otherwise the error gives the
`aws iam delete-policy --policy-arn` command for it.

For a writer you created yourself (without `--mint`), `ghostship iam-policy` emits the
same policy `init` does. It scopes data to `writers/<id>/` at the bucket root, where a
`--config-url` agent writes. Pass `--data-under-base` for a writer that runs
`cargoship sync --writer-id` or `ghostship run SOURCE s3://BUCKET/BASE`.

**The policy's partition.** The policy's ARNs are in the partition the writer's account
is in: `arn:aws-cn:s3:::…` for a China region, `arn:aws-us-gov:s3:::…` for GovCloud, and
likewise for the other partitions. `init` and `iam-policy` take the partition from
`--kms-key-arn` when one is given, else from `--region`, else from the region the AWS SDK
finds (`AWS_REGION`, the profile, the config file's `aws.region`), else from `us-east-1`,
which is in `aws`. The `aws-*-global` pseudo-regions are in their own partitions, as the
SDK has them. A FIPS pseudo-region (`fips-us-gov-west-1`, `us-gov-west-1-fips`) is in
the partition of the region it names, since the S3 client sends its requests there with
FIPS endpoints. Neither command makes an AWS call for it, and a profile it can't load is an
error. With `--write-only`, `kms:Decrypt` is granted only through S3: `kms:ViaService`
is `s3.*.amazonaws.com` in every partition, China's included, as the AWS KMS guide
specifies. These exit `2`:

- a `--region` and a `--kms-key-arn` in different partitions;
- a key ARN whose region isn't in its own partition, or whose partition isn't an AWS
  partition (such as `aws-gov` for `aws-us-gov`);
- a region that isn't written in lower case with no spaces, such as `CN-NORTH-1`. The
  refusal names what set it: `--region`, `AWS_REGION`, `AWS_DEFAULT_REGION`, the AWS
  profile, or `aws.region` in the config file.

Before v0.52.0 every S3 ARN named the `aws` partition. In another partition the policy
granted no S3 access, so every write was denied
([#1763](https://github.com/scttfrdmn/cargoship/issues/1763)).

::: warning Regenerate policies made before v0.46.0
A writer policy made with an earlier release has no `kms:Decrypt` through S3, so the
agent can't write SSE-KMS data under the fleet key
([#990](https://github.com/scttfrdmn/cargoship/issues/990)). Before `iam-policy`
matched `init` in v0.46.0, a policy it emitted for `s3://BUCKET/BASE` covered only
`BASE/writers/<id>/`, which a `--config-url` agent doesn't write to
([#997](https://github.com/scttfrdmn/cargoship/issues/997)). Regenerate with
`ghostship iam-policy … --write-only --kms-key-arn …` and replace the attached policy
before adding `kms_key_id` to the writer's config.
:::

::: tip Policies made before v0.51.0
A writer policy made with an earlier release has no `s3:GetObject` on the writer's
manifests ([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)). The agent works as
before: it diffs against its manifest cache, and can't read back a manifest whose PUT
response was lost ([#1515](https://github.com/scttfrdmn/cargoship/issues/1515)), so that
cycle fails. Since v0.52.0 the cycle records the version beside its manifest cache entry,
and the next one lists the manifest's key
([#1952](https://github.com/scttfrdmn/cargoship/issues/1952)). It builds on the version
when S3 lists the manifest the cycle sent there, by its size and ETag, and uploads the
changes again when nothing is there. Before, it always uploaded them again, as a second
version of the same change when the manifest was stored. It still does that when another
object is at the key, or the listing is denied. The heartbeat warning says so, from the
first cycle that finds it, failed or not, until a cycle stores that second version. Under
a KMS key an object's ETag isn't the MD5 of its bytes, so the size alone is matched when
the config sets `s3_config.kms_key_id`, or when S3 reported SSE-KMS on a write of that
cycle, or of the one that stored the version it built on, as it does for a bucket whose
default encryption is SSE-KMS. Without either, such a bucket's manifest is taken for
another object, and so is one on an S3-compatible store whose ETags aren't MD5s: the
cycle uploads the changes again, and warns. Setting `s3_config.kms_key_id` avoids that.
Its `s3:ListBucket` already lets it see that the version it builds on was deleted. To grant
the read, regenerate the policy with `ghostship iam-policy … --write-only` (add
`--kms-key-arn …` as before) and make it the attached policy. For a writer made with
`--mint`, that is a new default version of the managed policy `cargoship-writer-<id>` under the IAM path `/cargoship/`
(`aws iam create-policy-version … --set-as-default`). `init --mint` won't re-mint a writer
that exists: it refuses, so an existing writer is never re-keyed.
:::

::: tip Policies made before v0.57.0
A writer policy made with an earlier release has no `s3:GetEncryptionConfiguration` on the
bucket ([#3064](https://github.com/scttfrdmn/cargoship/issues/3064)). That read returns the
bucket's default encryption, bucket configuration with no object data. It matters to a
writer whose config names no KMS key once it has lost its manifest cache: when the watch
path's newest version is stored under a key, the cycle can't show that the default is a
customer managed key, so it is refused, and the refusal says why (see
[Encryption](#encryption)). Naming the key in `s3_config.kms_key_id` ends that too. To
grant the read, regenerate the policy with `ghostship iam-policy … --write-only` and make
it the attached policy, as above: for a writer made with `--mint`, a new default version of
`cargoship-writer-<id>`. Or scuttle the writer, without `--purge-data`, and mint it again
with `ghostship init --mint` into a new `--out` directory, which gives it a new access key.
:::

::: warning Data written from a signed config
An agent running `ghostship run --config-url` writes its backups to `writers/<id>/` at
the **bucket root**. Every fleet in the bucket with a writer of that name shares that
path, so `--purge-data` reports it instead of deleting it. Once you've checked no other
fleet uses the writer name, delete it with
`cargoship scuttle --bucket BUCKET --prefix writers/<id>`.
:::

### Moving a fleet to a new base

Since v0.52.0 `ghostship init`, `sign-config --config-url`, `iam-policy` and
`ghostship run` refuse a fleet base with a `fleet` segment that has another segment after
it, or `*`, `?` or `$`, with exit `2`
([#1610](https://github.com/scttfrdmn/cargoship/issues/1610),
[#1613](https://github.com/scttfrdmn/cargoship/issues/1613)), so an agent on such a base
stops when it restarts on v0.52.0. Move such a fleet before you upgrade its agents.
`ghostship scuttle --purge-data` still takes the old base.

A writer's IAM identity, `cargoship-writer-<id>`, is named by its writer ID alone and is
account-wide: it doesn't depend on the base. So `ghostship init --mint` with a writer ID
that already has one refuses ("already exists"), and `ghostship scuttle <id>` deletes it
whichever base it was made for, including when a bundle for the new base uses it. Pick
one of these two orders.

**Keeping the writer IDs.** A signed-config agent, the one `init`'s bundle runs, keeps its
data at `writers/<id>/` in the bucket root whatever its base
([#958](https://github.com/scttfrdmn/cargoship/issues/958)). Only its config moves, so its
next cycle builds on its last version as before. For each writer:

1. Emit its policy for the new base, with the flags its policy was made with
   (`--kms-key-arn`, `--region`):
   `cargoship ghostship iam-policy s3://BUCKET/NEWBASE --writer-id ID --write-only -o ID-policy.json`.
2. Sign its config for the new base, with its watch paths and `s3_config` unchanged, and
   upload the two objects there:

   ```bash
   cargoship ghostship sign-config ID.yaml --key ./keys/config-signing-private.pem \
     --config-url s3://BUCKET/NEWBASE
   aws s3 cp ID.yaml     s3://BUCKET/NEWBASE/fleet/ID/config.yaml
   aws s3 cp ID.yaml.sig s3://BUCKET/NEWBASE/fleet/ID/config.yaml.sig
   ```

3. Put the new policy in place of the one attached. For a writer made with `--mint`, that
   is a new default version of its managed policy:
   `aws iam create-policy-version --policy-arn arn:aws:iam::ACCOUNT:policy/cargoship/cargoship-writer-ID --policy-document file://ID-policy.json --set-as-default`.
   IAM keeps at most five versions of a policy, so delete its oldest non-default version
   first if it has five. The identity, and the `aws-credentials` in the writer's bundle,
   stay as they are. Until the next step, the agent can't read its old config, so it keeps
   running the config it last adopted and reports a `config_error`.
4. Point the agent at the new base: in the bundle's `compose.yaml`, change the value after
   `--config-url` to `s3://BUCKET/NEWBASE`, keep the `cargoship-state` volume, and run
   `docker compose up -d`. The agent keeps its saved config per control location, so at the
   new base it starts as on a first start, and adopts the config if it verifies.
5. Remove the old base's two config objects:
   `aws s3 rm s3://BUCKET/OLDBASE/fleet/ID/config.yaml` and
   `aws s3 rm s3://BUCKET/OLDBASE/fleet/ID/config.yaml.sig`.

**Don't run `ghostship scuttle ID`** for a writer that keeps its ID: it deletes
`cargoship-writer-ID`, which the moved writer still runs as, and the agent stops backing up.

**With new writer IDs.** For each writer:

1. Provision the new writer under the new base:
   `cargoship ghostship init s3://BUCKET/NEWBASE --writer-id NEWID --public-key ./keys/config-signing-public.pem --out ./NEWID --mint`
   (or without `--mint`, attaching its `iam-policy.json` to a new identity yourself).
2. Give its `config.yaml` the old writer's watch paths, sign it with
   `--config-url s3://BUCKET/NEWBASE`, and upload it to `s3://BUCKET/NEWBASE/fleet/NEWID/`,
   as the bundle's README says.
3. On the box, stop the old agent and start the new one:
   `docker compose -f ./OLDID/compose.yaml down`, then
   `docker compose -f ./NEWID/compose.yaml up -d`. Its data goes to `writers/NEWID/`, so its
   first cycle uploads everything.
4. Revoke the old writer and remove its config:
   `cargoship ghostship scuttle OLDID --purge-data s3://BUCKET/OLDBASE --yes`. Its backups at
   `writers/OLDID/` in the bucket root stay, and can still be restored: the purge reports a
   signed-config agent's data rather than deleting it. `fleet status` and `fleet monitor`
   keep listing `OLDID` with its last heartbeat until you delete them, with
   `cargoship scuttle --bucket BUCKET --prefix writers/OLDID`, once you no longer need them.

**An agent run as `ghostship run SOURCE_DIR S3_URL`** writes under `S3_URL/writers/<id>/`,
so its data prefix moves with the base, and its first cycle at the new base uploads
everything, whether or not it keeps its ID. To keep the ID, emit its policy with
`ghostship iam-policy s3://BUCKET/NEWBASE --writer-id ID --data-under-base`, and the other
flags its policy was made with, put it in place
as in step 3 above, and restart the agent with the new `S3_URL`. Delete the old base's copy
with `cargoship scuttle --bucket BUCKET --prefix OLDBASE/writers/ID` once you no longer need
it, not with `ghostship scuttle`.

## Deployment

The recommended path is the bundle `cargoship ghostship init` emits (see
[Provisioning a writer](#provisioning-a-writer-init) above): it writes a `compose.yaml`
that runs `ghostship run --config-url` in signed-config pull mode, mounts AWS
credentials as a **file** (never env), and keeps a state volume. Deploy it with:

```bash
docker compose -f ./lab-nas-1/compose.yaml up -d
```

The image (`ghcr.io/scttfrdmn/cargoship`) is published for `linux/amd64` and
`linux/arm64`, so Docker picks the right one on QNAP Container Station, Synology
Container Manager and any other Docker host. It runs as the non-root user
`cargoship` (uid 65532, home `/home/cargoship`). Before you start it:

- **Give the agent its credentials file.** `aws-credentials` is written 0600 and
  owned by whoever ran `init`, so the container user can't read it until you run
  `sudo chown 65532:65532 aws-credentials` (keep the mode 0600). Without it the agent
  starts with no credentials and crash-loops on an EC2 IMDS error.
- **Mount each `watch_paths` directory read-only**, at the same path the config
  names. The emitted compose has a commented placeholder for this.
- **Apply `bucket-lifecycle.json`** with `cargoship lifecycle --bucket BUCKET --import
  bucket-lifecycle.json`, which merges it into the bucket's rules (see
  [Lifecycle hygiene](#lifecycle-hygiene-the-agent-never-cleans-up)).

The emitted compose sets `restart: unless-stopped`, and `hostname:` to the writer id
(`_` becomes `-`, since a host name can't contain it). The heartbeat records that
name, so `fleet status` shows it as HOST rather than a container id that changes
on every recreate. It passes `--region` only if you gave `init` one. Without it the agent uses `AWS_REGION` if set, else the bucket's own
region; since v0.46.0 a region that isn't the bucket's is corrected automatically.
Since v0.55.0 it also runs the agent with a read-only root filesystem
(`read_only: true`, with a `tmpfs` at `/tmp`), `cap_drop: [ALL]` and
`no-new-privileges:true`: the agent writes only to the `cargoship-state` volume and
`/tmp`, and runs as a non-root user that needs no capability. These settings assume
the image's own user, `cargoship` (uid 65532), which owns the `cargoship-state`
volume: the agent keeps its config baseline, resume state and manifest cache there,
under `$HOME/.cargoship`, and refuses a pulled config it can't save
([#1419](https://github.com/scttfrdmn/cargoship/issues/1419)). Since v0.58.0 it
also refuses every cycle, before it stores anything, when it can't write its state
directory, `$HOME/.cargoship/state`: each run of an upload takes a lock there
([#3137](https://github.com/scttfrdmn/cargoship/issues/3137)). The cycle is failed
in the heartbeat, so `fleet status` shows the writer `HEALTHY NO` with
`refusing to run upload …` as its last error, and `fleet monitor` alerts on it.
The refusal names the state directory as the agent resolved it, and the uid it runs
as. Don't add
`user: root` under them: root's home is `/root`, on the read-only filesystem, and
with no capability root can't write a directory another user owns either.

A plain `docker run` also works if you manage the config + credentials yourself:
run it as the image's user, mount the signed config's public key and a credentials
file at `/home/cargoship/.aws/credentials`, and a volume or a directory that user
can write at `/home/cargoship/.cargoship`, and invoke
`ghostship run --config-url s3://BUCKET/BASE --public-key … --writer-id …`.
Without a writable `/home/cargoship/.cargoship` the agent backs nothing up: it
doesn't adopt a pulled config it can't save there, and since v0.58.0 a cycle that
can't write its state directory there is refused.

### Running the agent as another user

The compose file `ghostship init` writes doesn't support running the agent as
another user than the image's yet, as the NAS user that owns the data
(`user: "1027:100"`), which a share whose ACLs let only its owner read it needs
([#705](https://github.com/scttfrdmn/cargoship/issues/705)). Adding `user:` to it
isn't enough. Such an agent needs at least these changes to the compose file and the
bundle, which haven't been tested together:

- **`HOME=/home/cargoship` under `environment:`.** The image sets no `HOME`, and has
  no passwd entry for uid 1027, so Docker gives the agent `HOME=/`. It then looks
  for its credentials at `/.aws/credentials`, not at the
  `/home/cargoship/.aws/credentials` the compose file mounts, finds none, and
  crash-loops on an EC2 IMDS error. Its state directory is `/.cargoship/state`, on
  the read-only root filesystem, and not on the `cargoship-state` volume.
- **A directory that uid owns and can write, mounted at
  `/home/cargoship/.cargoship`** in place of the `cargoship-state` volume. Docker
  fills a new named volume from the image's `/home/cargoship/.cargoship`, which uid
  65532 owns, so another uid can't write it. A new directory holds none of the
  volume's manifest cache: the compose file's comment on the volume says what losing
  it costs.
- **`chown 1027:100 aws-credentials`** (keep the mode 0600) in place of
  `chown 65532:65532`. The file is mounted read-only with its owner and mode on the
  host, so only its owner can read it.

## Signed config over S3 (pull mode)

Instead of shipping a config file to every box, the fleet can pull a **signed** config
from S3. The operator signs the config with an ed25519 key; each agent bakes only the
**public** key and refuses any config that doesn't verify — so a tampered or
attacker-substituted config can't tell a box what to back up.

```bash
# once, on the control machine:
cargoship ghostship config-keygen --out ./fleet-keys      # private + public PEM
cargoship ghostship sign-config box.yaml --key ./fleet-keys/config-signing-private.pem \
  --config-url s3://backups/nas                            # binds it to lab-nas-1 there

# upload the config + its signature to the control prefix:
aws s3 cp box.yaml     s3://backups/nas/fleet/lab-nas-1/config.yaml
aws s3 cp box.yaml.sig s3://backups/nas/fleet/lab-nas-1/config.yaml.sig

# on each agent (bake only the public key):
cargoship ghostship run --config-url s3://backups/nas \
  --public-key /etc/cargoship/config-signing-public.pem --writer-id lab-nas-1 --once
```

The config lives under a **control prefix** `BASE/fleet/<id>/`, separate from the
`writers/<id>/` data prefix, and the writer's IAM grants only read there
(`cargoship ghostship iam-policy` emits it). Bump the config's `version` before signing
— each writer reports the version it is running in its heartbeat (`fleet status`), so a
bad rollout is visible fleet-wide, and refuses a changed config under a version it
already adopted. Verification is fail-closed: an unsigned, wrong-key,
or tampered config is refused and nothing is backed up.

**A local `--config` file isn't verified.** Only `--config-url` pulls a signed config,
so only it reads `--public-key` and `--config-baseline-dir`. Since v0.53.0 (#2208),
`ghostship run --config FILE` refuses both with exit `2`, as `SOURCE_DIR S3_URL` does.
It used to accept a key it never checked, so a run looked verified when it wasn't. A
signature is bound to the config's control location (below), and a local file has none
to check. `--strict` is refused with `SOURCE_DIR S3_URL`, which has no config for it to
check. Keep a `--config` file writable only by the agent's owner, or move the writer to
`--config-url`.

**Bound to one writer.** `sign-config --config-url s3://BUCKET/BASE` signs the writer id
(`--writer-id`, else the config's `writer_id`, else its `id`) and the control location
`s3://BUCKET/BASE/fleet/<id>` together with the config bytes. An agent verifies against
its own `--writer-id` and `--config-url`, so a config copied to another writer's control
prefix, another base or another bucket is refused, even though the whole fleet shares
one signing key. `validate-config --public-key` prints what a signature is bound to.
Since v0.58.0 every signature must be bound
([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)). One made before v0.46.0
(format 1) signs the config bytes alone, so it would verify for any writer it was copied
to. The agent refuses it, and the refusal says to re-sign the config with
`cargoship ghostship sign-config --config-url s3://BUCKET/BASE`. `validate-config`
refuses it too, exit `1`, with the same advice, whenever `CONFIG_FILE.sig` (or
`--signature`) exists, with or without `--public-key` or `--baseline`.

**Keep-last-good.** The agent re-pulls and re-verifies the config every cycle and swaps
only if it is a valid signed config. If a refresh fails — S3 unreachable, unsigned, bad
signature, invalid, or refused by one of the checks below — it keeps running the
**last-good** config, keeps backing up, and reports `config_error` in its heartbeat
(visible in `fleet status`) while still reporting the version it is actually running.
Push a fixed, re-signed config and the next cycle adopts it automatically.

**The last-good config survives restarts.** Each adopted config, with its signature, is
saved under `~/.cargoship/fleet-baseline/` (`--config-baseline-dir`; the compose file's
`cargoship-state` volume keeps it). On start, and on every `--once` run, the pulled
config is checked against that saved one exactly as a refresh is. If it is refused, the
agent runs the saved config instead, and `--once` exits non-zero so cron notices. When
there is no saved config to run, a refused pulled config means the agent exits non-zero
and backs nothing up. That is the case on a first start, and when the saved config can't
run any more.

**A config the agent can't save isn't adopted** (since v0.51.0, #1419). Every check
below depends on the saved config, so the agent adopts a pulled config only once it has
saved it. If the baseline directory can't be written (a container user that doesn't own
the state volume, say), the pulled config is refused like any other: the agent keeps
running the config it saved last, reports the refusal in `config_error`, and `--once`
exits non-zero; with none saved it exits non-zero and backs nothing up. The error names
the directory to make writable. Before, the agent adopted the config with a warning, and
with nothing saved every restart was a first start, so a rollback or a scope widening was
adopted unchecked. The same holds for a [pin](#a-watch-path-that-is-a-symbolic-link): a
followed link whose pin can't be saved isn't backed up. A followed directory whose first
pin to itself can't be saved is backed up unpinned, with a warning, as before v0.55.0.

**One agent per writer** (since v0.52.0,
[#1614](https://github.com/scttfrdmn/cargoship/issues/1614)). Two agents for one writer,
such as a cron `--once` beside a daemon, share its saved config, and the one still on an
older config could save it over the newer one the other had adopted, so the next restart
accepted the older version again. So an agent in pull mode holds an exclusive lock on its
writer's baseline for as long as it runs: a `.lock` file next to the saved config, which
the operating system releases when the agent exits, however it exits. A second
`ghostship run --config-url` for the same writer and control prefix, `--once` included,
exits `1` and names the one that holds it, as its lock file records it: the host, the pid
and when it took the lock. A lock file the agent can't write records nothing, so then the
error names no process (an earlier one's record would be stale). The agent opens only a
regular file there with no other name. It refuses to start if it finds a symbolic link
(on Windows, a reparse point), a directory, a named pipe, or a hard link to another
file: remove it, and the next start creates the lock file afresh. Before v0.52.0 a hard
link was opened, and the agent overwrote the other file with its lock record.

```text
Error: another process (pid 4242 on host lab-nas-1, started 2026-12-06T09:00:00Z) holds the lock /home/cargoship/.cargoship/fleet-baseline/3f…a1.lock for writer "lab-nas-1" at s3://my-bucket/nas/fleet/lab-nas-1, so another `ghostship run` for this writer is running. ...
```

A daemon already runs every cycle, so drop the cron entry beside it. Also, an agent never
saves a config over a saved config of a higher version. If one appears (another agent the
lock didn't stop), the save is refused, and the next cycle reloads the saved config and
checks the pulled config against it, running the saved config's version if the pulled
one is refused. Since v0.54.0
([#2408](https://github.com/scttfrdmn/cargoship/issues/2408)), it doesn't save another
config over a saved one of the same version either. A version names one config (below).
But the agent checks the
pulled config only against the config it runs, which may be older. Those saves are refused the same way,
and the same-version error names both SHA-256 digests. Before, such a config replaced the
saved one and was adopted. That let a config edited without a version bump, or a replayed
one, past the one-config-per-version check. These checks apply only over a
saved config that verifies against the trusted key, so after a key rotation the config
signed with the new key replaces it. The scope check is not among them. A pulled config of a
higher version that widens scope is judged against the config the agent runs, not against
a newer one that another agent saved and this one hasn't loaded. That is one more reason
to run one agent per writer. Each of these checks reads the saved config and then replaces
it, two steps, so it is the lock that keeps another agent's save out from between them;
without the lock it only narrows the window. An agent that can't create the lock file,
because it can't write the baseline directory, warns and runs without it: it can't save a
config there either, so it adopts none (see above).

::: warning Keep the baseline directory on a local disk
The lock is only as good as the file system's locking. On an NFS or SMB share, a lock
taken on one host may not stop an agent on another, so two hosts sharing one baseline
directory through `--config-baseline-dir` aren't kept from running as one writer, and the
version check above doesn't make up for it: two agents saving at the same moment can still
replace a newer saved config. Give each host its own local baseline directory (the compose
file's `cargoship-state` volume is local).
:::

**A saved config that can't run still guards.** A saved config can stop being runnable
after the writer adopted it: it has an unknown key and the agent now runs `--strict`, a
validation rule added in an upgrade rejects it, or it was signed by a key you have since
rotated. The agent warns that it can't run and names the saved file. It still checks
every pulled config against the saved config's version and scope
([#1337](https://github.com/scttfrdmn/cargoship/issues/1337)). Before v0.47.0 such a
config was ignored, and an older or wider pulled config was adopted as on a first start.

**A saved config that can't be read refuses the pulled config.** If the baseline file is
damaged, unreadable or holds another writer's config, the agent can't check the pulled
config against anything. It refuses it, exits non-zero, and names the file. To start
over, remove that file once you trust what the control prefix holds: the next start
adopts the pulled config, as a first start does.

Three checks apply against the last-good config:

- **No rollback.** A config whose `version` is lower than the one adopted is refused, so
  an older signed config replayed into the control prefix can't take effect.
- **One config per version.** A config with the same `version` as the one adopted but
  different bytes is refused (v0.47.0, #1337). So a change can't be published without a
  version bump, and another config signed earlier under that number can't be replayed.
  The error names the SHA-256 of both, as `shasum -a 256 box.yaml` prints it. Re-signing
  the same bytes, with a rotated key, is not a change. An
  unversioned config counts as version 0, so to change one, give it `version: 1`.
  `sign-config` warns when it signs an unversioned config, but still signs it.
- **No silent scope-widening** (below).

::: warning A signature proves who wrote a config, not that it's current
The checks above stop a config the writer has already passed. They can't stop one it
hasn't seen yet: a signed config carries no time, so anyone who can write the control
prefix can withhold a newer config, or hold the agent on an older signed version above
the one it adopted. The agent runs what it verified and reports no `config_error`. Spot
it with `cargoship fleet status`: a writer whose CONFIG column (`config_version` in `--json`) is behind the version
you published is being held back. Keep write access to the control prefix to the
operator. Signed freshness is [#1712](https://github.com/scttfrdmn/cargoship/issues/1712).
:::

**Check a change before you deploy it.** `cargoship ghostship validate-config new.yaml
--baseline deployed.yaml` applies all three checks against the config the writer runs.
It exits `1` with an `ERROR:` line for each of the following, naming both versions or
both SHA-256 digests:

- a `version` below the baseline's;
- a different config under the baseline's `version`;
- a signature in format 1, the old, unbound format, which every agent refuses. This is
  checked when `new.yaml.sig` (or `--signature`) exists, with or without `--baseline`.

A widening prints `WIDENS-SCOPE:` lines instead, since `allow_scope_expansion: true`
permits it; `--strict` fails on those too. So does the `WARN: s3_config.kms_key_id:`
line of a move to a new KMS key that `trust_manifest_keys` doesn't cover (see
[Moving a fleet to a new KMS key](#moving-a-fleet-to-a-new-kms-key)), which the agent
adopts and every cycle of then refuses.

**No silent scope-widening.** A signature proves the operator authored a config, but a
pulled config that *widens* what the writer reads — adds/broadens a watch path, flips
`recursive` on, adds includes, or removes excludes — is refused unless it also sets
`allow_scope_expansion: true`
(itself inside the signed bytes). Without that explicit opt-in the daemon keeps the
last-good config and reports `config_error`. Set `allow_scope_expansion: true` on the
rollout that legitimately widens scope. `validate-config --baseline` (above) prints a
`WIDENS-SCOPE:` line for each widening before you deploy. A writer that adopts such a
config logs each widening as a warning, `adopted config that widens scope
(allow_scope_expansion=true)`, whether it adopts it on a refresh or when it starts (so a
`--once` run under cron logs it too, since v0.51.0).

**No silently ignored keys.** A key no config field reads, such as `exclude_pattern`
where `exclude_patterns` was meant, would be ignored, and the files it meant to exclude
backed up. `validate-config` warns about each one by its path and line (`--strict`
fails), and `sign-config` refuses to sign a config that has one. An agent running a
config signed before v0.47.0 that has one warns about it on every start; with
`ghostship run --strict` it refuses the config instead. `include_patterns`, `min_age`
and `recursive` on a watch path are handled the same way, because the agent doesn't
implement them (see the [`watch_paths` reference](#watch-paths-reference)).

### The signing key

- **`config-keygen` never overwrites** an existing key file, so it can't replace a
  fleet's key by accident.
- **Rotating the key** means generating a new pair (into a new directory),
  re-signing every config with the new private key, and baking the new public key
  into every agent's bundle (`config-signing-public.pem` and the `--public-key`
  mount). Do it in that order:
  1. Re-sign each config at the version the writer runs, or above, and publish it.
     An agent still on the old key can't verify it, so it keeps running its
     last-good config and reports `config_error`.
  2. Redeploy each agent with the new public key. At startup it verifies the
     re-signed config and adopts it. Its saved config, signed with the old key, can't
     run, but it still guards: the re-signed config is refused if it is a rollback or
     a widening of the saved one. Once adopted, the re-signed config replaces it.

  An agent redeployed before its config is re-signed exits at startup: it can't
  verify the published config, and its saved one can't run either ("so there is
  none to fall back to"). Under a restart policy it keeps restarting, backing up
  nothing, until the re-signed config is published.
- **Losing the private key** freezes configuration: agents keep running their
  last-good config, but you can't sign a change until you rotate.

## Security

- Runs as a non-root user; data and AWS credentials are mounted read-only.
- Outbound HTTPS to S3 only; an agent opens no listening port.
- Config is pulled read-only and signature-verified (see above); the writer cannot write
  its own control prefix.
- Optional KMS encryption under a fleet key (see [Encryption](#encryption)).

### Encryption

Fleet data is encrypted under a customer-managed KMS key only when the config names one:

```yaml
format_floor: v0.58
encrypt_manifest: true      # optional; needs kms_key_id
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd
```

- `s3_config.kms_key_id` stores every data object and manifest SSE-KMS under that key,
  like `cargoship sync --kms-key-id`. Without it, objects get the bucket's default
  encryption. `ghostship run --kms-key-id` sets the same for a flag-mode agent; when both
  are given they must agree.
- The agent host's CargoShip config file (`~/.cargoship.yaml`) applies too, as for
  `upload` and `sync` ([#1459](https://github.com/scttfrdmn/cargoship/issues/1459)).
  Its `storage.kms_key_id` is the key when neither `--kms-key-id` nor `s3_config.kms_key_id`
  names one. Its `security.require_encryption: true` refuses a run with no key from any of
  the three, exit `2`, before anything is written. A pulled config that would leave the run
  without a key is refused, and the agent keeps its last-good config.
- `encrypt_manifest: true` also envelope-encrypts each manifest (like
  `--encrypt-manifest`) and packs every file into chunks, so no object key or manifest
  readable without the key names a file. Turned on for a dataset whose versions store
  each file as its own object, it packs the next cycle's version into chunks, so the
  dataset mixes the two modes, and from then on `dataset prune` refuses the dataset.
  Since v0.52.0 ([#1854](https://github.com/scttfrdmn/cargoship/issues/1854)) that
  cycle logs it at WARN (`msg="transfer mode"`) and puts it in the source's heartbeat
  `warning`, as does a failed cycle whose manifest may still be stored. Turned on for
  a dataset whose versions are packed into chunks, for a cycle that records only
  deletions, or for a cycle whose version is a full version that continues the dataset
  (as after an expired manifest cache entry that couldn't be re-validated), it mixes no
  modes, but `dataset prune` refuses the dataset from then on all the same. Since v0.52.0 ([#1888](https://github.com/scttfrdmn/cargoship/issues/1888))
  that cycle warns of it the same way.
- A pulled config that drops `kms_key_id` or `encrypt_manifest` is refused unless it sets
  `allow_scope_expansion: true`, like a scope widening. So is one that moves `kms_key_id`
  from a customer managed key to the AWS managed key `alias/aws/s3` (or its alias ARN),
  since v0.56.0 ([#2884](https://github.com/scttfrdmn/cargoship/issues/2884)): every
  principal in the account may use that key through S3, so data stored under it can be
  read with `s3:GetObject` alone. Before, the move was taken as a key rotation.
  `validate-config --baseline` reports each of these as `WIDENS-SCOPE`. The writer also
  refuses a config that names `alias/aws/s3` after one that named no key, when it stored
  under its own `--kms-key-id` or the config file's `storage.kms_key_id`; `validate-config`
  can't see that key, so it doesn't report this one.
- Since v0.52.0 a cycle doesn't write the next version of an encrypted dataset with
  weaker encryption than that dataset's newest version, as `cargoship sync` doesn't
  ([#1641](https://github.com/scttfrdmn/cargoship/issues/1641)). That covers a config
  accepted with `allow_scope_expansion: true`, one signed before that check, and a
  flag-mode agent run without `--kms-key-id` or `--encrypt-manifest`. It also covers the
  full version a write-only writer uploads when its expired manifest cache entry can't be
  re-validated, which continues the same dataset. The cycle fails each interval, with the error in the
  heartbeat, until the setting is back. Before v0.52.0 the cycle wrote a version with a
  plaintext manifest listing the changed files, or its data under the bucket's default
  encryption. Since v0.56.0 ([#2936](https://github.com/scttfrdmn/cargoship/issues/2936))
  a cycle refuses, the same way, a key moved to the AWS managed key `alias/aws/s3` (or its
  alias ARN) over a version whose data is under another key. Before, it stored the
  version under `aws/s3`, which every principal in the account may use through S3, even
  on a first start, with no saved config to check the move against.
  Since v0.57.0 ([#3001](https://github.com/scttfrdmn/cargoship/issues/3001)) a writer
  that can't read every manifest under its prefix checks the prefix before a cycle starts
  a new dataset because its manifest cache has no entry for the watch path, as after its
  state volume, which holds the config baseline too, is replaced. Before, the cycle
  stored the new dataset under the config's weaker encryption, so an older signed config
  served again to an agent with a fresh state volume weakened the dataset. The check runs
  when the config names no key, `alias/aws/s3`, or no `encrypt_manifest`. It takes the
  uploads under the prefix newest first, and reads their plaintext manifests, as a
  write-only role may since v0.51.0. It refuses only for what it can show:
  - An encrypted manifest doesn't show which watch path it belongs to, but only a customer
    managed key with `encrypt_manifest` seals one. One stored after every version of the
    watch path the writer can read refuses the cycle, which names it and the key S3
    reports. That includes another watch path's encrypted versions, and a new watch path's
    first cycle: set `drop_encryption: true` on a watch path that is meant to be weaker.
  - The watch path's newest version, stored after every encrypted manifest, is judged by
    the encryption its manifest records, as the version a cycle builds on is. A move from
    its key to `alias/aws/s3`, or to no key, is refused. A version already stored with the
    config's setting, as a `drop_encryption` cycle stores one, isn't, so a deliberate move
    stays made.
  - A config with no key stores its data under the bucket's default encryption. That
    clears a version under a key only when the writer can show that the default is a
    customer managed key: an alias outside `alias/aws/`, or the key the version is stored
    under. Another key ARN shows neither, since only KMS tells the ARN of `aws/s3` from a
    customer managed key's. A writer policy made before v0.57.0 doesn't grant the read of
    the default (`s3:GetEncryptionConfiguration`), so the cycle is refused, and the refusal
    says so. Give the writer the policy `ghostship iam-policy --write-only` emits now
    ([#3064](https://github.com/scttfrdmn/cargoship/issues/3064)), or name the key in
    `s3_config.kms_key_id`.
  - A plaintext manifest the writer can't read, under a key its role doesn't name, shows
    neither its watch path nor how it is stored: the key ARN a HEAD reports is no proof of
    a customer managed key. The cycle goes ahead, and its heartbeat warning gives the
    count, and names each layout of the prefix S3 refused it the listing of.
  - A writer may find no version of the watch path, and no encrypted manifest, while S3
    refuses it the listing of a layout of its prefix or the read of a manifest
    ([#3062](https://github.com/scttfrdmn/cargoship/issues/3062)). Its role may not list
    all of its prefix (only a hand-written policy can't), or may read none of the watch
    path's manifests (a policy made before v0.51.0, or one that doesn't name their key).
    Then the versions it can't see may be the watch path's. A manifest of another watch
    path that it reads shows nothing of this one's, and a layout it may not list may hold
    them though the other shows none. With a config that names `alias/aws/s3`, its cycle
    is refused, and the refusal names what S3 refused and the permission its role lacks.
    That includes the watch path's first cycle, which such a writer can't tell from one
    after its cache was lost. Give the role the policy `ghostship iam-policy --write-only`
    prints, or set `drop_encryption: true` if a new dataset beside a stronger one is
    acceptable. With no key, or no `encrypt_manifest`, the cycle goes ahead, and the
    heartbeat warning, which `fleet status` shows, says it couldn't check any version of
    the watch path, and why.
  - The watch path's newest version is judged by what its manifest records only when that
    manifest is stored as CargoShip stores one, as a restore judges it. One that records a
    KMS key but is stored outside KMS, or records an encrypted manifest when none is
    stored, refuses the cycle. The refusal says how to tell whether the manifest is
    genuine. If it isn't, don't just remove it: it may have taken the place of its upload's
    encrypted manifest, and without either, the next cycle judges an older, maybe weaker,
    version. `aws s3api list-object-versions` on the upload's prefix shows what it
    replaced. Put that back first, by removing the delete marker over the encrypted
    manifest, then remove the plaintext one by its version; the refusal gives both
    commands. The next cycle then judges the prefix again. With nothing to put back, as in
    a bucket that keeps no object versions, leave it, and the cycle stays refused. Set
    `drop_encryption: true` only if the manifest is genuine, or if you accept a new dataset
    under the config's encryption beside that upload. Don't store it again under a KMS key:
    a manifest stored that way passes the check, whoever wrote it. Another watch path's
    manifest stored that way doesn't refuse the cycle, and the heartbeat warning names it.
  - A check that fails, such as a HEAD that times out, refuses the cycle. The next cycle
    checks again, and `drop_encryption: true` is the way past.

  Nothing authenticates a plaintext manifest, though. One stored under `alias/aws/s3` that
  records that key, or one that records no key, is what a `drop_encryption` version looks
  like. Anyone who may write under the writer's prefix can store one, and so can anyone
  holding the writer's own credentials. So the check doesn't stop someone with those
  credentials who also gets an older signed config served again. A manifest they plant for
  the watch path, stored after its encrypted versions, clears the weaker config.

  Nor can the check tell an encrypted manifest stored again outside CargoShip from a
  newer version. CargoShip doesn't store one again once its upload is done: `dataset
  prune` and `balance` refuse an encrypted upload, and compaction rewrites plaintext
  manifests only. But a copy in place (`aws s3 cp` or `sync`, S3 Batch Operations, or
  replication) gives it a new LastModified. After a `drop_encryption` move, it then
  outranks the dropped version, and a cycle after a lost manifest cache is refused,
  naming that upload. This fails closed: nothing is stored weaker. Without decrypting the
  manifest, only its upload ID's date shows that it is older, to the day and by the
  writer's clock. If you know the copy is yours, set `drop_encryption: true` again.

  `ghostship validate-config` warns of `kms_key_id: alias/aws/s3` on its own, and fails on
  it with `encrypt_manifest: true`, which can't seal a manifest under that key.

  To drop the encryption on purpose, set `drop_encryption: true` on the watch path and
  re-sign the config (`--drop-encryption` in flag mode). The next cycle starts a new
  dataset with a full version. It doesn't build on the encrypted dataset, which stays as
  it is, and the heartbeat warns once, naming it. The key acts only on a cycle that would
  weaken a dataset's encryption, so you can remove it once the new dataset exists. A pulled config that drops `kms_key_id` or `encrypt_manifest`
  still needs `allow_scope_expansion: true` to be adopted. `drop_encryption` is the one
  way past the refusal. `cargoship sync --force` isn't: a write-only writer can't read
  the encrypted manifests it leaves, so it stays on its cache and is refused again, and
  for a writer that can read them it adds a plaintext full version to the encrypted
  dataset.
- The heartbeat (`writers/<id>/status.json`) is stored SSE-KMS under the same key. The
  writer policy's `kms:GenerateDataKey` on that key covers it. Reading heartbeats
  (`fleet status`, `fleet monitor`, the dashboard) needs `kms:Decrypt` on the key; a
  heartbeat the control side can't read is reported as an error, not skipped.

`s3_config.storage_class` is likewise the default storage class for every watch path; a
watch path's own `storage_class` overrides it. With neither, the class is `--storage-class`,
else the agent host's `storage.default_storage_class`, else `STANDARD`. Before v0.51.0 the
host's `storage.default_storage_class` was ignored.

### Moving a fleet to a new KMS key

Since v0.54.0 a cycle builds only on versions sealed under its own key, the config's
`s3_config.kms_key_id`, or under a key it is told to trust
([#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). With `encrypt_manifest:
true`, a config that moves `kms_key_id` to a new key leaves the writer's chain sealed under
the old one. Each cycle then refuses to build on it, stores nothing, and puts the refusal in
the source's `last_error`. The same holds for a config that turns on `encrypt_manifest`
with a new `kms_key_id` over plaintext versions whose data is under the old key. To avoid
that, list the old key in the same signed config, in `trust_manifest_keys`
([#2416](https://github.com/scttfrdmn/cargoship/issues/2416)). Since v0.55.0,
`validate-config new.yaml --baseline deployed.yaml` warns of a config that moves the key
with `encrypt_manifest` and doesn't list the baseline's key, naming it, so `--strict`
fails on it before you sign
([#2612](https://github.com/scttfrdmn/cargoship/issues/2612)). Before, it printed
`OK: config is valid`, and the refusals came from the cycles' `last_error` after the
rollout. A move from or to an alias gets a `NOTE:` line instead, since the configs don't
show which key an alias names: list the key ARN the baseline's alias named, unless it is
the new key.

```yaml
format_floor: v0.58
version: 8                  # bumped, as on every change
encrypt_manifest: true
trust_manifest_keys:        # the fleet's key before this config
  - arn:aws:kms:us-west-2:123456789012:key/OLD-KEY-ID
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/NEW-KEY-ID
```

1. Let the writer's role use the new key. While its cycles read versions sealed under the
   old key, it still needs `kms:Decrypt` on that one.
2. Sign the config with the new `kms_key_id` and the old key in `trust_manifest_keys`, and
   publish it. The next cycle builds on the chain sealed under the old key, and seals its
   own version under the new one. It logs the version it trusted ("trusted on request"),
   and its heartbeat carries that as the source's `note`.
3. Keep the old key listed. Each cycle checks the chain it builds on again, so every cycle
   needs the old key while a version sealed under it is in that chain. That is every
   cycle, until a full version under the new key exists. A config that drops the key
   sooner is adopted, and its cycles are refused again.
4. Store that full version once, where the agent runs: run the `cargoship sync --force`
   command a refused cycle's error names in full (`docker compose exec ghostship cargoship
   sync …` for a bundle from `ghostship init`). It keeps what the cycle stores with: the
   watch path's excludes, the new key and `--encrypt-manifest`, the region and storage
   class, and the writer's `--project`, so the upload counts against its budget. The
   refusal's account of the key points at that command. Then sign a config without
   `trust_manifest_keys`. Its cycles build on the full version.

A move to another key before that full version exists leaves versions sealed under both
older keys in the chain, so list both until it does. If the old key may be compromised,
don't list it: whoever holds it could seal a version that the cycles then build on. Store
the full version under the new key first, and let the cycles be refused until it exists.

**Then the operator's prune.** `dataset prune` doesn't yet prune a dataset with encrypted
manifests, so a fleet with `encrypt_manifest: true` has no prune step here. A fleet without
it stores plaintext manifests under SSE-KMS, and after a move of `kms_key_id` its cycles
store incremental versions under the new key. Since v0.55.0 the first `dataset prune` from
the control machine after the move that compacts a version stored under the new key is
refused, with nothing changed, until you vouch for the new key
([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)): pass `--kms-key-id NEW`
once, unless the operator's `storage.kms_key_id` or the bucket's default encryption names
it. After a `sync --force` full version under the new key, a prune that deletes the data
under the old key is refused instead until `--trust-manifest-key NEW`, which
`--kms-key-id` doesn't stand in for
([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)). Vouch only once
`cargoship dataset versions` shows that the upload ID the refusal names was stored after
you rolled the config out: a version planted under the writer's prefix could otherwise
have the prune store a compaction under the planter's key, or delete the writer's data.
If it wasn't, find out who stored it, by CloudTrail data events
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)). See
[After a change of key, then prune](/guides/features/encryption#prune-after-a-change-of-key).

With an alias as `kms_key_id`, re-pointing the alias moves the fleet to a new key without
a new config. Before you re-point it, sign a config that lists the alias's current target
ARN in `trust_manifest_keys` (`aws kms describe-key --key-id ALIAS` shows it). Listing the
writer's current key is harmless. A cycle trusts it without the entry, except, below a
version sealed over plaintext ones, for data under it that S3 dates after a manifest
recording an alias the writer can't resolve. A refused cycle then names that key, and the
entry is what gets past the refusal.

`trust_manifest_keys` takes key ARNs or key IDs. An alias is refused: it names whichever key
it points at now, which after the move is the new one. `validate-config` and `sign-config`
refuse a config with an alias, or with an entry that isn't a key ARN or key ID. An agent
refuses such a pulled config too, and keeps running its last-good one. `validate-config`
warns of an entry that is the config's own `kms_key_id`. Keep that entry when a refused cycle
names it; after a move, list the key before the move too, the one a refused cycle names.
With `SOURCE_DIR S3_URL`, `ghostship run --trust-manifest-key OLD_KEY_ARN` does the same, on
each run. With a config, `ghostship run` refuses the flag
(exit `2`): the config's list is the one the cycles trust, so a flag on the agent's host
can't widen it. A minted write-only writer can't read its encrypted
manifests, so it builds on its manifest cache and isn't refused after a move. The list
changes nothing for it. Reading a version built across the move needs the keys trusted too:
see [key rotation](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under).

## Monitoring

Each backup cycle writes a heartbeat to `writers/<id>/status.json`, SSE-KMS under the
fleet key when the config names one. Read the fleet from the control side (read-only — no
agent identity needed, but `kms:Decrypt` on the fleet key for a KMS fleet). For
signed-config agents, point the commands at the bucket root:

```bash
cargoship fleet status  s3://my-bucket                # last check-in and health, per writer
cargoship fleet status  s3://my-bucket --json         # also delta_source
cargoship fleet monitor s3://my-bucket --once         # alert on stale, unhealthy or warned writers, or none
```

The table shows each writer's host, its instance (`INSTANCE`, the start of the id an agent
draws each time it starts; `--json` has the whole `instance_id`), the cargoship release it
runs (`VERSION`), the config version it runs (`CONFIG`, `-` when it has no versioned config),
age, health, source count, the unfinished uploads its failed cycles left (`UNFINISHED`), the
failed cycles' resume states it holds (`HELD`), and last error. `UNFINISHED` and `HELD` are `-`
for an agent before v0.52.0, which doesn't report them (see
[What a failed cycle leaves](#what-a-failed-cycle-leaves)). Upgrade any agent whose `VERSION` is behind before
you re-sign its config with a newer release. A writer whose last config pull was refused
(`config_error`) is `HEALTHY NO`, with the refusal as its last error, as `fleet monitor`
alerts on it ([#1613](https://github.com/scttfrdmn/cargoship/issues/1613)). A source that
failed without leaving an error shows as `source PATH failed`. The table, the dashboard and
`fleet monitor`'s alerts show what a writer wrote with the characters that don't print,
such as a terminal escape, dropped; `--json` has it as written. Where each
cycle's delta came from (`delta_source`) is only in `--json`. So is each source's `head_upload_id`, the
version its next cycle builds on. A cycle that worked around a problem without failing
leaves a `warning`, which the table shows as the last error (`warning: …`) while the writer
stays healthy (amber), and which `fleet monitor` alerts on (see
[below](#what-fleet-monitor-alerts-on)): the version the cache names was deleted, so the cycle
uploaded a full version, or the agent couldn't list its own prefix to check
([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)). Since v0.52.0 a writer that
can't read its manifests also warns when a cycle starts a new dataset of a watch path. It
does that when its manifest cache has no entry for the path, or none it can read the
dataset from, or it runs with `--no-manifest-cache`
([#1939](https://github.com/scttfrdmn/cargoship/issues/1939)). That is right on the path's
first cycle, but after one the cycle forks the path's dataset. A writer that can't list its
prefix can't tell the two apart, so it warns on a first cycle too, and says to give its role
the policy `cargoship ghostship iam-policy --write-only` prints. Since v0.52.0 any writer
also warns when a cycle starts a new dataset of a watch path that a stored dataset records
under another spelling but for case, on a volume that compares names without case, where
the two are one directory ([#1973](https://github.com/scttfrdmn/cargoship/issues/1973)).
The warning names the spelling to give the `watch_paths` path. A writer that can't read
its manifests finds that dataset in its manifest cache. Since v0.53.0 a cycle that left out
files that vanished, were replaced or changed while it read them warns too: it stored and
recorded every other file, its source stays `ok: true` and the writer healthy (amber, not
red), and the warning names the files, which the next cycle stores as they are then
([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)). The agent logs it at warn
(`files left out`), and `--once` exits `1`. A cycle that leaves out more than
`max_delete_percent` (50% by default) of the watch path's files fails, as one whose share
was unmounted while it read it would otherwise record that as a backup. A file that changed
during each upload of it may leave the object one of those uploads stored under the cycle's
upload, which no manifest names (before v0.54.0 only the last upload's was found,
[#2311](https://github.com/scttfrdmn/cargoship/issues/2311)); the writer's role can't delete it, so the agent names it on
stderr and the budget counts it until you remove it from an operator role, as
[The object of a file left out](/reference/recovery#the-object-of-a-file-left-out) says. See
[What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload). The
`warning` is the latest cycle's. Since v0.52.0 a failed cycle clears the one a cycle before it left, and leaves only
the transfer-mode warning of a version it may have stored
([#1889](https://github.com/scttfrdmn/cargoship/issues/1889)).

Since v0.52.0 a cycle can also leave a `note`: a standing condition to know of that needs
no action now. A note never makes a writer `HEALTHY NO`, and `fleet monitor` logs it at
info, never warning or alerting on it. The table shows a source's note as the last error
(`note: …`) only when the writer has no error or warning; `--json` keeps a source's `note`
beside its `warning`. A failed cycle clears it, as it clears the warning. An agent before
v0.52.0 writes none, and its heartbeat reads as one with no note. Two kinds are written.
The first says what the cycle's check of the chain it builds on accepted without proving
it: a version sealed under a key the config lists in `trust_manifest_keys` ("trusted on
request (the config's trust_manifest_keys lists KEY)"), or, with `SOURCE_DIR S3_URL`, that
you passed to `ghostship run --trust-manifest-key`, or a manifest too old to show whether it was replaced
([#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). The agent logs it at info
too. A version sealed under any other key than the fleet's `kms_key_id` isn't a note: the
cycle refuses to build on it and fails, with the refusal as its `last_error`. After the
fleet moves to a new key, that is each cycle while a version sealed under the old key is
in the chain, unless the config lists the old key in `trust_manifest_keys`
([moving a fleet to a new KMS key](#moving-a-fleet-to-a-new-kms-key)). The second is about the manifest cache. Every manifest cache entry written before
v0.52.0 records no chain of the versions its dataset runs through. A writer that can read its manifests reads the chain
once, on its first cycle after the upgrade, and records it. A writer that can't, such as
one with the write-only role, notes on every cycle that a version the chain runs through
but the dataset reads no file from, deleted with `cargoship delete --allow-dependents`,
isn't seen ([#2012](https://github.com/scttfrdmn/cargoship/issues/2012)). The note gives
the date the entry expires, after which the next cycle uploads a full version in the same
dataset, which records a chain. Nothing needs doing unless such a version is deleted before
then. If one is, remove the entry with the `docker compose exec ghostship rm …` command the
note names; the next cycle uploads a full version of a new dataset. A `cargoship sync
--force` uploads a full version, but the writer's cycles don't build on it: they stay on
its cache entry. See
[Sync](/guides/sync).

Given a prefix below the bucket root,
`fleet status` that finds no writers says to try the bucket root, where signed-config agents
report (on stderr with `--json`). A heartbeat that exists but
can't be read, usually for lack of `kms:Decrypt`, is reported after the others, and
`fleet status` exits 1. `fleet monitor` fails that pass and alerts on the writer, which it
can't check, so the writer could stop unnoticed. It alerts too on a pass whose listing of
the writers fails, such as for lack of `s3:ListBucket`, and that pass still checks the
budgets. An alert names the permission only when AWS refused the request (`AccessDenied`);
for a throttled request, a server error or a network fault it names the error instead.
Each pass logs `fleet check complete` with how many writers it found, and how many
were stale, unhealthy, unreadable and warned. Before v0.54.0 `fleet monitor` run as a daemon only
logged both cases, every pass, and sent no alert
([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)).

A writer's age is from the earlier of the heartbeat's `updated_at`, on the writer's clock,
and when S3 stored it, on S3's, so a writer whose clock runs ahead can't look fresh after
it stops. A writer whose clock ran more than 5 minutes ahead of S3's is `HEALTHY NO`, with
the skew as its last error; `--json` has `stored_at`, when S3 stored the heartbeat.

A writer that hasn't checked in for longer than `--threshold` (default `2h`), or for
twice the cycle its heartbeat reports when that is longer, is **stale**, as `fleet
monitor` judges it. `fleet status` shows it `HEALTHY NO (stale)`, whatever its last
heartbeat says, and `--json` has `"stale": true` for it (`false` for a writer that
checked in on time). The dashboard's fleet view judges it against the default
threshold. Before v0.53.0 a writer whose last heartbeat was 30 days old showed
`HEALTHY yes` while `fleet monitor` alerted on it as stale
([#2207](https://github.com/scttfrdmn/cargoship/issues/2207)).

A writer with objects under `writers/<id>/` but no usable heartbeat (no `status.json`, or
one that doesn't parse or names another writer) is listed after the others as `HEALTHY NO`,
with the reason, how old its newest object is, and whether it has finished a backup. In
`--json` it has `"heartbeat": "missing"`, `"unparseable"`, or `"wrong_writer_id"` with
`heartbeat_writer_id`, the writer it names
([#1592](https://github.com/scttfrdmn/cargoship/issues/1592)); `last_activity` and
`completed_backup`; and no `updated_at`, which it used to report as `0001-01-01`. These
rows don't change `fleet status`'s exit code. `fleet monitor` counts such a writer as
stale and alerts on it, with one grace case: an agent writes its first heartbeat when its
first backup ends, so a **new writer** with no heartbeat and no completed backup is "in its
first backup", not stale, while its newest object is younger than `--threshold`. If its
uploads stop for longer than that, it is stale. A first backup interrupted by a restart
can't resume, so the agent starts it over under a new upload; a reboot and a container
update give two of those, beside the upload in progress. Since v0.52.0 a writer with
**four or more** uploads that have objects and no final manifest (three restarts) is
stale whatever their age, and the reason says the agent may be crash-looping
([#1614](https://github.com/scttfrdmn/cargoship/issues/1614)). A writer that has never written anything
has no `writers/<id>/` prefix, so the control side can't see it at all.

A writer's id is the one its key names. A key under `writers/` whose id no agent can have
(one outside the [writer id rules](#how-it-works), such as one with a newline or a
terminal escape) was written by a principal that can write outside its own writer prefix,
not by an agent. Since v0.54.0 such an id is listed as `HEALTHY NO`, with the id made
printable and why it isn't valid, and its heartbeat isn't used. In `--json` it has
`"heartbeat": "invalid_writer_id"` and `invalid_writer_id`, the reason. `fleet monitor`
counts it as stale and alerts on it. Before, the id was shown and alerted on as it was, so
a newline in it split the `fleet status` row and added a header to the alert email's
`Subject:` ([#2305](https://github.com/scttfrdmn/cargoship/issues/2305)). The Slack
alert's `Project` field is made printable the same way since v0.54.0
([#2352](https://github.com/scttfrdmn/cargoship/issues/2352)).

A writer that checks in on time can still be failing, so `fleet monitor` checks a fresh
heartbeat too. It alerts on the writer as **unhealthy** when it reports a `config_error`
(its last config pull was refused, so it runs the last config it adopted), when a source
has had no successful backup for longer than `--threshold` or has none recorded (an agent
records successes only since it started), when it lists no sources, or when its clock ran
more than 5 minutes ahead of S3's. A source that failed its last cycle but succeeded within
`--threshold` is logged as degraded, not alerted on.

Run as a daemon (without `--once`), `fleet monitor` also remembers the `instance_id` each
writer's heartbeat carries ([#1613](https://github.com/scttfrdmn/cargoship/issues/1613)).
An agent draws a new one each time it starts, so a new id is logged as a restart. An id
that comes back after another one means two agents are running as one writer, taking turns
writing its heartbeat: one bundle deployed on two boxes, which the compose file gives the
same host name. Either one keeps the writer looking fresh, so the writer is alerted on as
unhealthy. It stays unhealthy, and alerted on, until `--threshold` has passed since an id
last came back, because a pass that sees the same agent twice in a row says nothing about
whether the other one stopped. Compare the `INSTANCE` column of successive `fleet status`
runs to check by hand.

The check depends on when the monitor samples. A pass sees only the heartbeat that is
there when it reads it, so the monitor must read one agent's heartbeat, then the other's,
then the first's again. Two agents that write at nearly the same time, or a monitor that
checks much less often than they cycle, can go unnoticed for a long time: an alert means
two agents, but no alert doesn't mean one. `fleet monitor --interval` is `1m` or more; a
shorter one is raised to `1m`, with a warning. A `--once` pass doesn't repeat, so it
refuses `--interval`, exit 2 ([#2316](https://github.com/scttfrdmn/cargoship/issues/2316)).

A pass that finds **no writer at all** fails and alerts too: the URL is usually wrong.
Given a prefix below the bucket root, it prints the bucket-root URL, where signed-config
agents report. Pass `--allow-empty` for a fleet whose agents haven't reported yet.

### What fleet monitor alerts on

Each condition alerts at most once per cooldown window (24 hours) for each writer, or for
the fleet. A pass where the listing works cuts the window of "Listing failed" to 1 hour
from its last alert, and a pass where the budget check works does the same for "Budget
check failed". So a failure after a recovery alerts within the hour, and one that fails
on alternate passes alerts at most hourly:

| Condition | When |
|---|---|
| Stale | The writer hasn't checked in within `--threshold`, or twice its cycle when that is longer; or it has data but no usable heartbeat, and isn't a new writer in its first backup. `fleet status` shows it `HEALTHY NO (stale)` or `HEALTHY NO`. |
| Unhealthy | It checks in on time, but reports a `config_error`, a source with no successful backup within `--threshold`, no sources, or a clock ahead of S3's; or, without `--once`, two agents run as it. `fleet status` shows it `HEALTHY NO`. |
| Warned | It checks in and isn't unhealthy, but a source's last cycle warned: amber, `HEALTHY yes` with `warning: …` in `fleet status`. A busy share whose files change while a cycle reads them produces this one, as a cycle that left files out. Before v0.54.0 the monitor only logged it ([#2327](https://github.com/scttfrdmn/cargoship/issues/2327)). |
| Unreadable | Its heartbeat exists, but the monitor can't read it: no `s3:GetObject`, or no `kms:Decrypt` on the fleet key, or another error, such as throttling. Since v0.54.0 ([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)). |
| Listing failed | The listing of `writers/` failed, for lack of `s3:ListBucket` or another error, so no writer can be checked. Since v0.54.0 ([#2304](https://github.com/scttfrdmn/cargoship/issues/2304)). |
| Empty fleet | No writer was found, unless `--allow-empty` is passed. |
| Budget check failed | The pass couldn't check the budgets: the budget store can't be read, a budget can't be checked, or a budget alert failed to send, so no budget alert would go out. It is sent through the alert channels the monitor last loaded, so a store that stops loading doesn't silence it. Before v0.54.0 the monitor only logged it, and with `--once` a budget alert that failed to send didn't fail the run ([#2352](https://github.com/scttfrdmn/cargoship/issues/2352)). |

It logs, and doesn't alert on: a source that failed its last cycle but succeeded within
`--threshold` (degraded), a writer's `config_warning`, and a source's `note`.

`fleet monitor` fires these alerts (and evaluates budgets) through the channels you
configure with `cargoship alerts`; run it on a schedule from the control machine. All of
them are stale-writer alerts, so the same channels and a `WriterStaleSeconds` alarm catch
them; a warned writer's has severity `warning`, the others `critical`. The alert secrets
must be in its environment
(see [environment variables](/reference/environment-variables)). With `--once` it exits 1
when it finds any of them, or an alert or budget check fails. Give `fleet status
--threshold` the monitor's `--threshold`, so its `HEALTHY NO (stale)` matches what the
monitor alerts on. On the box itself, use Compose:

```bash
docker compose -f ./lab-nas-1/compose.yaml ps
docker compose -f ./lab-nas-1/compose.yaml logs --tail 20
```

## Budgets for a fleet

A writer's budget project is its writer ID. Each cycle is checked against that
project's budget and the global budget, and recorded under that project, in the
budget store the agent loads
([#629](https://github.com/scttfrdmn/cargoship/issues/629)).

- **Where an agent's store is.** An agent finds its store as every
  budget-checked command does: `CARGOSHIP_BUDGET_STORE`, else
  `cost_control.budget_store_location` in its config file, else the local
  default, `~/.cargoship/budgets.json`. In the container that `init`'s
  `compose.yaml` runs, that default is in the `cargoship-state` volume: a store
  of the box's own, which a `budget set` on the control machine never reaches.
  So by default no budget you set on the control machine caps a writer.
- **To cap writers from the control machine,** point every agent at one S3
  store, and set each writer's budget there. In each bundle's `compose.yaml`,
  add `environment:` with `- CARGOSHIP_BUDGET_STORE=s3://BUCKET/budgets` to the
  `ghostship` service, and on the control machine, with the same store, run
  `cargoship budget set <writer-id> --cost … --period …`.
- **Grant each writer's identity the store first.** The write-only policy grants
  nothing there. Add `s3:ListBucket` on the store's bucket, and `s3:GetObject`
  and `s3:PutObject` on its `global.json`, `projects/*` and `accrual/*` (see
  [the accrual ledger](/guides/cost/budgets#the-accrual-ledger)). An agent whose
  store exists but can't be loaded refuses to run, and one that can't use the
  ledger has every cycle under a cost budget refused. Weigh the cap against
  what it costs the write-only design: a writer that can write the store can
  rewrite every budget and record in it, other writers' included.
- **Writers that share one store are capped together** (since v0.56.0; a
  volume quota since v0.57.0). Each cycle's gate reserves what it projects,
  in the store's `accrual/v1/reservations.json`, and every other writer's
  gate counts that until the cycle's record does
  ([Uploads in flight](/guides/cost/budgets#uploads-in-flight)). A failed
  cycle's reservation stays, and each later cycle of its watch path extends
  it to 7 days from then, so failed cycles add up until the budget refuses
  every cycle. Clear them as
  [What a failed cycle leaves](#what-a-failed-cycle-leaves) says.
- **A cycle's cost record is bounded at 2 minutes** on an `s3://` budget
  store (since v0.56.0,
  [#2956](https://github.com/scttfrdmn/cargoship/issues/2956)). On a local
  or NFS store the record's reads and writes aren't cut short: a write that
  may still land isn't given up on. One that
  gives up logs `cost tracking failed`, its `err` holding `(the budget store
  didn't answer within 2m0s, …)`, and the agent loads the store again before
  it next gates or records. A load that fails refuses the cycle, or, under
  `--ignore-budget`, logs `cost tracking skipped: …` and records no cycle's
  cost until a later load succeeds. Each line names the `budget reconcile`
  command that records what went unrecorded:
  [Troubleshooting](/reference/troubleshooting#fleet-mode) says how to check
  it first.
- **A cycle's budget gate's read of the store is bounded at 2 minutes, and
  a stop signal ends it** (since v0.57.0,
  [#2987](https://github.com/scttfrdmn/cargoship/issues/2987)). The gate
  reads the store again before the cycle stores anything. A store that
  doesn't answer refuses the cycle, as a store that can't be read does
  (`the budget store could not be re-read: the budget store didn't answer
  within 2m0s, the bound of a cycle's budget gate; …`), and the next cycle
  loads it again. A SIGTERM or SIGINT ends the read at once, and the agent
  stops with nothing stored: a `--once` run exits `143` or `130`. That holds
  for a local or NFS store too, whose reads take no deadline: the agent
  gives up on the gate's read, and on its load of the store again at the
  next cycle, when either doesn't return, and neither writes anything. One
  it gave up on that is still blocked holds a thread until the mount
  answers, so the agent reads and loads no budget store until it returns,
  even one its config names since: each cycle is refused at once (`the
  budget store's previous read, given up on after 2m0s at …, hasn't
  returned, so the store "…" may be hung: …`). A hung mount therefore holds
  at most one stranded call per agent, not one more each cycle; once it
  returns, the next cycle reads the store as before. Only the read is
  bounded. The gate's live prices keep their own 30-second bound, then the
  dated built-in table, so a slow Price List doesn't refuse a cycle. Its read and write of its reservation wait up to 30 seconds each
  on an `s3://` store, which the signal doesn't cut short, and on a local or
  NFS store they aren't cut short at all. Under `--ignore-budget` no gate
  reads the store.
- **What a refused cycle looks like.** The cycle uploads nothing, and the
  source's `last_error` is the refusal (`project budget exceeded: project
  "<writer-id>"'s … window, …`). `fleet status` shows the writer `HEALTHY NO`
  with it under LAST ERROR, and `fleet monitor` alerts once the source has gone
  `--threshold` without a successful backup. Each cycle tries again: a monthly,
  quarterly or yearly window starts afresh in the next one. Raise the budget,
  give it another window, or run the agent with `--ignore-budget`, which skips
  the check but still records each cycle.

## Retention, lifecycle & immutability

The agent is **write-only and delete-free** — its IAM policy grants no `s3:DeleteObject`.
A compromised agent can't delete anything, but `s3:PutObject` lets it overwrite objects in
its own prefix. Only S3 Versioning (with Object Lock) keeps the overwritten versions; see
[the immutability backstop](#immutability-backstop-versioning-object-lock). The flip side:
**all deletion happens on the control machine**, where the delete-capable credential lives.

### Control-side retention

Prune old dataset versions from the control machine, never the agent:

```bash
cargoship dataset list  s3://my-bucket/writers/lab-nas-1          # find the dataset id
cargoship dataset prune s3://my-bucket/writers/lab-nas-1 --dataset-id <id> --keep-last 30 --dry-run
```

`dataset prune` needs `s3:DeleteObject` — exactly the permission the agent withholds — so it
belongs to an operator role, not the fleet. (It does not yet support encrypted-manifest
datasets; those are retained until that lands.)

Since v0.55.0 the operator role also needs:

- `s3:GetObject` on the writers' data, not only their manifests, for a prune that
  compacts. It HEADs the data the compaction names to tell how to store it, and is
  refused where S3 refuses that HEAD
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)).
- `s3:GetEncryptionConfiguration` on the bucket for a prune that relies on the bucket's
  default key, with `kms:DescribeKey` on `aws/s3` when that default is the AWS managed key
  ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)).

Prune also refuses, in a dry run too, a version a read refuses, an object a manifest names
in no upload root, and, after a move of the fleet's KMS key, a compaction stored under the
new key until you vouch for it ([above](#moving-a-fleet-to-a-new-kms-key)). Find out who
wrote a version the refusal names before you pass the flag it names, by CloudTrail data
events: look for a `PutObject` of its manifest by an identity other than the writer's, or
by the writer's own at a time that doesn't fit your rollout, such as, after a move of key,
before you rolled the new config out
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)). Anyone
who may write under the writer's prefix, the writer included, can store one, so a
`PutObject` by the writer's identity doesn't prove the version genuine. See
[Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle).

### What a failed cycle leaves

A cycle that fails after it stores a chunk keeps what it stored, since the agent can't
delete it. It also keeps its local resume state, and the snapshot of the version it builds
on, which is a full listing of that version. The agent never resumes a failed cycle: each
cycle starts from the dataset's newest version. Since v0.52.0 the agent retires those
states itself ([#1907](https://github.com/scttfrdmn/cargoship/issues/1907)):

- **A cycle of the same watch path completes.** The agent removes the resume states and
  snapshots of the earlier failed cycles. Resuming one would build on a version that is no
  longer the newest.
- **Cycles keep failing.** The agent keeps the states of the newest 3 and removes the
  older ones. At the default 5-minute interval, a failed cycle's state goes about 15
  minutes later, after 3 newer failures, or at the next cycle that completes.
- **A state saved in the last 15 minutes is kept** either way. A resume saves the state as
  it starts, then again as its upload goes, at least every 30 seconds, so an agent that
  keeps running leaves it alone. The agent reads the save time again just before it
  removes a state. A resume whose state was removed before it started is refused:
  `upload` asks "Resume?" before it saves, and the agent may remove the state while the
  question is open. That is no lock. Two windows remain:
  - `create upload --resume` without `--upload-id` first lists the destination to find the
    upload, and only then saves its state.
  - The save time is the host's wall clock, so a clock that steps forward by more than 15
    minutes (an NTP correction, or a NAS that boots with a stale clock and then sets it)
    makes a fresh save look old.

  Stop the agent while you list or resume its states, as below.
- **A cycle stopped as it wrote its final manifest is kept for 15 minutes after it
  ended.** S3 may still store that write, and the state's last save comes before it.
  Since v0.58.0 the agent times the 15 minutes from the cycle's end too, and lists the
  upload again for a stored manifest just before it records it as unfinished and logs a
  `cargoship delete` for it. An upload whose manifest was stored is complete, and its
  state is removed with nothing recorded. If either listing fails, the upload stays
  recorded as unfinished, and the agent logs the failure with no `cargoship delete`; a
  later cycle's recheck lists it again. Before v0.58.0 the 15 minutes ran from the last
  save, so a write that landed just after them had a delete of a complete version logged,
  and an upload whose listing failed had a delete logged that no listing had checked
  ([#3177](https://github.com/scttfrdmn/cargoship/pull/3177)).
- **A watch path whose cycles no longer run keeps its states.** The agent retires a watch
  path's states only after that path's own cycles. A state stays held until you remove it
  with `cargoship resume clean <upload-id>` when its watch path:
  - was removed from the config, or moved;
  - can't start a cycle, such as a `follow_root_symlink` link that no longer resolves to
    its pinned directory.

  That is up to about 3 states a path, the ones the bound left.

`fleet status` counts the states the agent holds under `HELD`, and `--json` has the count
as `failed_cycle_states`.

To resume a failed cycle, do it before a later cycle of its watch path completes. Stop the
agent before you list the states, so that none is removed, and no cycle of that watch path
runs, until you have resumed. From the directory with the bundle's `compose.yaml`:

```bash
docker compose stop ghostship
docker compose run --rm ghostship resume list
docker compose run --rm ghostship resume <upload-id>
docker compose start ghostship
```

The image's entrypoint is `cargoship`, so `docker compose run --rm ghostship resume <id>`
runs `cargoship resume <id>`. It runs with the service's volumes and credentials.
Before it skips a chunk or file the cycle stored, the resume checks that S3 still holds it,
at its recorded size, in one listing of the cycle's `uploads/<upload-id>/`, which the
writer's role may make. It reads no chunk or file, so a `--write-only` role resumes too
([#2201](https://github.com/scttfrdmn/cargoship/issues/2201),
[#2270](https://github.com/scttfrdmn/cargoship/issues/2270)). A listing that fails is made
again, up to three times. If it fails all three, the resume falls back to a HEAD of each
object, which a `--write-only` role is refused, and fails without skipping anything
unchecked: run it again.
`resume list` shows the states the agent holds, with each one's upload ID. Restart the
agent with `start`: the service has `restart: unless-stopped`, so a stopped agent stays
stopped.

The uploads whose states it removed are **unfinished**. They have no final manifest, and
their objects stay billed until they are deleted. The heartbeat reports them:

- `fleet status` counts them under `UNFINISHED`.
- `--json` has `unfinished_upload_count`, and names the newest 100 in
  `unfinished_uploads`.

Delete each one from the control machine:

```bash
cargoship delete s3://my-bucket/writers/lab-nas-1/uploads/<upload-id> --dry-run
cargoship delete s3://my-bucket/writers/lab-nas-1/uploads/<upload-id>
```

`delete` finds the objects of an upload with no manifest by listing them. It refuses
while anything there was written in the last 15 minutes. On a versioned bucket, the delete
leaves the objects' noncurrent versions, which stay billed until a lifecycle rule expires
them. Expire noncurrent versions under `writers/` with a `NoncurrentVersionExpiration` rule.

Under a budget in a store the writers share, each failed cycle also left its reservation,
which every gate counts, and each later cycle of its watch path extends 7 days
([Budgets for a fleet](#budgets-for-a-fleet)). A cycle you resume (`HELD`, above) is
recorded, and its reservation replaced. For one you delete (`UNFINISHED`), check first that
`fleet status --json` names it in that writer's `unfinished_uploads`, and go on only when
its dry run says `Will delete interrupted upload:` or `Will delete upload with no
manifest:`, with no line marked `⚠️` but that one. After the delete, once a second dry run
of the same URL says `nothing else is stored under its uploads/<upload-id>/`, run
`cargoship budget release <upload-id>` on the control machine, against the same store
(`CARGOSHIP_BUDGET_STORE`). The failed cycle's error, in the agent's log, gives these ways
on too ([Uploads in flight](/guides/cost/budgets#uploads-in-flight)).

The agent checks the list at its first cycle and once a day after, 25 uploads a check, in
turn. It lists each with its own credentials, in whatever bucket the upload is in, so an
upload of a watch path since removed or moved is checked too. It stops reporting an upload
once nothing is left under its `uploads/<upload-id>/`, or once the upload has a final
manifest, as after a resume. An upload whose listing fails is kept, and the failure is
logged at WARN. A cycle's upload is recorded in the list before its state is removed, so an
agent stopped in between loses neither. A state the agent can't remove, or whose upload it
can't record, is logged at WARN and kept.

Each writer's list is kept in the `cargoship-state` volume, at
`~/.cargoship/ghostship/<writer-id>/unfinished-uploads.json`, so a restart keeps it. It
names each upload's bucket, prefix and source, so its directory is `0700` and the file
`0600`; since v0.54.0 a save tightens a directory an older version made `0755`, and one
whose mode it can't set is logged at WARN once (`… is saved, but other users of this
machine may be able to read it …`) rather than failing the save
([#1440](https://github.com/scttfrdmn/cargoship/issues/1440)). To drop
an entry by hand, as for an upload in a bucket the agent can no longer list, stop the
agent, delete the entry with that `upload_id` from the file's `uploads` array, and start
the agent again:

```bash
docker compose stop ghostship
docker compose run --rm --entrypoint vi ghostship /home/cargoship/.cargoship/ghostship/<writer-id>/unfinished-uploads.json
docker compose start ghostship
```

A cycle state saved before v0.52.0 records no cycle, so the agent leaves it alone;
`cargoship resume clean <upload-id>` removes it. Before v0.52.0 the states piled up until
someone ran `cargoship resume clean`, and `fleet status` didn't show what the failed cycles
had left.

### Lifecycle hygiene (the agent never cleans up)

The agent's partial/rollback cleanup is intentionally disabled (it can't delete). Add an S3
lifecycle rule so failed multipart uploads don't accrue cost forever:

- `AbortIncompleteMultipartUpload` after e.g. 7 days, covering the agents' `writers/`
  prefix (at the bucket root for signed-config agents, `<base>/writers/` otherwise), or
  the whole bucket, with no tag or size filter. A rule scoped to other objects doesn't
  count.

`ghostship init` writes a whole-bucket rule as `bucket-lifecycle.json`. Apply it with
`cargoship lifecycle --bucket BUCKET --import bucket-lifecycle.json`, which merges it into
the bucket's lifecycle configuration and keeps every other rule.

A cycle whose version is refused doesn't clean up either
([#2039](https://github.com/scttfrdmn/cargoship/issues/2039)). Just before it writes its
manifest, a cycle checks that the version it builds on is unchanged. If a `cargoship
delete` or a `dataset prune` changed that version meanwhile, the cycle records no version
and fails ([Sync](/guides/sync)). A `cargoship sync` then deletes what it stored. The
writer's role can't, by design, so since v0.52.0 the cycle sends no delete. Before, its
delete was refused, and what it stored stayed billed, with nothing counting it. Its
failure, which the agent logs and the heartbeat carries, names what it leaves:

```text
sync failed: the previous version this sync builds on (upload <parent-id>) was rewritten (as a dataset prune compacts a version) while the sync ran; … Run sync again: it builds on the dataset as it is now. This writer's role can't delete, by design, the 2 objects (4.9 KiB) this cycle stored under s3://<bucket>/<prefix>/uploads/<upload-id>/, which no manifest names. They stay billed, and the budget counts them; a role with s3:DeleteObject can delete them: s3://<bucket>/<key>, s3://<bucket>/<key>
```

It names the first 20, then `, and <n> more`. The budget records them under the cycle's
upload ID, so the record errs high, not low. No manifest names them, so nothing needs them:
delete them with an operator role, for example `aws s3 rm --recursive
s3://<bucket>/<prefix>/uploads/<upload-id>/`. A `cargoship budget reconcile --apply` then
closes their record, as it closes any upload's that is gone. If the cycle can't list what it
stored, its failure says so, and that the budget doesn't count it. The next cycle builds on
the dataset as it is then, and backs up as usual.

The same holds for a `cargoship resume` of an interrupted cycle whose version is refused
while it runs: it sends no delete, names what the upload stored, and records it in the
budget, as the resume would have recorded the completed upload. It keeps the upload's local
resume state. On the agent's host the agent retires it as it does a failed cycle's, and
lists the upload as unfinished; elsewhere, once what it stored is deleted, `cargoship resume
clean <upload-id>` removes it.

A refused cycle, or a refused resume of one, also marks the upload's local resume state
refused ([#2055](https://github.com/scttfrdmn/cargoship/issues/2055)). A later `cargoship
resume`, `upload --resume` or `create upload --resume` of it is refused before it writes
anything, with `Upload <upload-id> can't be resumed. Nothing was written`, whether or not the
state has a snapshot of the version the cycle builds on. Without one, as a cycle that
couldn't save it leaves, a resume can't see that version change. Before, it completed the
upload on that version as it is now. It would also record the upload in the budget whole,
beside the record of what the cycle stored, so the budget would count that twice, which
`budget reconcile` doesn't correct. A cycle whose check couldn't run (the listing of the
version it builds on failed, as on a `503 SlowDown`) is marked too, as what it stored is
recorded all the same, and the resume's refusal says the check couldn't run, with S3's error,
and that nothing showed the version changed, rather than that it changed. If the mark can't be
saved, the failure says so, and that the budget would count it twice. A build before v0.52.0
ignores the mark.

::: danger Don't apply it with the AWS CLI on a shared bucket
`aws s3api put-bucket-lifecycle-configuration` **replaces** every lifecycle rule on the
bucket, deleting other teams' rules (the class of bug CargoShip's own `lifecycle` command
had until v0.43.0, #920). Before v0.46.0 the bundle README suggested exactly that command;
if you followed it, check the bucket's rules with
`aws s3api get-bucket-lifecycle-configuration --bucket BUCKET`.
:::

A `cargoship resume` of a cycle doesn't clean up either
([#2004](https://github.com/scttfrdmn/cargoship/issues/2004)). A cycle that was stopped
(SIGKILL, a crash, a power loss) can leave chunks it stored after its last save, which no
manifest names, and the multipart uploads it had open. A resume of any other upload
deletes such chunks and aborts such uploads ([Resuming](/guides/resuming)). Once its final
manifest is stored it also deletes its own partial manifest, and the stored chunks it left
out of that manifest, such as one whose file changed since it was stored, so the resume
stored that chunk's files again. The writer's role can do none of that, by design. So since
v0.52.0 a resume of a cycle sends no delete and no multipart call; before, each delete was
refused and warned of. The lifecycle rule above aborts the multipart uploads. The resume
lists the cycle's `uploads/<upload-id>/`, which the role may, and says on stderr, in one
line, what it leaves there:

```text
⚠️  This writer's role can't delete, by design, what upload <upload-id> leaves under s3://<bucket>/<prefix>/uploads/<upload-id>/: its partial manifest, which its final manifest supersedes, and 1 stored object (3.9 MiB) this resume left out of its manifest, which the budget counts, and 2 objects (4.9 KiB) a stopped cycle stored that no manifest names, which the budget counts. They stay billed; a role with s3:DeleteObject can delete them: s3://<bucket>/<prefix>/uploads/<upload-id>/manifest.partial.json.gz, s3://<bucket>/<key>, s3://<bucket>/<key>, s3://<bucket>/<key>
```

It names the partial manifest and the first 20 of the other objects, then `, and <n> more`.
Only the upload's own chunks and files are named. An object the partial manifest records
at another key, such as another writer's file, is left out of the line and the count, and
named apart as kept: `⚠️  Kept s3://<bucket>/<key>, …: it isn't a chunk or file in
upload <upload-id>'s own root, …` ([#2113](https://github.com/scttfrdmn/cargoship/issues/2113)).
A direct cycle before v0.52.0 under a prefix with an interior `//`, or a `.` or `..`
segment, stored its files under the prefix cleaned. Since v0.58.0 no cycle looks there:
a writer writes only under the prefix's canonical spelling, and a manifest that records
another is refused, as the format floor refuses what a release before v0.58.0 wrote
([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).
An object in an upload root below the cycle's own that holds no manifest is left out of the
line and named in a warning of its own, `⚠️  Kept …: each is in an upload root below this
upload's that holds no manifest. …`, and counted: it may be the object of an upload stored
at a prefix inside the cycle's `files/`, whose manifest is under another spelling of that
prefix. Or it may be the cycle's own, a stopped cycle's file from under a source directory
named `uploads/` (`wp-content/uploads/2024/05/`): if no upload is stored at that prefix,
delete it with an operator role.
Delete the named objects with an operator role, for example `aws s3 rm s3://<bucket>/<key>`, between
cycles. A cycle that builds on this version checks that none of the objects under it is
gone while the cycle runs. So one deleted meanwhile makes that cycle fail, loudly: `the
previous version this sync builds on (upload <upload-id>) lost <n> of its <m> objects …
so it was not recorded`. It records no version, and the next cycle checks the version
afresh and backs up as usual. The budget records the objects with the upload, so the
record errs high, not low. A listing that fails is one warning, and the resume still
completes.

The partial manifest left beside the final one doesn't make the upload look in progress.
Wherever an upload's state is read, the final manifest wins: `list`, `restore`, the next
cycle, `fleet status`, `delete`, `create upload --resume` and `dataset prune` take the
upload as complete. Since v0.52.0 a `dataset prune` that removes the version removes its
partial manifest too; before, the partial outlived it, and the upload then looked
interrupted. And a `create upload --resume --upload-id <upload-id>` from another directory
is settled as a completed upload; before, it was refused for the partial manifest's source.

### Immutability backstop (versioning + Object Lock)

Enable **S3 Versioning + Object Lock (governance mode)** on the fleet bucket so that even a
*stolen delete-capable control credential* can't destroy history within the retention window.
Object Lock requires versioning and is set at (or, on a versioned bucket, via
`PutObjectLockConfiguration` per the AWS docs) bucket setup — it is deliberately **not** agent
code. Governance mode can be bypassed only by a principal holding
`s3:BypassGovernanceRetention`; compliance mode cannot be bypassed by anyone, including root.

Verify the backstop is actually in place (read-only, changes nothing):

```bash
cargoship fleet lock-status s3://my-bucket
```

It audits versioning, Object Lock (mode + default retention), and the abort-incomplete-MPU
lifecycle rule, and prints remediation for anything missing. It exits `1` on any `CRITICAL`
finding, so it works as a cron or CI check; `--fail-on warn` also fails on a `WARN` or
`UNKNOWN` (see [exit codes](/reference/exit-codes)).

### CMK custody is the long-term recovery SPOF

Use a **dedicated fleet CMK**: the agent gets `kms:GenerateDataKey` (+ `kms:Decrypt` only
through S3, which AWS requires for SSE-KMS multipart uploads) on that one key; a separate
restore/break-glass role holds `kms:Decrypt`. Be honest about the trade: with no scheduled deletion and immutable
history, **losing the CMK means losing the data**. Treat the key as the crown jewel — enable
key rotation, back up / multi-Region the key material, and guard its key policy accordingly.

## Disaster recovery: restore a writer to a new box

A writer's backups do not depend on the box that wrote them. If a NAS/server dies,
recover its **entire** backup onto any machine with read access to the bucket (and, if the
data is encrypted, `kms:Decrypt` on the key) — you do **not** need the old box, its
writer id, or any local state.

1. **Find the upload** — each source's latest upload ID is in the heartbeat:
   ```bash
   cargoship fleet status s3://my-bucket --json      # sources[].upload_id
   cargoship dataset list s3://my-bucket/writers/<writer-id>
   # or list the prefix directly:
   #   aws s3 ls s3://my-bucket/writers/<writer-id>/uploads/
   ```
2. **Provision read / break-glass access** — a restore identity needs only
   `s3:GetObject` + `s3:ListBucket` on the writer's prefix (plus `kms:Decrypt` on the CMK
   if encrypted): the read-only inverse of the write-only policy that
   `cargoship ghostship iam-policy` emits.
3. **Restore the whole upload** to a fresh, empty directory (restore refuses to replace
   files that already exist):
   ```bash
   cargoship restore s3://my-bucket/writers/<writer-id>/uploads/<upload-id> ./restored --all
   ```
   `--all` reconstructs every file in the upload, merging the dataset's earlier versions.
   Restore is self-describing — the manifest carries the chunk layout and (encrypted)
   data-key references; no writer identity or agent state is consulted.
4. **Verify the stored data** (optional; re-downloads and re-hashes it):
   ```bash
   cargoship verify s3://my-bucket/writers/<writer-id>/uploads/<upload-id> --deep
   ```

This recovery path is exercised end-to-end in the emulator (`TestGhostshipRun_DisasterRecovery`).
The per-release [verification report](/project/verification-reports) covers a
writer-scoped round-trip on real S3 in the explicit-args layout, not a signed-config
agent.

## See also

- [Fleet tutorial](/enterprise/fleet-tutorial).
- [Fleet mode overview](/enterprise/).
- [QNAP / NAS deployment](/enterprise/qnap) — step-by-step QNAP guide.
