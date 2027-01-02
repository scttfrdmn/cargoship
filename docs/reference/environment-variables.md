# Environment variables

CargoShip reads the standard `AWS_*` variables (through the AWS SDK) and a short,
fixed list of its own `CARGOSHIP_*` variables. Everything else is set with flags,
or with the few [configuration-file keys](/reference/configuration#which-keys-are-read)
that are read.

::: info Precedence
A command-line flag always wins. For the region and the AWS profile, the
environment beats the config file. No config-file key can be set through an
environment variable: `CARGOSHIP_REGION`, `CARGOSHIP_LOG_LEVEL` and the like have
no effect.
:::

## AWS & standard variables

CargoShip uses your standard AWS credential chain — the same one the AWS CLI uses.
These are consumed by the AWS SDK, not read directly:

| Variable | Purpose |
|----------|---------|
| `AWS_REGION` | Region for every command; only `--region` overrides it. Without either, CargoShip uses `AWS_DEFAULT_REGION`, then the profile's region, then the config file's `aws.region`, then the bucket's own region, then `us-east-1`. |
| `AWS_DEFAULT_REGION` | Used when `AWS_REGION` is unset. |
| `AWS_PROFILE` | Named profile from `~/.aws/config` / `~/.aws/credentials`; a command's `--profile` overrides it, and it overrides the config file's `aws.profile`. |
| `AWS_ACCESS_KEY_ID` | Access key (when not using a profile or role). |
| `AWS_SECRET_ACCESS_KEY` | Secret key. |
| `AWS_SESSION_TOKEN` | Session token for temporary credentials. |
| `AWS_ENDPOINT_URL` | S3-compatible endpoint override (Wasabi, B2, MinIO), or a local emulator. `LOCALSTACK_ENDPOINT` is no longer read: set alone, without `AWS_ENDPOINT_URL`, it stops every command with exit `2`, `config --validate` and `cargoship-cost` included, saying to set `AWS_ENDPOINT_URL` instead, since the requests would go to AWS; only `config --show`, `--generate` and `--edit`, help and completion, which send none, run with it. Before v0.58.0 it was read when `AWS_ENDPOINT_URL` was unset ([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)). The endpoint must support S3's conditional writes (`If-None-Match`, `If-Match`); since v0.58.0 a manifest write it answers `NotImplemented` fails ([S3-compatible stores](/reference/limits#s3-compatible-stores)). |

CargoShip also honors a few standard tool/runtime variables:

| Variable | Purpose |
|----------|---------|
| `VISUAL` / `EDITOR` | Editor launched by `cargoship config --edit`: `VISUAL`, else `EDITOR`, each a command line with any arguments (`code --wait`), run as git runs it ([Editing](/guides/config/files#editing)). Before v0.56.0 `EDITOR` came first, and a value with arguments failed ([#2892](https://github.com/scttfrdmn/cargoship/issues/2892)). |
| `GOMEMLIMIT` / `GOGC` | Go runtime memory/GC tuning, respected if set. |
| `XDG_DATA_HOME` | Base directory for restore-job state, the budget store and the history files (see [Restoring](/guides/restoring)). |

See [AWS setup & credentials](/start/aws-setup) for the minimal IAM policy.

## CargoShip variables

These are the only `CARGOSHIP_*` variables CargoShip reads.

| Variable | Read by | Purpose |
|----------|---------|---------|
| `CARGOSHIP_WRITER_ID` | `upload`, `sync`, `ghostship run`, `ghostship init`, `ghostship iam-policy` | Default writer identity when `--writer-id` isn't given (for `ghostship run --config`, nor a fleet config's `writer_id`/`id`). `auto` derives one from the host. An explicit `--writer-id ""` while it is set is refused, exit `2`, on each of these commands, `ghostship run --config` included: the message names both, and says to unset the variable for the single-writer layout, or to drop the flag to use it. With the variable unset, `--writer-id ""` is no writer id, as before: `upload` and `sync` store in the single-writer layout, `iam-policy` scopes to the base prefix, and `init` and `run` refuse to run with no writer id (exit `2`). Before v0.56.0 the variable filled in an empty `--writer-id` without a word ([#2890](https://github.com/scttfrdmn/cargoship/issues/2890)). |
| `CARGOSHIP_BUDGET_STORE` | `budget`, `alerts`, `cost`, `dashboard`, `upload`, `create upload`, `migrate`, `sync`, `resume`, `ghostship run`, `fleet monitor` | Where the budget store lives when `--store` isn't given: a local path, or an `s3://…` URL to share budgets across machines. It overrides the config file's `cost_control.budget_store_location`. |
| `CARGOSHIP_SMTP_PASSWORD` | alert delivery | SMTP password for email alerts. |
| `CARGOSHIP_SLACK_WEBHOOK_URL` | alert delivery | Slack webhook URL. |
| `CARGOSHIP_WEBHOOK_URL` | alert delivery | Custom webhook URL. |
| `CARGOSHIP_GPG_PASSPHRASE` | `create keys` | Passphrase for the generated key, for non-interactive use. |
| `CARGOSHIP_UPLOAD_HISTORY` | upload, `cost history` | `1`/`true` (or a file path) records a metadata-only history of each upload's parameters and outcome. Off by default. Beats the config file's `cost_control.upload_history_location`, so `0`/`false` turns it off whatever the file sets. Since v0.55.0 `true` and `false` are read in any spelling the config file's boolean keys take (`True`, `yes`, `off`) ([#2664](https://github.com/scttfrdmn/cargoship/issues/2664)); before, any spelling but `1` and `true` was a relative path, so `True` kept the history in a file named `True` in the directory the command ran in, and `false` turned it on, in `./false`. |

::: warning Alert secrets come only from the environment
`cargoship alerts configure` never saves an SMTP password or a webhook URL. Every
process that sends alerts, such as a scheduled `fleet monitor`, needs the three
alert variables above in its own environment; without them a configured channel
delivers nothing. Passing the secret as a flag also leaves it in your shell
history.
:::

### Removed variables

The `CARGOSHIP_AGENT_*`, `CARGOSHIP_WATCH_PATHS`, `CARGOSHIP_DESTINATION`,
`CARGOSHIP_CONTROLLER_URL`, `CARGOSHIP_TLS_INSECURE` and `CARGOSHIP_AGENT_MODE`
variables were read only by the `cargoship-launch` agent and controller, which
were **removed in v0.20.0**
([#340](https://github.com/scttfrdmn/cargoship/issues/340)). Setting them has no
effect.

## See also

- [Configuration schema](/reference/configuration)
- [Config files & precedence](/guides/config/files)
- [AWS setup & credentials](/start/aws-setup)
