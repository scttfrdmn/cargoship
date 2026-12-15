# Python dvc-cargoship plugin

`dvc-cargoship` is a [DVC](https://dvc.org) remote plugin that routes cache
operations through CargoShip. It registers a `cargoship://` URL scheme (via
[fsspec](https://filesystem-spec.readthedocs.io/)). `dvc push` runs
`cargoship upload` for the cache files, batching small ones into one upload, and
`dvc pull` runs `cargoship restore`.

Every push is one CargoShip upload under `s3://bucket/prefix/uploads/<upload-id>`,
holding each file at its cache key (`files/md5/ab/cdef…`). The remote's contents
are all of those uploads together. To list the remote, the plugin runs
`cargoship dataset list` and reads each upload's manifest with `cargoship info`. A
pull restores each file from the upload that holds it. After each push, the plugin
reads back the manifest it wrote, and fails if any staged file is missing from it.

::: warning Plugin releases before #1240 don't work
The plugin used to pass the remote's `s3://bucket/prefix` to `cargoship info`
and `cargoship restore`, which need an upload's URL. Listing therefore always
came back empty and pulls failed. It also staged small files as symbolic links,
which `cargoship upload` skips, so a batched push could store nothing and still
succeed. The plugin in this repository is fixed. CI tests it against the
`cargoship` binary built from the same commit, on the Substrate S3 emulator.

A remote at the root of a bucket (`cargoship://my-bucket`, with no prefix) needs
CargoShip v0.47.0 or later, where `restore` accepts the bucket-root URL
`s3://bucket/uploads/<upload-id>` (#1238).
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
| `small_file_threshold` | `10MB` | Files smaller than this are batched into a single CargoShip upload. Accepts bytes or a size string (`10MB`, `512KB`, `1GB`). Set to `0` to disable batching. |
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
cargoship budget set my_research_data --cost 500 --period monthly   # $500 a calendar month (UTC)
dvc remote modify myremote project_id my_research_data
dvc remote modify myremote enable_budget_check true
```

A new budget counts its cost per calendar month (UTC) unless you pass `--period`
(`yearly`, or `fixed` with `--start` and `--end`); see
[Budget windows](/guides/cost/budgets#budget-windows).

With `project_id` set, every `cargoship upload` the plugin runs passes
`--project`, so CargoShip itself refuses an upload that would exceed the budget
in its window.
`enable_budget_check` adds a check of its own first: the plugin reads
`cargoship budget status PROJECT --json`, and raises `DVCBudgetExceededError`
when what accrued in the budget's window so far (`window_accrued.net_cost`) is
over `max_budget`, or would be with the push's estimate. CargoShip's own check
also counts the data already stored, kept to the window's end, so it can
refuse a push this one allows. Before v0.53.0 the plugin compared the project's
cumulative `current_spend`, its recorded spend since its first record, so on a
monthly, quarterly or yearly budget it could refuse a push that CargoShip's own
check would allow ([#2237](https://github.com/scttfrdmn/cargoship/issues/2237)).

When `budget status` gives no `window_accrued`, the plugin warns with a
`BudgetWindowWarning` that says why, and checks the cumulative `current_spend`
and `over_budget` instead, as before. That happens when the accrual ledger
can't be used, and then CargoShip itself refuses an upload under a cost budget
until it can ([The budget gate](/guides/cost/budgets#the-budget-gate)). It also
happens with a `cargoship` binary older than v0.52.0, whose budgets have no
window.

With `project_id` set, the cost records of DVC uploads are tagged `dvc_cache=true`,
`dvc_operation=push|pull` and `dvc_project=PROJECT`, so you can separate DVC
spend from direct uploads. Without a project there are no cost records to tag,
so the plugin passes no tags:

```bash
cargoship budget status my_research_data
cargoship cost projects
```

## A plaintext manifest is refused

Since v0.51.0, `cargoship restore` refuses an upload whose data is under a KMS
key and whose plaintext manifest isn't stored under that key, since it may have
replaced an encrypted one (see
[Plaintext manifests over KMS-encrypted data](/project/security#plaintext-manifests-over-kms-encrypted-data)).
A `dvc pull` of a file from such an upload fails with the error `restore`
printed. The plugin has no option to pass `--trust-plaintext-manifest`. Since
v0.54.0 the same goes for an encrypted manifest sealed under another key than
the version it builds on, as after a key rotation, which `restore` takes
`--trust-manifest-key` for (see
[Encrypted manifests and the key they are sealed under](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under)).

First find out how the manifest got there
([Recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
If it's genuine, restore that upload yourself. Its files are recorded at their
cache keys (`files/md5/ab/cdef…`), so restoring into the project's DVC cache puts
them where DVC looks:

```bash
cargoship restore s3://my-bucket/dvc-cache/uploads/<upload-id> .dvc/cache \
  --all --skip-existing --trust-plaintext-manifest
dvc checkout
```

## Limitations

- **Stock DVC may reject the URL scheme** — see the warning at the top of this
  page.
- **Listing reads every upload** — each push is its own upload, and listing the
  remote reads each one's manifest. It slows as pushes accumulate. The plugin
  keeps the listing between writes, so DVC's per-file existence checks don't
  repeat it.
- **Immutable archives** — CargoShip archives cannot be modified, so `dvc gc` is
  not supported and `rm()` raises `NotImplementedError`.
- **In-remote copy** — `copy()` is not implemented; DVC's content-hash
  deduplication rarely needs it.
- **Local staging** — each pushed file is hard-linked into a temporary staging
  directory. It is copied instead when the staging directory is on another
  filesystem, and then a push needs free local disk for the largest file, or for
  a whole batch.


## See also

- [DVC integration overview](/guides/dvc/).
- [Go `dvc` command](/guides/dvc/command).
- [Budgets & volume quotas](/guides/cost/budgets).
- Reference: [DVC commands](/reference/commands/dvc).
