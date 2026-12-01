# Python dvc-cargoship plugin

`dvc-cargoship` is a [DVC](https://dvc.org) remote plugin that routes cache
operations through CargoShip. It registers a `cargoship://` URL scheme (via
[fsspec](https://filesystem-spec.readthedocs.io/)). `dvc push` runs
`cargoship upload` for the cache files, batching small ones into one upload, and
`dvc pull` runs `cargoship restore`.

::: danger Not working with current CargoShip releases
Checked against CargoShip v0.46.0, the plugin's calls into the `cargoship` binary
don't work, so don't rely on it for data you need:

- **Listing and pull fail.** The plugin passes the remote's `s3://bucket/prefix` to
  `cargoship info` and `cargoship restore`, which need an
  `s3://bucket/prefix/uploads/<upload-id>` URL. `info` exits 2, so the plugin sees
  an empty remote, and `restore` fails.
- **Small files can be pushed as nothing.** Files below `small_file_threshold` are
  staged as symbolic links, and `cargoship upload` skips symbolic links. A batched
  push can therefore finish successfully having stored no files. Setting
  `small_file_threshold 0` turns batching off, so each file is copied and uploaded
  on its own.

Until this is fixed, use DVC's own `s3://` remote for `dvc push`/`dvc pull`, and the
[Go `dvc` command](/guides/dvc/command) to archive a DVC project with CargoShip.
:::

::: warning Stock DVC may reject the URL scheme
DVC validates remote URLs against a built-in schema, so `dvc remote add` or
`dvc push` may refuse `cargoship://` with a configuration error even with the
plugin installed. Upstream declined to make that schema pluggable
([treeverse/dvc#9711](https://github.com/treeverse/dvc/issues/9711), closed as
**not planned** in March 2024), so strict validation may need a patched DVC build
indefinitely. The plugin declares support for DVC 3.x (`dvc>=3.0,<4.0`).
:::

## Requirements

- Python 3.11+ (the package's `requires-python`)
- DVC 3.x (`pip install dvc`)
- The CargoShip binary on PATH ([releases](https://github.com/scttfrdmn/cargoship/releases))
- AWS credentials accessible to the CargoShip binary (env vars, `~/.aws/credentials`, or an IAM role)

## Installation

```bash
pip install dvc-cargoship
```

## Quick start

```bash
# 1. Initialize a DVC project (if not already done)
dvc init

# 2. Add the CargoShip remote
dvc remote add -d myremote cargoship://my-bucket/dvc-cache

# 3. Push and pull data
dvc push
dvc pull
```

## Configuration

Set options with `dvc remote modify myremote OPTION VALUE`:

| Option | Default | Description |
|--------|---------|-------------|
| `small_file_threshold` | `10MB` | Files smaller than this are batched into a single CargoShip upload. Accepts bytes or a size string (`10MB`, `512KB`, `1GB`). Set to `0` to disable batching (see the warning above). |
| `download_workers` | `4` | Parallel threads for `dvc pull` operations. |
| `cargoship_bin` | `cargoship` | Name or absolute path of the CargoShip binary (useful when it is not on PATH). |
| `project_id` | *(none)* | Project ID for cost tracking. Uploads tagged with this ID appear in `cargoship budget status`. |
| `enable_budget_check` | `false` | When `true`, checks the project budget before each upload and raises an error if exceeded. Requires `project_id`. |

```bash
dvc remote modify myremote small_file_threshold 50MB
dvc remote modify myremote download_workers 8
dvc remote modify myremote cargoship_bin /usr/local/bin/cargoship
```

## Migrating from the native S3 remote

The bucket and prefix can stay the same — only the URL scheme changes from
`s3://` to `cargoship://`. The two remotes store data differently, though: DVC's
`s3://` remote keeps one object per cache file, while CargoShip stores uploads
under `uploads/<upload-id>/`. Switching remotes means pushing everything again, and
rolling back means re-adding the S3 remote and pushing again. Given the warning at
the top of this page, don't remove your S3 remote.

```bash
pip install dvc-cargoship
dvc remote add cs-remote cargoship://my-bucket/dvc-cache
dvc remote default cs-remote
dvc push --all-branches --all-tags
git add .dvc/config && git commit -m "chore: add a CargoShip DVC remote"
```

## Budget integration

CargoShip records an estimated cost per project and refuses uploads that would
exceed a budget. Set a budget, then point the remote at that project:

```bash
cargoship budget set my_research_data --cost 500
dvc remote modify myremote project_id my_research_data
dvc remote modify myremote enable_budget_check true
```

With `project_id` set, every `cargoship upload` the plugin runs passes
`--project`, so CargoShip itself refuses an upload that would exceed the budget.
`enable_budget_check` adds a check of its own first: the plugin reads
`cargoship budget status PROJECT --json` and, if the project is over budget, raises
`DVCBudgetExceededError`. With `project_id`
set, the cost records of DVC uploads are tagged `dvc_cache=true`,
`dvc_operation=push|pull` and `dvc_project=PROJECT`, so you can separate DVC
spend from direct uploads. Without a project there are no cost records to tag,
so the plugin passes no tags:

```bash
cargoship budget status my_research_data
cargoship cost projects
```

## Limitations

- **The warnings at the top of this page** — listing, pull and batched small-file
  push don't work with CargoShip v0.46.0, and stock DVC may reject the URL scheme.
- **Immutable archives** — CargoShip archives cannot be modified, so `dvc gc` is
  not supported and `rm()` raises `NotImplementedError`.
- **In-remote copy** — `copy()` is not implemented; DVC's content-hash
  deduplication rarely needs it.
- **Local staging copies** — each file pushed outside a batch is first copied into
  a temporary directory, so a push needs free local disk for the largest file.


## See also

- [DVC integration overview](/guides/dvc/).
- [Go `dvc` command](/guides/dvc/command).
- [Budgets & volume quotas](/guides/cost/budgets).
- Reference: [DVC commands](/reference/commands/dvc).
