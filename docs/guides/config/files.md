# Config files & precedence

Most of the time you drive CargoShip with flags. For settings you'd otherwise
repeat on every run — your region, AWS profile, storage class and KMS key —
put them in a YAML config file instead. The `cargoship config` command generates,
inspects, and validates it. See the
[config command reference](/reference/commands/config) for the full flag list.

## What the file sets

CargoShip reads these keys from the config file. A flag on the command line always
wins over the file:

| Key | What it does |
|-----|--------------|
| `aws.region` | The region when `--region`, `AWS_REGION`, `AWS_DEFAULT_REGION` and the profile's region give none (the environment beats the file). See [how the region is chosen](/start/aws-setup#region). |
| `aws.profile` | The AWS profile when `AWS_PROFILE` and `AWS_DEFAULT_PROFILE` name none (and, on the few commands with an AWS `--profile NAME` flag, such as `analyze` and `balance`, when that isn't given). The global `--profile` flag is CPU profiling, not an AWS profile. |
| `storage.default_storage_class` | The default `--storage-class` of `upload`, `sync`, `create upload`, `migrate` and `ghostship run` (for `ghostship run`, a ghostship config's `s3_config.storage_class` or a watch path's `storage_class` wins over it). A class S3 doesn't have stops each of them with exit `2`, and the error names the key and the file. Before v0.51.0, `create upload`, `migrate` and `ghostship run` ignored it. |
| `storage.kms_key_id` | The default `--kms-key-id` of `upload`, `sync`, `create upload` and `migrate`. |
| `security.require_encryption` | When `true`, `upload`, `sync`, `create upload` and `migrate` refuse to run without a KMS key (from `--kms-key-id` or `storage.kms_key_id`), and `resume` refuses an upload that was started without one. Write `true` or `false` unquoted: any other value stops every command with exit `2`. |
| `storage.sse_encryption` | Only checked with `require_encryption`: `false` contradicts it, so the command refuses. |
| `magika.enabled`, `magika.binary_path`, `magika.batch_size`, `magika.timeout`, `magika.enable_cache`, `magika.use_mime_type`, `magika.include_scores` | [Magika file-type detection](/guides/features/magika). Any other key under `magika:` is unread. A value of the wrong type stops every command (exit `2`). |
| `cost_control.upload_history_location` | Turns on the [per-upload outcome history](/reference/commands/cost) and says where it's kept, when `CARGOSHIP_UPLOAD_HISTORY` is unset: `true` for the default file, or an absolute or `~/` path. Before v0.51.0 it was documented but not read. |
| `cost_control.budget_store_location` | The budget store the budget-checked commands enforce from, when `CARGOSHIP_BUDGET_STORE` is unset. See [where budgets are stored](/guides/cost/budgets#where-budgets-are-stored). |
| `cost_control.pricing.discounts`, `cost_control.pricing.price_overrides`, `cost_control.pricing.egress_waiver` | Your contract pricing (an EDP, a PPA, negotiated rates, a GDEW egress waiver). Every estimate, cost record and budget check is net of it, with the list and savings beside. See [contract pricing](/guides/cost/pricing#contract-pricing). |
| `cost_control.require_live_pricing` | When `true`, the budget gate refuses an upload it would price from CargoShip's built-in table rather than the AWS Price List. See [where the cost estimate's prices come from](/guides/cost/budgets#where-the-cost-estimate-s-prices-come-from). |

Every other key is accepted, and `config --validate` checks its value, but it has
**no effect**: no command reads it. So that a setting you rely on isn't silently
ignored, each run names the file's unread keys on stderr, and
`cargoship config --validate` lists them all (and still exits 0, so an existing
config keeps working).

The rest of `cost_control` is not read either. Budgets live in the budget store: set them with
`cargoship budget set <project> --cost USD --volume GB`, or `budget set --global`
for the org-wide ceiling. See [Budgets & volume quotas](/guides/cost/budgets).

## File locations

CargoShip searches these paths in order and uses the first that exists:

1. `~/.cargoship.yaml`
2. `~/.config/cargoship/.cargoship.yaml`
3. `./.cargoship.yaml` (current directory)

`.cargoship.yml` is accepted in each location too. Only the first file found is
used; files are not merged. So a project-local `./.cargoship.yaml` is read only
on a machine with neither `~/.cargoship.yaml` nor
`~/.config/cargoship/.cargoship.yaml`; where either exists, the local file is
ignored. `cargoship config --show` prints the file in use.

`--file` points `cargoship config` (for `--show`, `--validate` and `--edit`) at an
explicit file. Other commands have no flag for this: they always use the search
above.

The config file is **YAML only**. A `.cargoship.toml`, `.json` or other format
is ignored with a warning saying what to rename it to, and `--file` with a
non-YAML extension is a usage error.

If a YAML config exists but can't be read or parsed, every command refuses to
run (exit `2`), naming the file and the parse error. Running without it would
drop every key in it, `security.require_encryption` and the budget store
included. `cargoship config --validate` and `config --edit` still run, so you
can find and fix the problem; help and shell completion work too. With no
config file at all, commands use their defaults.

::: warning Changed in v0.47.0
Such a file used to be reported with a warning, then ignored for the run
([#1349](https://github.com/scttfrdmn/cargoship/issues/1349)). A syntax error
anywhere in the file turned off `security.require_encryption`, so `upload` and
`sync` ran without a KMS key.
:::

## Generate a starter config

```bash
cargoship config --generate
```

Prints an example configuration: every key CargoShip reads, commented out, so
saved as-is it changes nothing. Uncomment the keys you want. To keep it, save it to a new file
(`cargoship config --generate > cargoship-example.yaml`) and copy the keys you want
into your config, or run [`cargoship setup`](/guides/config/setup), which updates
your config and keeps what it doesn't ask about. Don't redirect it onto an existing
config: `>` empties the file before the example is written. A config with those
keys set looks like:

```yaml
aws:
  region: us-west-2
  profile: default
storage:
  default_storage_class: INTELLIGENT_TIERING
  kms_key_id: alias/archive
security:
  require_encryption: true
```

## Show the active configuration

```bash
cargoship config --show
cargoship config --show --format json
```

Prints the config file merged with the built-in default of every schema key,
with `secret_access_key` and `session_token` redacted. Default output is YAML;
`--format json` for machine parsing. It shows the file, not what a command will
end up using: it doesn't apply flags or environment variables such as
`AWS_REGION`, and most of the keys it lists are read by no command. To see which
keys take effect, run `cargoship config --validate`.

## Validate before you rely on it

```bash
# Syntax and schema check
cargoship config --validate --file ~/.cargoship.yaml

# Also verify AWS connectivity and bucket access
cargoship config --validate-detailed
```

`--validate` checks the file parses and its values are valid, and lists which of
its keys CargoShip reads and which have no effect. `--validate-detailed` does the
same and also tests your AWS credentials (before v0.51.0 it didn't read the
file on its own, so it reported a region the file sets as not set). It tests
bucket access only for a `storage.default_bucket` in the file, a key nothing
else reads, which is why it's shown with ℹ️ rather than ✅; use
`cargoship access-check s3://BUCKET/PREFIX` to check a bucket you actually use.
The summary's warning count is the number of ⚠️ lines above it.

## Editing

```bash
cargoship config --edit
```

Opens the config file in use in your default editor (`$EDITOR`): the one the
search above finds, or `--file`. With no config anywhere it creates
`~/.cargoship.yaml` from the example first. Without `$EDITOR` or `$VISUAL` it
tries `nano`, `vim`, `vi` and `emacs`, and on Windows `notepad` first.

## Best practices

::: tip
- **Generate, don't hand-write** the first config — `--generate` gets the schema right.
- **Keep machine-wide defaults in `~/.cargoship.yaml`**, per-project overrides in
  `./.cargoship.yaml`.
- **Keep credentials out of the file**: use the AWS credential chain (`AWS_PROFILE`,
  `aws configure`, an instance role). CargoShip doesn't read `aws.access_key_id`.
- **Run `--validate` when a setting seems ignored** — it lists the keys that have
  no effect.
- **Run `--validate-detailed` after edits** and before big jobs to catch bad
  credentials early.
:::

## See also

- [Environment variables](/reference/environment-variables) — the `CARGOSHIP_*` list.
- [Configuration schema](/reference/configuration) — every field explained.
- [Interactive setup wizard](/guides/config/setup) — guided first-time setup.
- [Budgets & volume quotas](/guides/cost/budgets) — budgets live in the budget store, not this file.
- Reference: [Configuration & context commands](/reference/commands/config).
