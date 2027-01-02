# Configuration schema

CargoShip reads a few settings from a YAML configuration file, so you don't have
to repeat them on every command. Only the keys listed under
[Which keys are read](#which-keys-are-read) change what a command does, and a file
that sets any other key is refused. A command-line flag wins
over the file, and for the region and AWS profile so does the
[environment](/reference/environment-variables). See
[Config files & precedence](/guides/config/files).

```bash
cargoship config --generate > new.yaml # an annotated example; merge it into your file by hand
cargoship config --show                # print the loaded configuration
cargoship config --validate            # validate the active config
cargoship config --validate-detailed   # also check the AWS credentials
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
`storage.default_storage_class`, and a key CargoShip doesn't read is named in
lower case when it is refused. The names under
`cost_control.pricing.price_overrides` (storage classes) keep the case you wrote.

A mapping that sets a key CargoShip reads twice in two cases (`aws:` and `AWS:`,
or `kms_key_id` and `KMS_Key_ID`) stops every command with exit `2`, and
`config --validate` reports it with exit `2` too (before v0.55.0, exit `1`). That includes keys a `<<` merge
brings in, so a price override `{<<: *glacier_rates, storage_per_gb_month: 0.001}`
is refused when the rates it merges spell the key `Storage_Per_GB_Month`. Before v0.52.0 the commands read keys only in lower case, while
`config --validate` read them whatever their case. So
`Default_Storage_Class: glacierr` failed validation, while the commands stored
their data in `STANDARD` and warned that the key had no effect
([#1614](https://github.com/scttfrdmn/cargoship/issues/1614)).

Only these keys change what a command does; a command-line flag wins over each:

| Key | What it does |
|-----|--------------|
| `aws.region` | The region when `--region`, `AWS_REGION`, `AWS_DEFAULT_REGION` and the profile's region give none (the environment beats the file). See [how the region is chosen](/start/aws-setup#region). |
| `aws.profile` | The AWS profile when `AWS_PROFILE` and `AWS_DEFAULT_PROFILE` name none, and, on the few commands with an AWS `--profile NAME` flag (such as `analyze` and `balance`), when that isn't given. The global `--cpu-profile` is CPU profiling; the global `--profile`, its deprecated alias from v0.56.0, is gone since v0.58.0. |
| `storage.default_storage_class` | The default `--storage-class` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run` (for `ghostship run`, a ghostship config's `s3_config.storage_class` or a watch path's `storage_class` wins over it). A class S3 doesn't have stops each of them with exit `2`, and the error names the key and the file. Before v0.51.0, `create upload`, `migrate` and `ghostship run` ignored it. |
| `storage.kms_key_id` | The default `--kms-key-id` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run` (for `ghostship run`, its `--kms-key-id` or a ghostship config's `s3_config.kms_key_id` wins over it). Before v0.51.0, `create upload`, `migrate` and `ghostship run` ignored it. |
| `security.require_encryption` | When `true`, `upload`, `sync`, `create upload`, `migrate` and `ghostship run` refuse to run without a KMS key (exit `2`), and `resume` refuses an upload that was started without one. The key can come from `--kms-key-id` or `storage.kms_key_id`, and for `ghostship run` also from its config's `s3_config.kms_key_id`. Before v0.51.0, `create upload`, `migrate`, `resume` and `ghostship run` ignored it. `true` or `false`, unquoted (`yes`/`no` and `on`/`off` read the same): any other value (a quoted `"true"`, `1`, an empty value) stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. Before v0.55.0 `config --validate` exited `1` on it, and also on `yes` or `on`, which the commands read and enforce. Since v0.55.0 a quoted `"yes"`, `"on"` or `"off"`, or one tagged `!!str`, is refused like a quoted `"true"` ([#2664](https://github.com/scttfrdmn/cargoship/issues/2664)); before, it was read as a boolean. A value tagged `!!bool` is read by its spelling, quoted or not, in this key and in every other: `!!bool "true"` is `true` and `!!bool off` is `false`. Before v0.56.0 only `true` and `false` (`True`, `FALSE`, …) were read under the tag, and `!!bool off`, `!!bool yes` or another YAML 1.1 spelling under it stopped every command with exit `2` ([#2940](https://github.com/scttfrdmn/cargoship/issues/2940)). |
| `storage.sse_encryption` | Only checked with `require_encryption`: `false` contradicts it, so the command refuses (exit `2`), and `config --validate` reports the pair as an error, exit `2`. `true` or `false`, unquoted (`yes`/`no` and `on`/`off` read the same); any other value, a quoted one included, stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. Before v0.55.0 a quoted `"no"` or `"off"` was read as `false`. |
| `magika.*` | [Magika file-type detection](/guides/features/magika) (see [`magika`](#magika)): `enabled`, `binary_path`, `batch_size`, `timeout`, `enable_cache`, `use_mime_type` and `include_scores`, in any case (`Magika:` / `Enabled:` is read; before v0.52.0 it was applied but listed as unread). Any other key under `magika:` is refused, as below. A value of the wrong type, a `timeout` that isn't a duration above zero, or a negative `batch_size` (since v0.57.0), stops every command with exit `2`, whether or not `enabled` is set, and `config --validate` reports it with exit `2` too. Before v0.55.0 `config --validate` passed a `timeout` of `0s`, or one that isn't a duration when `enabled` was off, and refused a `batch_size` below 1, which the detector takes as the default. |
| `cost_control.upload_history_location` | Turns on the per-upload outcome history (`cargoship cost history`) and says where it's kept, when `CARGOSHIP_UPLOAD_HISTORY` is unset: `true` for the default file, `false` for none, or an absolute or `~/` path. A boolean is read in any spelling the boolean keys take (`True`, `yes`, `on`); before v0.55.0 only `true` was, and `True` was read as a relative path. A quoted value is a path, unless it is tagged `!!bool` (`!!bool "false"` turns the history off; before v0.55.0 it was the path `false`). A relative path stops `cost history` with exit `2`, and `upload` records no history and warns; `config --validate` reports it as an error, exit `2`, or as a warning when `CARGOSHIP_UPLOAD_HISTORY` is set (before v0.55.0 it didn't check it). Before v0.51.0 the key was documented but not read. |
| `cost_control.budget_store_location` | The budget store that `upload`, `create upload`, `migrate`, `sync`, `resume` and `ghostship run` enforce budgets from, and that `budget` (without `--store`), `alerts`, the `cost` reports, `dashboard` and `fleet monitor` use. `CARGOSHIP_BUDGET_STORE` overrides it. An absolute path, `~/path`, or `s3://bucket/prefix`; anything else is a usage error (exit `2`), and `config --validate` reports it as an error, exit `2`, or as a warning when `CARGOSHIP_BUDGET_STORE` is set. See [where budgets are stored](/guides/cost/budgets#where-budgets-are-stored). |
| `cost_control.pricing.discounts` | Contract discounts, such as an EDP or a PPA: a list of `{name, percent, storage_classes, components}` taken off list prices one after another. Every cost estimate, cost record and budget check is net of them, with the list and savings beside. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.pricing.price_overrides` | Fixed negotiated rates per storage class, which replace the list price and take no discount on top. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.pricing.egress_waiver` | `{program: gdew, percent: 100}`: AWS's Global Data Egress Waiver, applied at your payer account. The restore and browse estimate of data transfer out is then net of it. See [`cost_control.pricing`](#cost-control-pricing). |
| `cost_control.require_live_pricing` | `true` or `false`, unquoted (default `false`; `yes`/`no` and `on`/`off` read the same). When `true` and a cost budget applies, the budget gate of those same commands refuses an upload whose cost estimate takes a price from CargoShip's built-in table, or fails, instead of enforcing the budget on it. Any other value stops every other command with exit `2`, and `config --validate` reports it with exit `2` too. See [where the cost estimate's prices come from](/guides/cost/budgets#where-the-cost-estimate-s-prices-come-from). |

Every other key is refused. A file that sets a key CargoShip doesn't read, in
any section or at the top level, stops every command with exit `2` before it
does anything, naming each such key, its line and the file, as a file that
can't be parsed does: remove the key, or rename it to the key you meant
(`cargoship config --generate` lists every key CargoShip reads).
`config --validate` and `config --show` report it with exit `2` too, and
`cargoship setup` won't write over such a file. This covers a misspelled key
(`aws.regoin`, `magika.enabeld`), a key of another tool or of an older release
(`upload.max_concurrency`, `storage.default_bucket`, the old `storage.storage_class`),
a budget (`cost_control.max_budget`, `project_budgets`; budgets live in the budget
store, set with `cargoship budget set`), the old discount keys under
`cost_control.pricing` (`global_discount` and the rest), and the
[`security` policy keys](#security) nothing enforces (`allowed_regions`,
`allowed_storage_classes`, `max_file_size`, `blocked_extensions`), whatever their
value. Before v0.58.0 most of these were only named on stderr, or refused only by
the commands they mattered to: a budget by the budget-checked commands, a
policy by the writers, and a misspelling only under `cost_control`, `security` or
`storage` ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).

YAML anchors, aliases (`*name`) and `<<` merge keys work for every key above, as
in any YAML reader, between keys CargoShip reads: `storage: {sse_encryption: &on true}`
with `security: {require_encryption: *on}` sets both, and one price override can
merge another's rates (`DEEP_ARCHIVE: {<<: *glacier_rates}`). Before
v0.52.0 a key reached through either was silently not read
([#1644](https://github.com/scttfrdmn/cargoship/issues/1644)), so
`require_encryption: true` set through an alias wasn't enforced. A list or a
mapping where one of these keys takes one value (`kms_key_id: [alias/lab]`), or a
section set to a value (`security: true`), stops every command with exit `2`,
naming the key and its line, as a file that can't be parsed does; `config --validate`
reports it with exit `2` too. So does an alias of a mapping it's inside (`a: &a {b: *a}`),
which YAML readers refuse too, and a file that expands to more than 10,000 keys,
merged mappings and list items, counting what an alias names at each use.

Every key, where the file writes it and wherever an alias or a merge brings it,
must be one CargoShip reads, whatever anchor it carries. A key a merge or an
alias brings into a section is that section's: it is read when the section
reads it, and refused otherwise, as a key written there is. So
`security: &s {require_encryption: true, region: us-east-1}` aliased as `aws: *s`
is refused, since `aws` doesn't read `require_encryption` and `security`
doesn't read `region`, and the refusal says to share into each section only the
keys it reads. An anchor under a name CargoShip doesn't read, such as
`common: {t: &t true}` with `security: {require_encryption: *t}`, or
`defaults: &d` merged into `aws`, is refused where it is written, as any such key
is, though a key CargoShip reads uses it. Before v0.58.0 it was read through its
uses as a template and not named, so a misspelled section's key
(`securty: {require_encryption: &t true}`) passed where `storage.sse_encryption`
aliased it, and set no requirement.

Each key is matched whole, one level at a time. A key whose name holds a dot is
one key, which CargoShip doesn't read: `security: {"require_encryption.enabled": true}`
and a top-level `"security.require_encryption": true` are refused, each named as
the file writes it (`security."require_encryption.enabled"`), where before
v0.58.0 the first was taken for a key under `require_encryption` and set
nothing, and the second was read as `security.require_encryption`.

## Schema

The file has the format floor line and five top-level sections, each with only
the keys below. Defaults below are what the commands use when a key is omitted.
`config --show` prints these keys, with those defaults for the ones the file
doesn't set. Before v0.58.0 the schema also had `upload`, `metrics`, `logging` and
`cargohold` sections and more keys under `aws`, `storage`, `security` and
`cost_control.pricing`, which no command read; a file that sets one is now
refused ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)).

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

Credentials come from the AWS credential chain (environment, profile, role), and
an S3-compatible endpoint from [`AWS_ENDPOINT_URL`](/reference/environment-variables),
never from the file.

### `storage`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `default_storage_class` | **Yes** | string | — | Default `--storage-class` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run`. |
| `kms_key_id` | **Yes** | string | — | Default `--kms-key-id` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run`. |
| `sse_encryption` | **Yes** | bool | `true` | Checked only with `security.require_encryption` (`false` contradicts it). S3 always encrypts new objects. |

### `security`

| Key | Read | Type | Default | Notes |
|-----|------|------|---------|-------|
| `require_encryption` | **Yes** | bool | `false` | `upload`, `sync`, `create upload`, `migrate` and `ghostship run` refuse to run without a KMS key; `resume` refuses an upload started without one. |

The `security` keys `allowed_regions`, `allowed_storage_classes`,
`max_file_size` and `blocked_extensions`, which read as policy but which no
command enforces, are refused as any other key CargoShip doesn't read is, by
every command, whatever their value: see [Which keys are read](#which-keys-are-read).
Before v0.58.0 the six writers refused them (`upload`, `sync`, `create upload`,
`resume`, `migrate` and `ghostship run`) and every other command only warned
([#2318](https://github.com/scttfrdmn/cargoship/issues/2318)). A key set to a
value that restricts nothing, and the six-class `allowed_storage_classes` list
that `cargoship setup` wrote before v0.42.0 (and `config --show` before
v0.41.1), were only warned about, and that list refused a write to `GLACIER_IR`.
Each is refused now too: remove it from the file. To choose the storage class,
use `--storage-class` or `storage.default_storage_class`.

Valid storage classes: `STANDARD`, `STANDARD_IA`, `ONEZONE_IA`,
`INTELLIGENT_TIERING`, `GLACIER_IR`, `GLACIER`, `DEEP_ARCHIVE`.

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

A value CargoShip can't use stops every command with exit `2`, naming the key,
as a file that can't be parsed does; `config --validate` reports it with exit `2`
too. So does a key this table doesn't list, in `cost_control.pricing`, a discount,
an override or `egress_waiver`, named with its line and the keys allowed in its
place. Before v0.57.0 such a key was dropped, so a misspelled `storage_classes`
made a discount apply to every class
([#3022](https://github.com/scttfrdmn/cargoship/issues/3022)). Since v0.58.0 that
includes the old discount keys (`global_discount`, `service_discounts`,
`custom_pricing`, `reserved_instance_discounts`, `savings_plans_discounts`,
`enterprise_discount`) and `cargoship-cost`'s `use_aws_pricing_api`, `currency`
and `pricing_cache_duration`, which no release read and which were only named on
stderr ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)). Prices are
live by default; `estimate --offline-pricing` uses the built-in table. Credits
are not discounts, and aren't modelled.

## Validation

`cargoship config --validate` reads the file as the other commands read it, and
refuses, exit `2`, exactly what one of them refuses to run with: a file that
can't be parsed, a value a read key can't take (a boolean that isn't one, a
`magika.timeout` that isn't a duration above zero, a bad contract price), a
`storage.default_storage_class` S3 doesn't have (read as the writers read it, in
any case and with `-` for `_`), a relative `cost_control.upload_history_location`
or `budget_store_location`, and a key CargoShip doesn't read, in any section or
none (since v0.58.0; before, it refused one only under `cost_control`,
`security` or `storage`, a budget and a [`security` policy](#security), and
listed the rest as warnings). Before v0.55.0 it decoded the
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

`--validate-detailed` adds the AWS credential check; a failure is an error,
exit `1`. Before v0.58.0 it also tested access to a `storage.default_bucket`, a
key nothing else read.

It shows only the keys from [Which keys are read](#which-keys-are-read). Before
v0.58.0 it also showed the `upload`, `metrics`, `logging` and `cargohold` keys
the file set, with ℹ️ and "(not read)", and listed the keys with no effect, a
warning each.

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
