# Configuration schema

CargoShip reads a few settings from a YAML configuration file, so you don't have
to repeat them on every command. Only the keys listed under
[Which keys are read](#which-keys-are-read) change what a command does; the rest of
the schema is accepted and validated, and has no effect. A command-line flag wins
over the file, and for the region and AWS profile so does the
[environment](/reference/environment-variables). See
[Config files & precedence](/guides/config/files).

```bash
cargoship config --generate > new.yaml # an annotated example; merge it into your file by hand
cargoship config --show                # print the loaded configuration
cargoship config --validate            # validate the active config and list unread keys
cargoship config --validate-detailed   # also check AWS connectivity & bucket access
```

::: warning Don't redirect `--generate` onto your config
`cargoship config --generate > ~/.cargoship.yaml` replaces the file, including any
`cost_control` notes, comments and keys you added. Write to a new file and copy
across what you need, or use `cargoship setup`, which merges and keeps a `.bak`.
:::

## File location

Config files are discovered by name (`.cargoship.yaml`) in this order:

1. `$HOME/.cargoship.yaml`
2. `$XDG_CONFIG_HOME/cargoship/.cargoship.yaml`, when `XDG_CONFIG_HOME` is set
   to an absolute path
3. `$HOME/.config/cargoship/.cargoship.yaml`; when the file in
   `$XDG_CONFIG_HOME/cargoship/` exists too, that one is read, with a warning
   naming this one
4. `./.cargoship.yaml` (current directory), only when it is owned by the user
   CargoShip runs as (or, under `sudo`, by the user who ran it), not writable
   by others, nor by its group unless that is the user's own (a user private
   group that `/etc/group` and `/etc/passwd` give no one else), and has no other hard link, and, when it is a symbolic link, the link is that user's too;
   else it is skipped with a warning
   ([#2709](https://github.com/scttfrdmn/cargoship/issues/2709)). `setup` and
   `config --edit` refuse to write one that is a symbolic link.

The [interactive setup wizard](/guides/config/setup) (`cargoship setup`) writes
`~/.cargoship.yaml` for you. `cargoship config --show`, `--validate` and `--edit`
take another file with `cargoship config --file`; other commands read only the
file found by name.

## Which keys are read

Keys are read whatever their case: `Storage:` with `Default_Storage_Class:` sets
`storage.default_storage_class`, and an unread key is named in lower case. The
names under `cost_control.pricing.price_overrides` (storage classes) and
`storage.object_tagging` (tags) keep the case you wrote.

A mapping that sets a key CargoShip reads twice in two cases (`aws:` and `AWS:`,
or `kms_key_id` and `KMS_Key_ID`) stops every command with exit `2`, and
`config --validate` reports it with exit `2` too (before v0.55.0, exit `1`). That includes keys a `<<` merge
brings in, so `aws: {<<: *base, region: eu-west-1}` is refused when `base` spells
the key `Region`. Two such keys that nothing reads are listed among the unread
keys as you wrote them. Before v0.52.0 the commands read keys only in lower case, while
`config --validate` read them whatever their case. So
`Default_Storage_Class: glacierr` failed validation, while the commands stored
their data in `STANDARD` and warned that the key had no effect
([#1614](https://github.com/scttfrdmn/cargoship/issues/1614)).

Only these keys change what a command does; a command-line flag wins over each:

| Key | What it does |
|-----|--------------|
| `aws.region` | The region when `--region`, `AWS_REGION`, `AWS_DEFAULT_REGION` and the profile's region give none (the environment beats the file). See [how the region is chosen](/start/aws-setup#region). |
| `aws.profile` | The AWS profile when `AWS_PROFILE` and `AWS_DEFAULT_PROFILE` name none, and, on the few commands with an AWS `--profile NAME` flag (such as `analyze` and `balance`), when that isn't given. The global `--cpu-profile` is CPU profiling; the global `--profile`, its deprecated alias from v0.56.0, is gone since v0.58.0. |
| `storage.default_storage_class` | The default `--storage-class` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run` (for `ghostship run`, a ghostship config's `s3_config.storage_class` or a watch path's `storage_class` wins over it). A class S3 doesn't have stops each of them with exit `2`, and the error names the key and the file. So does `GLACIER_IR` beside the six-class `security.allowed_storage_classes` an older setup wrote (see [`security`](#security)). Before v0.51.0, `create upload`, `migrate` and `ghostship run` ignored it. |
| `storage.kms_key_id` | The default `--kms-key-id` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run` (for `ghostship run`, its `--kms-key-id` or a ghostship config's `s3_config.kms_key_id` wins over it). Before v0.51.0, `create upload`, `migrate` and `ghostship run` ignored it. |
| `security.require_encryption` | When `true`, `upload`, `sync`, `create upload`, `migrate` and `ghostship run` refuse to run without a KMS key (exit `2`), and `resume` refuses an upload that was started without one. The key can come from `--kms-key-id` or `storage.kms_key_id`, and for `ghostship run` also from its config's `s3_config.kms_key_id`. Before v0.51.0, `create upload`, `migrate`, `resume` and `ghostship run` ignored it. `true` or `false`, unquoted (`yes`/`no` and `on`/`off` read the same): any other value (a quoted `"true"`, `1`, an empty value) stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. Before v0.55.0 `config --validate` exited `1` on it, and also on `yes` or `on`, which the commands read and enforce. Since v0.55.0 a quoted `"yes"`, `"on"` or `"off"`, or one tagged `!!str`, is refused like a quoted `"true"` ([#2664](https://github.com/scttfrdmn/cargoship/issues/2664)); before, it was read as a boolean. A value tagged `!!bool` is read by its spelling, quoted or not, in this key and in every other: `!!bool "true"` is `true` and `!!bool off` is `false`. Before v0.56.0 only `true` and `false` (`True`, `FALSE`, …) were read under the tag, and `!!bool off`, `!!bool yes` or another YAML 1.1 spelling under it stopped every command with exit `2` ([#2940](https://github.com/scttfrdmn/cargoship/issues/2940)). |
| `storage.sse_encryption` | Only checked with `require_encryption`: `false` contradicts it, so the command refuses (exit `2`), and `config --validate` reports the pair as an error, exit `2`. `true` or `false`, unquoted (`yes`/`no` and `on`/`off` read the same); any other value, a quoted one included, stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. Before v0.55.0 a quoted `"no"` or `"off"` was read as `false`. |
| `magika.*` | [Magika file-type detection](/guides/features/magika) (see [`magika`](#magika)): `enabled`, `binary_path`, `batch_size`, `timeout`, `enable_cache`, `use_mime_type` and `include_scores`, in any case (`Magika:` / `Enabled:` is read; before v0.52.0 it was applied but listed as unread). Any other key under `magika:` is unread. A value of the wrong type, a `timeout` that isn't a duration above zero, or a negative `batch_size` (since v0.57.0), stops every command with exit `2`, whether or not `enabled` is set, and `config --validate` reports it with exit `2` too. Before v0.55.0 `config --validate` passed a `timeout` of `0s`, or one that isn't a duration when `enabled` was off, and refused a `batch_size` below 1, which the detector takes as the default. |
| `cost_control.upload_history_location` | Turns on the per-upload outcome history (`cargoship cost history`) and says where it's kept, when `CARGOSHIP_UPLOAD_HISTORY` is unset: `true` for the default file, `false` for none, or an absolute or `~/` path. A boolean is read in any spelling the boolean keys take (`True`, `yes`, `on`); before v0.55.0 only `true` was, and `True` was read as a relative path. A quoted value is a path, unless it is tagged `!!bool` (`!!bool "false"` turns the history off; before v0.55.0 it was the path `false`). A relative path stops `cost history` with exit `2`, and `upload` records no history and warns; `config --validate` reports it as an error, exit `2`, or as a warning when `CARGOSHIP_UPLOAD_HISTORY` is set (before v0.55.0 it didn't check it). Before v0.51.0 the key was documented but not read. |
| `cost_control.budget_store_location` | The budget store that `upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run` enforce budgets from, and that `budget` (without `--store`), `alerts`, the `cost` reports, `dashboard` and `fleet monitor` use. `CARGOSHIP_BUDGET_STORE` overrides it. An absolute path, `~/path`, or `s3://bucket/prefix`; anything else is a usage error (exit `2`), and `config --validate` reports it as an error, exit `2`, or as a warning when `CARGOSHIP_BUDGET_STORE` is set. See [where budgets are stored](/guides/cost/budgets#where-budgets-are-stored). |
| `cost_control.pricing.discounts` | Contract discounts, such as an EDP or a PPA: a list of `{name, percent, storage_classes, components}` taken off list prices one after another. Every cost estimate, cost record and budget check is net of them, with the list and savings beside. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.pricing.price_overrides` | Fixed negotiated rates per storage class, which replace the list price and take no discount on top. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.pricing.egress_waiver` | `{program: gdew, percent: 100}`: AWS's Global Data Egress Waiver, applied at your payer account. The restore and browse estimate of data transfer out is then net of it. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.require_live_pricing` | `true` or `false`, unquoted (default `false`; `yes`/`no` and `on`/`off` read the same). When `true` and a cost budget applies, the budget gate of those same commands refuses an upload whose cost estimate takes a price from CargoShip's built-in table, or fails, instead of enforcing the budget on it. Any other value stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. See [where the cost estimate's prices come from](/guides/cost/budgets#where-the-cost-estimate-s-prices-come-from). |

Every other key below is accepted but has **no effect**. Each run
names a file's unread keys on stderr, and `cargoship config --validate` lists them
and counts each as a warning (it still exits 0), except the keys the commands
refuse, which it reports as errors, exit `2`: a budget, and the
[`security` policy keys](#security) nothing enforces. A value of an unread key
that isn't valid (an `upload.max_concurrency` of `0`, a `logging.level` of
`loud`, a section set to a value) is a warning too, since no command refuses it;
before v0.55.0 `config --validate` failed on it, exit `1`, while the commands ran. The rest of `cost_control` isn't read: budgets live in the
budget store (`cargoship budget set`). A file that sets a budget there
(`cost_control.project_budgets`, `global_budget`, `budget_periods`,
`max_monthly_budget` or `alert_threshold`, or the global budget older releases'
docs showed: `enabled`, `max_budget`, `max_volume_gb`, `volume_alert_threshold`,
`period_type`, `period_start`, `period_end`, `grant_name` or `enable_rollover`)
is refused by every budget-checked command with exit `2`, unless
`--ignore-budget` is passed, since that budget would never be enforced. Before
v0.57.0 the older docs' keys were only named on stderr
([#3063](https://github.com/scttfrdmn/cargoship/issues/3063)). An `enabled` that
`cost_control` gets only through `<<` or an alias, from a block that `magika` or
`metrics` takes too, is that block's: it is named on stderr as ignored there,
and not refused. One from a block only `cost_control` takes
(`budget: &b {enabled: false}` with `cost_control: {<<: *b}`) is the old docs'
key, and refused as above. The old discount keys under
`cost_control.pricing` (`global_discount`, `service_discounts`, `custom_pricing`,
`reserved_instance_discounts`, `savings_plans_discounts`, `enterprise_discount`)
were never read either, and each run names them with what replaces them.

Any other key directly under `cost_control`, `security` or `storage` stops every
command with exit `2`, naming the key and its line, as a file that can't be
parsed does; `config --validate` reports it with exit `2` too. These three
sections turn on safeguards. A misspelled `require_encryption` would leave the
writers running without a KMS key. A misspelled `budget_store_location` or
`require_live_pricing` would leave the budget gate enforcing from another store,
or on CargoShip's built-in prices. A misspelled `kms_key_id` would leave new
objects on S3's default encryption rather than the KMS key, and a misspelled
`default_storage_class` would store them in `STANDARD`. Before v0.57.0 such a
key was only named on stderr
([#3048](https://github.com/scttfrdmn/cargoship/issues/3048),
[#3063](https://github.com/scttfrdmn/cargoship/issues/3063) for `storage`).
`storage`'s other keys in the table below aren't refused for that. The
`lifecycle_enabled` and `replication` of an old project plan are. So is
`storage_class`, which an older user guide showed and no release read, when the
class it names isn't the one the writers use (`default_storage_class`'s, else
`STANDARD`): the error says to rename it `default_storage_class`, with its value
as that key takes it (`deep-archive` is `DEEP_ARCHIVE`), or to remove it beside a
`default_storage_class`. One that names that class, or nothing, is named on
stderr. The keys
above, the other keys of `cargoship-cost`'s `cost_control` (`auto_optimize`,
`require_approval_over`, `reporting`, `active_budget_period_index`) and the
budget keys older releases' docs showed (`enabled`, `max_budget`,
`max_volume_gb`, `volume_alert_threshold`, `period_type`, `period_start`,
`period_end`, `grant_name`, `enable_rollover`) aren't refused for that, though
the budget-checked commands refuse the budgets among them, as above. A key
nothing reads in another section is named on stderr, but for a safeguard key
that isn't in effect there (below).

YAML anchors, aliases (`*name`) and `<<` merge keys work for every key above, as
in any YAML reader: `security: *common` reads the keys `common` sets. Before
v0.52.0 a key reached through either was silently not read
([#1644](https://github.com/scttfrdmn/cargoship/issues/1644)), so
`require_encryption: true` set through an alias wasn't enforced. A list or a
mapping where one of these keys takes one value (`kms_key_id: [alias/lab]`), or a
section set to a value (`security: true`), now stops every command with exit `2`,
naming the key and its line, as a file that can't be parsed does; `config --validate`
reports it with exit `2` too. So does an alias of a mapping it's inside (`a: &a {b: *a}`),
which YAML readers refuse too, and a file that expands to more than 10,000 keys,
merged mappings and list items, counting what an alias names at each use. An
anchor's key that a read key uses through an alias (`common.require_encryption`
above) isn't listed as having no effect, when the anchor is outside the nine
sections. A key of a section is that section's whatever aliases its value: a
misspelled `security.require_encrypton: &t true` is refused, as above, even
when `storage.sse_encryption: *t` reads its value (before v0.57.0 it was
neither refused nor named, so nothing enforced encryption), and under `aws` or
`magika` such a key is named on stderr. An anchor kept in a
section only for a read key to alias is named so too; move it out of the
sections (`common: {t: &t true}`) to quiet that.

A section can also take a key it doesn't know from a mapping another section's
keys are in. Such a key is named on stderr as ignored there, a key of the
section it is for, or refused, by where it is written:

- **Written in the section's own mapping**, it is warned of when another
  section has that mapping, merging or aliasing it, and knows the key, whichever
  section holds the anchor: `security: &s {require_encryption: true, region: us-east-1}`
  with `aws: *s`. Under `cost_control`, `security` or `storage` otherwise, a
  misspelling is refused, and a safeguard key is decided by the rule below. Of
  the rest, a key of another section that sets nothing (null, empty or blank) is
  only named on stderr; one that sets a value is refused, to move under the
  section it is for (`storage: {region: eu-west-1}`, or
  `security: {<<: *c, region: eu-west-1}`). To quiet the warning, give each
  section a mapping of its own keys.
- **Brought in only through `<<`, a `<<` list or an alias**, under
  `cost_control`, `security` or `storage`, it is refused when no section knows it: a
  misspelling, in any anchor. A safeguard key is decided by the rule below.
  Any other such key is warned of: a defaults block merged into
  `security` that also sets `region`; a budget (`max_budget`) merged into
  `security`, or a policy (`allowed_regions`) into `cost_control`, which the
  other section knows but doesn't read; an `enabled` merged into `aws`, a key
  more than one section knows; or
  `common: &c {region: us-east-1, max_retries: 3, require_encryption: true}`
  merged into both `aws` and `security`, whatever `aws` writes over it. To quiet
  the warning, merge into each section only its own keys, from an anchor of its
  own.

**A safeguard key in a section it isn't for, written there or brought in, is
refused only when the value it would set, read as its own section's reader
reads it, differs from the value that section reads, its own when set or else
the default; otherwise it is named on stderr.** The reader trims a string,
takes `yes` for `true`, and counts a mapping only by the leaves it sets, so a
null, an empty or blank value, and a mapping of nulls set nothing. The
defaults are `false` for `require_encryption` and `require_live_pricing`,
`true` for `sse_encryption`, and none for the rest. The value that section
reads may come from any block: `security: {<<: [*x, *y]}` reads `x`'s. So
`defaults: &d {region: us-east-1, require_encryption: true}` with
`aws: {<<: *d}` and no `security` section is refused, and so is
`aws: {require_encryption: false}` beside `security: {require_encryption: true}`.
The refusal names both values and the one read, or the section to set it
under. `aws: {require_encryption: false}` with no `security` section, or
`aws: {kms_key_id: " "}`, is only named. A quoted boolean (or one tagged
`!!str`, or a block of text) is read by its spelling here, though its own
section would refuse the quotes:
`aws: {require_encryption: "false"}` or `aws: {sse_encryption: "true"}`, at the
default, is named, with a note that the quotes would be refused there, and
`aws: {require_encryption: "true"}` with no `security` section is refused, with
the advice to write it unquoted under `security`. A misspelled key under
`cost_control`, `security` or `storage` is refused whatever its value
([#3063](https://github.com/scttfrdmn/cargoship/issues/3063)).

A safeguard key is one `security` or `cost_control` reads (`require_encryption`;
`budget_store_location`, `require_live_pricing`, `upload_history_location` and
`pricing`), or `storage.kms_key_id` or `storage.sse_encryption`. Before v0.57.0
one brought into or written in another section was only named on stderr
([#3072](https://github.com/scttfrdmn/cargoship/issues/3072)), so
`storage: {require_encryption: true}` left the writers running without a KMS
key. A key outside the nine sections, in an anchor such as `defaults:`, isn't in
a section, and is named on stderr.

A section knows a key it reads, or documents in its table below (for
`cost_control`, the keys above).

## Schema

The file has the format floor line and nine top-level sections. Defaults below
are what the commands use when a key is omitted. `config --show` prints the keys
marked **Yes**, with those defaults for the ones the file doesn't set, and no
others.

### `format_floor`

```yaml
format_floor: v0.58
```

The top-level line `format_floor: v0.58` marks the file as one for v0.58.0 and
later: the [format floor](/reference/format/#format-floor-since-v0-58-0)
([#3166](https://github.com/scttfrdmn/cargoship/issues/3166)). It sets nothing
else. A file that sets any key needs it, as every example on this site carries
it. A file that sets no key, such as an empty or comments-only one, needs none.

Without it, every command that reads the file refuses to run, exit `1`, naming
the file, with the floor's fact and the way on from it:
``refusing to run: <file>: written by a release before v0.58.0; add the
top-level line `format_floor: v0.58` to it``. `config --validate` and `config --show`
report it the same way, exit `1`: it is a file an older release read, not the
mistake in a file that exits `2`. Add the line at the top of the file
(`cargoship config --edit` opens it). `cargoship setup` refuses such a file,
as it refuses any configuration it can't read, so add the line before you run
it. Any value but `v0.58` is a later release's floor, refused,
exit `1`, with `written by a later release than this one; upgrade cargoship to
read it`.

`config --generate`, `config --edit` on a new file, `setup` and `ghostship init`
write the line. A [fleet config](/enterprise/ghost-ship) carries the same line,
and `ghostship validate-config`, `sign-config`, `run --config` and a pulled
config refuse one without it.

### `aws`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `region` | **Yes** | string | — | Used when `--region`, `AWS_REGION` / `AWS_DEFAULT_REGION` and the profile give no region; else the bucket's own. |
| `profile` | **Yes** | string | — | Used when `AWS_PROFILE` and `AWS_DEFAULT_PROFILE` name none, and on the commands with an AWS `--profile NAME` flag when it isn't given. |
| `access_key_id` | No | string | — | Credentials come from the AWS credential chain (environment, profile, role). Don't put keys in the file. |
| `secret_access_key` | No | string | — | |
| `session_token` | No | string | — | |
| `s3_endpoint` | No | string | — | Set [`AWS_ENDPOINT_URL`](/reference/environment-variables) for an S3-compatible endpoint (Wasabi, B2, MinIO). |
| `use_path_style` | No | bool | `false` | Path-style addressing isn't set from the file. |
| `max_retries` | No | int | `3` | SDK retry attempts. |
| `retry_max_delay` | No | duration | `30s` | Max backoff between retries. |
| `request_timeout` | No | duration | `5m` | Per-request timeout. |

### `storage`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `default_bucket` | No | string | — | Every command takes the bucket from its `s3://` URL. |
| `default_storage_class` | **Yes** | string | — | Default `--storage-class` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run`. |
| `kms_key_id` | **Yes** | string | — | Default `--kms-key-id` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run`. |
| `sse_encryption` | **Yes** | bool | `true` | Checked only with `security.require_encryption` (`false` contradicts it). S3 always encrypts new objects. |
| `object_tagging` | No | map | — | No tags are written from it. `--tag-chunks` writes the one tag lifecycle templates use. |
| `metadata_directive` | No | string | `REPLACE` | S3 metadata directive. |

### `upload`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `max_concurrency` | No | int | `8` | Parallel upload workers (1–100). |
| `chunk_size` | No | size | `16MB` | Target chunk size. |
| `enable_adaptive_sizing` | No | bool | `true` | Auto-tune chunk size to the workload. |
| `max_prefixes` | No | int | `8` | Upper bound on parallel S3 prefixes. |
| `prefix_pattern` | No | string | `hash` | Prefix distribution pattern. |
| `compression_type` | No | string | `zstd` | Archive compression algorithm. |
| `compression_level` | No | int | `3` | Zstandard level (1–22). |
| `checksum_algorithm` | No | string | `SHA256` | Integrity checksum. |
| `memory_limit` | No | size | — | Optional cap on pipeline memory. |

### `metrics`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `enabled` | No | bool | `true` | Publish CloudWatch metrics. |
| `namespace` | No | string | `CargoShip/Production` | **Required when enabled.** |
| `flush_interval` | No | duration | `30s` | How often metrics are flushed. |
| `batch_size` | No | int | `20` | Metrics per batch. |
| `region` | No | string | — | Defaults to `aws.region`. |
| `dry_run` | No | bool | `false` | Compute but don't publish metrics. |

### `logging`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `level` | No | string | `info` | One of `debug`, `info`, `warn`, `error`. |
| `structured` | No | bool | `false` | JSON structured logs. |
| `timestamp` | No | bool | `true` | Include timestamps. |
| `caller` | No | bool | `false` | Include caller file/line. |
| `output` | No | string | — | Log destination (default stderr). |

### `security`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `require_encryption` | **Yes** | bool | `false` | `upload`, `sync`, `create upload`, `migrate` and `ghostship run` refuse to run without a KMS key; `resume` refuses an upload started without one. |
| `allowed_regions` | No | list | — | Not enforced, so refused: see below. |
| `allowed_storage_classes` | No | list | six of the classes below (all but `GLACIER_IR`) | Not enforced, so refused, except the six-class list an older `setup` wrote, which is warned about: see below. |
| `max_file_size` | No | size | — | Not enforced, so refused: see below. |
| `blocked_extensions` | No | list | — | Not enforced, so refused: see below. |

These four read as policy, but no command enforces them: no file is left out for
its extension or size, and no region or storage class is refused. So a file that
sets any of them is refused, exit `2`, by six commands: `upload`, `sync`,
`create upload`, `resume`, `migrate` and `ghostship run`, with
`--ignore-budget` too, since they aren't budgets. The error names the keys:
remove them from the file. `require_encryption` is enforced and can stay. A
key set to a value that restricts nothing (no value, an empty list, or a
`max_file_size` of `0`) isn't refused: every command warns that nothing
enforces it and that it can be removed. A key of `security` this table doesn't
list stops every command with exit `2`, naming it and its line, since
v0.57.0: see [Which keys are read](#which-keys-are-read).

Before v0.46.0, `config --edit` wrote an example configuration into a new file,
and `config --generate` printed it with the advice to save it as
`~/.cargoship.yaml`. The example set `allowed_regions: [us-west-2, us-east-1]`,
`max_file_size: 10GB` and `blocked_extensions: [.exe, .bat, .sh]`. In a file
that came from it, those are refused like any other value, and the error says
where they may have come from: remove them.

`cargoship setup` before v0.42.0, and `config --show` before v0.41.1, saved the
whole configuration over the file, `allowed_storage_classes` with its six default
classes (`STANDARD`, `STANDARD_IA`, `ONEZONE_IA`, `INTELLIGENT_TIERING`,
`GLACIER`, `DEEP_ARCHIVE`) included. That list, in any order, is CargoShip's
own default and not a policy, so it isn't refused: every command warns that an
older setup wrote it, that nothing enforces it, and that it can be removed, and
`config --validate` counts it as a warning. A list with a class more or less is
refused. The list doesn't name `GLACIER_IR`, which came after it, so while it is
in the file, a write to `GLACIER_IR` is refused, exit `2`: from `--storage-class`,
`storage.default_storage_class`, a ghostship config's `s3_config.storage_class` or
a watch path's `storage_class`, or the class a resumed upload started in. A
resume is checked on the class it keeps, so one started in `STANDARD` isn't
refused for a `GLACIER_IR` default. `ghostship run --config-url` refuses a pulled
config that stores in `GLACIER_IR` before it saves it as the writer's baseline,
at start and on refresh, and runs the last config the writer adopted, with the
refusal in its heartbeat's `config_error`; a `--once` run then exits `1`. Only a
writer with no config to fall back to exits `2`. Remove the
list and the write proceeds. The warning says so, and `config --validate` reports
a `storage.default_storage_class` of `GLACIER_IR` beside the list as an error,
exit `2`. `upload --auto-tier` never picks `GLACIER_IR`, so it isn't refused.

Every other command only warns about the refused keys: those that write nothing
(`list`, `verify`, `restore`, a `sync --dry-run` or `migrate --dry-run`), and
`balance --execute` and `dataset prune`, which repack or rewrite what is already
stored. Every run's warning names each refused key as a policy nothing enforces,
which the writers refuse to run with; before v0.55.0 it listed them among the keys
that "have no effect", and then a writer refused
([#2628](https://github.com/scttfrdmn/cargoship/issues/2628)). `config --validate` reports each refused key as an error, exit `2`, and
each warned one as a warning. Before v0.54.0 they only drew the warning of keys nothing
reads, and the run went ahead
([#2318](https://github.com/scttfrdmn/cargoship/issues/2318)). To choose the
storage class, use `--storage-class` or `storage.default_storage_class`.

Valid storage classes: `STANDARD`, `STANDARD_IA`, `ONEZONE_IA`,
`INTELLIGENT_TIERING`, `GLACIER_IR`, `GLACIER`, `DEEP_ARCHIVE`.

### `cargohold`

Sharding settings ("CargoHold" is an old name for sharding) — see
[Multi-prefix sharding](/guides/features/sharding). None of these keys is read: set
`--shard-count`, `--shard-strategy` and `--compression-level` on the command
instead. The commands' own defaults are adaptive shards for `upload` (10 for
`sync`), `round-robin`, and content-aware compression.

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `enable` | No | bool | `true` | |
| `shard_count` | No | int | `10` | Shards (1–100). |
| `shard_strategy` | No | string | `hash` | One of `round-robin`, `hash`, `size`, `type`, `directory`, in any case (since v0.56.0, [#2958](https://github.com/scttfrdmn/cargoship/issues/2958)). |
| `compression_level` | No | int | `3` | Zstandard level (1–22). |

### `magika`

AI file-type detection — see [Magika AI file detection](/guides/features/magika).

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `enabled` | **Yes** | bool | `false` | Opt-in; requires `pip install magika`. |
| `binary_path` | **Yes** | string | — | Auto-discovered on `PATH` if empty. |
| `batch_size` | **Yes** | int | `100` | Files per Magika run: the scanner's batches, of up to 1,000 files, are split into runs of this many. `0` is the default, which `config --show` shows (before v0.57.0 it showed the value set, `0`). A negative value stops every command with exit `2`, and `config --validate` reports it; before v0.57.0 it was taken for the default. A whole number, unquoted: a fraction, a quoted number or a boolean stops every command with exit `2`; before v0.57.0, `1.5` was read as 1, `"100"` as 100 and `true` as 1 ([#3027](https://github.com/scttfrdmn/cargoship/issues/3027)). |
| `timeout` | **Yes** | duration | `30s` | Per-batch timeout, above zero. Any other value stops every command with exit `2`. |
| `enable_cache` | **Yes** | bool | `true` | Cache detection results. |
| `use_mime_type` | **Yes** | bool | `false` | Also record the MIME type Magika reports (`magika_mime`), beside the content label. |
| `include_scores` | **Yes** | bool | `false` | Include confidence scores. |

The four booleans are read as `security.require_encryption` is: `true` or
`false`, unquoted, with `yes`/`no` and `on`/`off` read the same. Any other
value, such as a quoted `"true"`, a `1` or an empty value, stops every command
with exit `2`, and `config --validate` reports it with exit `2` too. In v0.55.0
they were decoded loosely: a quoted `"true"` or a `1` turned detection on, and
`yes`, `on` or `off` stopped every command with exit `2`
([#2889](https://github.com/scttfrdmn/cargoship/issues/2889)).

### `cost_control.pricing`

Your contract pricing, applied on top of AWS's list prices (#1391). Every cost
`estimate`, the budget gate, the `cost` commands, `budget status` and the alerts
show is the **net** cost, with the list cost and the savings beside it, and
budgets are enforced on net. The rules, with examples, are on
[How CargoShip prices](/guides/cost/pricing#contract-pricing).

```yaml
format_floor: v0.58
cost_control:
  pricing:
    discounts:
      - name: EDP
        percent: 8
      - name: PPA archive
        percent: 15
        storage_classes: [GLACIER, DEEP_ARCHIVE]
        components: [storage, retrieval]
    price_overrides:
      DEEP_ARCHIVE:
        storage_per_gb_month: 0.0008
    egress_waiver:
      program: gdew
```

A commented version, with the budget store and `require_live_pricing`, is
[`examples/cargoship-pricing.yaml`](https://github.com/scttfrdmn/cargoship/blob/main/examples/cargoship-pricing.yaml).
A test keeps it to keys the CLI reads. `examples/cost-config.yaml` is the
internal `cargoship-cost` tool's config, not a `~/.cargoship.yaml`.

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `discounts` | **Yes** | list | none | Applied one after another, in order: 8% then 15% is 21.8% off. |
| `discounts[].name` | **Yes** | string | required | Named in estimates and kept in each cost record. Unique. |
| `discounts[].percent` | **Yes** | number | required | At least 0 and below 100. |
| `discounts[].storage_classes` | **Yes** | list | every class | Any spelling `--storage-class` takes (`deep-archive`). Can't be combined with `egress`, which has no class. |
| `discounts[].components` | **Yes** | list | all | `storage`, `requests`, `retrieval`, `egress`, `monitoring`. |
| `price_overrides.CLASS` | **Yes** | mapping | none | A storage class, and some of: `storage_per_gb_month`, `put_per_1000` (PUT, COPY, POST, LIST), `get_per_1000` (GET, SELECT), `retrieval_per_gb` (every tier), `monitoring_per_1000_objects`. USD, 0 or more. Net already: no discount applies on top. |
| `egress_waiver.program` | **Yes** | string | required | `gdew` (AWS's Global Data Egress Waiver) or `none`. See [egress waiver](/guides/cost/pricing#egress-waiver-gdew): AWS applies it at the payer account, and CargoShip can't check eligibility. |
| `egress_waiver.percent` | **Yes** | number | `100` | The share of internet egress waived, 0 to 100, after any egress discount. |
| `use_aws_pricing_api`, `currency`, `pricing_cache_duration` | No | | | Prices are live by default; `estimate --offline-pricing` uses the built-in table. |

A value CargoShip can't use stops every command with exit `2`, naming the key,
as a file that can't be parsed does; `config --validate` reports it with exit `2`
too. So does a key this table doesn't list, in `cost_control.pricing`, a discount,
an override or `egress_waiver`, named with its line and the keys allowed in its
place. Before v0.57.0 such a key was dropped, so a misspelled `storage_classes`
made a discount apply to every class
([#3022](https://github.com/scttfrdmn/cargoship/issues/3022)). The old discount
keys and `use_aws_pricing_api`, `currency` and `pricing_cache_duration` aren't
read, and are named on stderr, not refused. Credits are not discounts, and aren't
modelled.

## Validation

`cargoship config --validate` reads the file as the other commands read it, and
refuses, exit `2`, exactly what one of them refuses to run with: a file that
can't be parsed, a value a read key can't take (a boolean that isn't one, a
`magika.timeout` that isn't a duration above zero, a bad contract price), a
`storage.default_storage_class` S3 doesn't have (read as the writers read it, in
any case and with `-` for `_`), a relative `cost_control.upload_history_location`
or `budget_store_location`, a key under `cost_control`, `security` or `storage`
CargoShip doesn't know, and the keys the writers refuse (a budget, a
[`security` policy](#security) nothing enforces). Before v0.55.0 it decoded the
file its own way: it passed a `magika.timeout` of `0s`, which every command
refuses, and failed with exit `1`, before its report, on a
`security.require_encryption: yes` the commands read and enforce
([#2616](https://github.com/scttfrdmn/cargoship/issues/2616)). Before v0.52.0
`--validate` and `--show` refused `standard`, which every writer takes.

Its report starts with the file it read, and counts as a warning each config
file the search found and didn't read: a `./.cargoship.yaml` it
[skipped](#file-location), naming it and why, or a `.cargoship` file in
another format. When it skipped the file it would have read, it doesn't say
the configuration is valid: nothing checked that file, and none of its
settings apply. The commands run without it, so this is a warning, exit `0`.
In v0.55.0 the skip was said on stderr alone, and the report said
`Warnings: 0` and that the configuration is valid
([#2897](https://github.com/scttfrdmn/cargoship/issues/2897)).

It checks the values of the keys no command reads as well, and reports each
that isn't valid as a warning: `upload.max_concurrency` is positive (above 100
is a warning too), `upload.chunk_size` is a size, `metrics.namespace` is set when
metrics are enabled, `logging.level` is one of debug/info/warn/error,
`cargohold.shard_count` is 1–100, `shard_strategy` is one of
round-robin/hash/size/type/directory and `cargohold.compression_level` is 1–22.
Before v0.55.0 each of those was an error, exit `1`, though no command refuses
it. `--validate-detailed` adds the AWS credential and bucket access checks; a
failure of either is an error, exit `1`.

It ticks ✅ only beside a key from [Which keys are read](#which-keys-are-read).
The `upload`, `metrics`, `logging` and `cargohold` keys the file sets are
checked but shown with ℹ️ and "(not read)", since no command reads them; a
section the file sets none of says "None set". Before v0.53.0 every one of their
defaults was listed too, set or not
([#2217](https://github.com/scttfrdmn/cargoship/issues/2217)). Then it
lists the file's keys that have no effect, and apart from them the
[`security` policy keys](#security) the writers refuse (before v0.55.0 those were
among the keys with no effect,
[#2628](https://github.com/scttfrdmn/cargoship/issues/2628)), and its "Warnings: N" counts each of
them as well as each ⚠️ check. Before v0.52.0 those keys weren't counted, so a
file of unread keys could validate with "Warnings: 0" under the list of them, and
the defaults nothing reads were ticked
([#1630](https://github.com/scttfrdmn/cargoship/issues/1630)).

::: tip
`cargoship config --generate` prints the [format floor line](#format-floor) and
every key CargoShip reads, commented out, so you can start from a working file
rather than build one by hand. Write it to a new
file; don't redirect it over an existing config. It reads no file, so `--file`,
`--validate`, `--validate-detailed`, `--show`, `--edit` or `--format` with it is a
usage error (exit `2`); before v0.52.0 they were dropped.
:::

## See also

- [Config files & precedence](/guides/config/files)
- [Environment variables](/reference/environment-variables)
- [Interactive setup wizard](/guides/config/setup)
- Reference: [Configuration & context commands](/reference/commands/config)
