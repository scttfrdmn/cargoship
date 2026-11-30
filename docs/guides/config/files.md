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
| `aws.region` | The region, after `--region` and before `AWS_REGION`, `AWS_DEFAULT_REGION` and the profile's region. See [how the region is chosen](/start/aws-setup#region). |
| `aws.profile` | The AWS profile, after a command's `--profile` and before `AWS_PROFILE`. |
| `storage.default_storage_class` | The default `--storage-class` of `upload` and `sync`. |
| `storage.kms_key_id` | The default `--kms-key-id` of `upload`, and the SSE-KMS key `sync` stores data under (`sync` has no flag for it). |
| `security.require_encryption` | When `true`, `upload` and `sync` refuse to run without a KMS key (from `--kms-key-id` or `storage.kms_key_id`). |
| `storage.sse_encryption` | Only checked with `require_encryption`: `false` contradicts it, so the command refuses. |
| `magika.*` | [Magika file-type detection](/guides/features/magika). |

Every other key is accepted, and `config --validate` checks its value, but it has
**no effect**: no command reads it. So that a setting you rely on isn't silently
ignored, each run names the file's unread keys on stderr, and
`cargoship config --validate` lists them all (and still exits 0, so an existing
config keeps working).

`cost_control` is not read either. Budgets live in the budget store: set them with
`cargoship budget set <project> --cost USD --volume GB`, or `budget set --global`
for the org-wide ceiling. See [Budgets & volume quotas](/guides/cost/budgets).

## File locations

CargoShip searches these paths in order and uses the first that exists:

1. `~/.cargoship.yaml`
2. `~/.config/cargoship/.cargoship.yaml`
3. `./.cargoship.yaml` (current directory)

`.cargoship.yml` is accepted in each location too. A project-local
`./.cargoship.yaml` is handy for per-dataset defaults committed alongside the
data. Point at an explicit file anywhere with `--file`.

The config file is **YAML only**. A `.cargoship.toml`, `.json` or other format
is ignored with a warning saying what to rename it to, and `--file` with a
non-YAML extension is a usage error. If a YAML config exists but can't be
parsed, CargoShip says so instead of silently running without it.

## Generate a starter config

```bash
cargoship config --generate
```

Prints an example configuration with the common sections filled in and
commented. To keep it, save it to a new file
(`cargoship config --generate > cargoship-example.yaml`) and copy the keys you want
into your config, or run [`cargoship setup`](/guides/config/setup), which updates
your config and keeps what it doesn't ask about. Don't redirect it onto an existing
config: `>` empties the file before the example is written. It covers AWS (region, profile), storage/upload optimization,
metrics, logging and security. Most of those keys aren't read (see
[What the file sets](#what-the-file-sets)), so delete the ones you don't need. A
config that sets only keys CargoShip reads looks like:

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

Prints the fully-resolved configuration — after precedence is applied — so you
can confirm what CargoShip will actually use. Invaluable when a flag or env var
isn't taking effect as expected. Default output is YAML; `--format json` for
machine parsing.

## Validate before you rely on it

```bash
# Syntax and schema check
cargoship config --validate --file ~/.cargoship.yaml

# Also verify AWS connectivity and bucket access
cargoship config --validate-detailed
```

`--validate` checks the file parses and matches the schema. `--validate-detailed`
goes further and confirms credentials work and target buckets are reachable —
worth running once after editing before a large batch job.

## Editing

```bash
cargoship config --edit
```

Opens the config file in use in your default editor (`$EDITOR`): the one the
search above finds, or `--file`. With no config anywhere it creates
`~/.cargoship.yaml` from the example first.

## Best practices

::: tip
- **Generate, don't hand-write** the first config — `--generate` gets the schema right.
- **Keep machine-wide defaults in `~/.cargoship.yaml`**, per-project overrides in
  `./.cargoship.yaml`.
- **Keep credentials out of the file**: use the AWS credential chain (`AWS_PROFILE`,
  `aws configure`, an instance role). CargoShip doesn't read `aws.access_key_id`.
- **Run `--show` when a setting seems ignored** — it reveals exactly what won after
  precedence.
- **Run `--validate-detailed` after edits** and before big jobs to catch bad
  credentials or bucket names early.
:::

## See also

- [Environment variables](/reference/environment-variables) — the `CARGOSHIP_*` list.
- [Configuration schema](/reference/configuration) — every field explained.
- [Interactive setup wizard](/guides/config/setup) — guided first-time setup.
- [Budgets & volume quotas](/guides/cost/budgets) — global cost-control settings.
- Reference: [Configuration & context commands](/reference/commands/config).
