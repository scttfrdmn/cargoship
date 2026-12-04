# Command reference

Every user-facing `cargoship` command, grouped by task. The flag tables on these
pages are **generated directly from the CLI** of the release the page was built
from. The site's root pages track the newest release and `/dev/` tracks `main`
(switch with the version menu). If you run an older release,
`cargoship <command> --help` is the authority.

::: tip Generated reference
The synopsis, examples, and flag list for each command are produced by
`cargoship mddocs` from the live command tree and vendored into the docs. A CI
drift check fails if they fall out of sync, so what you read here is what the
binary actually accepts.
:::

## By task

| Page | Commands |
|------|----------|
| [Uploading & sync](/reference/commands/upload) | `upload`, `create upload`, `sync`, `migrate`, `resume` |
| [Fleet (ghostship)](/reference/commands/upload#fleet-ghostship) | `ghostship config-keygen`, `ghostship init`, `ghostship run`, `ghostship sign-config`, `ghostship validate-config`, `ghostship iam-policy`, `ghostship scuttle`, `fleet status`, `fleet monitor`, `fleet lock-status` |
| [Inspection & retrieval](/reference/commands/inspect) | `list`, `info`, `verify`, `access-check`, `balance`, `download`, `restore`, `restore jobs …`, `browse`, `shell`, `dataset …` |
| [Cost, budget & alerts](/reference/commands/cost) | `estimate`, `analyze`, `cost …`, `budget …`, `alerts …`, `lifecycle` |
| [DVC](/reference/commands/dvc) | `dvc stages`, `dvc status`, `dvc export` |
| [Configuration & context](/reference/commands/config) | `config`, `setup`, `context …` |
| [Destructive operations](/reference/commands/destructive) | `delete`, `scuttle`, and every other command that removes data |
| [Diagnostics & utilities](/reference/commands/diagnostics) | `benchmark`, `dashboard`, `profile …`, `create keys`, `metrics` |
| [Global flags](/reference/commands/global-flags) | flags available on every command |

## Addressing an upload

Commands name an upload in one of three ways:

| Form | Commands |
|------|----------|
| The S3 URL `upload` prints, `s3://BUCKET/PREFIX/uploads/UPLOAD_ID` | `info`, `list`, `verify`, `delete`, `cost upload`, `balance`, `download`, `restore`, `browse`, `shell`, `dvc …` |
| Flags: `--bucket BUCKET --prefix PREFIX --upload-id UPLOAD_ID` | `info`, `list`, `verify`, `delete` and `cost upload` (the URL form was added to `list` and `delete` in v0.46.0, and to `cost upload` in v0.51.0). Before v0.51.0, `cost upload`'s `--prefix` defaulted to `cargoship`; like every other command's, it now defaults to empty, the bucket root. |
| A dataset: the prefix URL `s3://BUCKET/PREFIX` plus `--dataset-id ID` | `dataset …`, and `restore` or `browse` with `--dataset-id` |

An upload ID is the UTC date and 16 hex digits, such as `20261203-9f3a6c2e1b0d4f57`
(8 for an upload made before v0.51.0, such as `20260721-a1b2c3d4`).
With `--quiet`, `upload` prints nothing, so find an ID later with
`aws s3 ls s3://BUCKET/PREFIX/uploads/`, or for `sync` datasets with
`cargoship dataset list s3://BUCKET/PREFIX`.

## Other references

- [Exit codes](/reference/exit-codes)
- [Environment variables](/reference/environment-variables)
- [Configuration schema](/reference/configuration)
- [Limits and sizing](/reference/limits)
- [CargoShip vs. other tools](/reference/comparison)
- [Recovery & operations runbook](/reference/recovery)
- [Troubleshooting](/reference/troubleshooting) · [FAQ](/reference/faq)
- [Glossary](/reference/glossary) · [Cheat sheet](/reference/cheatsheet)

Looking for the on-disk format instead of commands? See the
[Archive & Manifest Format Spec](/reference/format/).
