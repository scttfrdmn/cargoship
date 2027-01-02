# Uploading & sync commands

Commands that write data to S3. For guidance on **which** to use, see
[upload vs. create upload](/guides/upload-vs-create-upload); for a walkthrough,
[Uploading data](/guides/uploading).

::: tip Generated reference
Flag tables below are generated from the CLI and kept in sync by a drift check.
:::

[[toc]]

<!-- @include: ../../gen/cli/cargoship_upload.md -->

<!-- @include: ../../gen/cli/cargoship_create.md -->

<!-- @include: ../../gen/cli/cargoship_create_upload.md -->

<!-- @include: ../../gen/cli/cargoship_sync.md -->

<!-- @include: ../../gen/cli/cargoship_migrate.md -->

<!-- @include: ../../gen/cli/cargoship_resume.md -->

<!-- @include: ../../gen/cli/cargoship_resume_list.md -->

<!-- @include: ../../gen/cli/cargoship_resume_clean.md -->

## The `--json` result (`upload`, `sync`)

With `--json` (since v0.47.0), `upload` and `sync` print one JSON object on stdout
when the run ends. Everything else they print, including progress, notices,
prompts and log lines, goes to stderr, so stdout parses as one document. The
exit code is the same as without `--json`. The
[dvc-cargoship plugin](/guides/dvc/plugin) reads the upload ID from it.

| Field | Type | Meaning |
|-------|------|---------|
| `upload_id` | string | The upload this run wrote. Empty when nothing was uploaded (`unchanged`, `dry_run`). |
| `bucket` | string | The destination bucket. |
| `prefix` | string | The prefix the upload is under, including any `writers/<id>/` segment. Empty at the bucket root. |
| `manifest_key` | string | The key of the final manifest: `…/manifest.json.gz`, or `…/manifest.encrypted.json.gz` with `--encrypt-manifest`. Empty when nothing was uploaded. |
| `files`, `bytes` | number | What this upload's manifest records. For `upload --incremental` and every `sync` after the first, that is the new and changed files only. For `sync --dry-run`, the changes it would upload. |
| `chunks` | number | Chunks stored. `0` for a direct upload. |
| `direct` | boolean | `true` when each file was stored as its own object (a [direct upload](/intro/concepts#direct-upload)) rather than packed into chunks. Since v0.54.0, with `unchanged` it is how the version the run follows stores its files, and with `dry_run` how the sync would store them; it was `false` for both. |
| `storage_class` | string | The class the data was stored in. Empty with `--auto-tier`, which picks a class per chunk (per file in direct mode). |
| `auto_tier` | boolean | `true` with `--auto-tier`; omitted otherwise. |
| `skipped.symlinks`, `skipped.special`, `skipped.restore_temp_files` | number | Entries not scanned, which no upload stores: symbolic links inside the tree, FIFOs, sockets and devices, and, since v0.55.0, files named as [a stopped restore's temporary files](/intro/data-safety#a-stopped-restore-s-temporary-files) ([#2660](https://github.com/scttfrdmn/cargoship/issues/2660)), and since v0.56.0 its probe files ([#2888](https://github.com/scttfrdmn/cargoship/issues/2888)). They don't change the exit code. |
| `previous_upload_id` | string | The upload this one builds on, for an incremental run. Omitted otherwise. |
| `dataset_id`, `version` | string, number | `sync` only: the dataset version written, or the current one when `unchanged`. |
| `deleted` | number | `sync --track-deletes` only: the deletions recorded. Omitted when `0`. |
| `sync_type` | string | `sync` and `upload --incremental`, since v0.54.0: `incremental` for a version built on the one before it, `full` for one that builds on nothing, stored or, with `dry_run`, to be stored. Omitted when there is nothing to upload, and for an `upload` without `--incremental`. |
| `full_version_reason` | string | `sync`, since v0.54.0: why the run stored a full version though a version of its source was stored: `--force`, or the warning it printed on stderr, as for a chain of two source roots ([#1870](https://github.com/scttfrdmn/cargoship/issues/1870)). `upload --incremental` set it from v0.54.0 to v0.57.x, for the full version it stored in place of a chain with a version [held rooted](/reference/glossary#held-rooted) ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). Omitted otherwise. |
| `unchanged` | boolean | `true` when there was nothing to upload, so no upload was made. Omitted otherwise. |
| `dry_run` | boolean | `true` for `sync --dry-run`: nothing was uploaded. Since v0.54.0 a dry run with no changes sets it too, beside `unchanged`. Omitted otherwise. |
| `skipped_files` | array | Since v0.53.0: the files the run left out because they vanished, were replaced or changed while it read them, each with `path`, `reason` (`vanished`, `replaced` or `changed`) and `detail`. The manifest records every other file. Omitted when none. |
| `error`, `exit_code` | string, number | Set with `skipped_files`: the run's error, and `1`, its exit code. Omitted otherwise. |

Two words, used this way throughout these docs: **not scanned** is what
`skipped` counts, entries an upload never backs up; **left out** is what
`skipped_files` lists, regular files the scan found but the run couldn't
store as they were, which make it exit `1`.

On failure, stdout gets an error object instead:

```json
{
  "error": "nothing to upload: 1 symbolic link skipped, and /data/links holds no regular files. ...",
  "exit_code": 1,
  "upload_id": "20261201-a8b01285d7e3c946"
}
```

`upload_id` is there once the run has one. An interrupted upload (`exit_code`
`130` or `143`) can be continued with `--resume`; see
[exit codes](/reference/exit-codes).

Since v0.54.0 ([#2320](https://github.com/scttfrdmn/cargoship/issues/2320)) an
error raised before the run starts prints the error object too, with
`"exit_code": 2`: a wrong number of arguments, a config file that can't be
read, an unknown `--context`, a `--memory-limit` that isn't a size, or
`--pprof` on a public address without `--allow-public-observability`. Before,
stdout was empty. A command line that
can't be parsed, such as one with an unknown flag or a flag value of the wrong
type, still prints its error on stderr only, and exits `2`. The parse stops at
that flag, so whether `--json` was passed isn't known.

A run that left files out (since v0.53.0,
[#1766](https://github.com/scttfrdmn/cargoship/issues/1766)) wrote its
manifest, so stdout is its result, with `skipped_files`, `error` and
`exit_code`, and it exits `1`:

```json
{
  "upload_id": "20261213-89781b9d0c4e2f61",
  "manifest_key": "archives/uploads/20261213-89781b9d0c4e2f61/manifest.json.gz",
  "files": 2,
  "skipped_files": [
    {
      "path": "/data/live.db",
      "reason": "changed",
      "detail": "/data/live.db changed while it was being uploaded (…), on each of its 3 uploads"
    }
  ],
  "error": "upload 20261213-89781b9d0c4e2f61 left out 1 file that vanished, was replaced or changed while it was read (…)",
  "exit_code": 1
}
```

(Other fields omitted.) Such an exit `1` means "stored without these files",
not "nothing was stored". Run the upload again to store the files once they
hold still, or back them up from a snapshot; see
[Backing up live data](/guides/backing-up-live-data) and
[What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload).

A script that treats every non-zero exit as a failure skips the verify of an
upload that was stored. Check for `skipped_files` first:

```bash
out=$(cargoship upload ./data s3://my-bucket/archives/ --json)
status=$?
if [ "$status" -ne 0 ]; then
  if [ "$status" -eq 1 ] && jq -e '.skipped_files' <<<"$out" >/dev/null; then
    echo "stored without: $(jq -r '[.skipped_files[].path] | join(", ")' <<<"$out")" >&2
  else
    echo "upload failed: $(jq -r .error <<<"$out")" >&2; exit "$status"
  fi
fi
id=$(jq -r .upload_id <<<"$out")
cargoship verify "s3://my-bucket/archives/uploads/$id" --deep
```

## Fleet (ghostship)

<!-- @include: ../../gen/cli/cargoship_ghostship.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_init.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_scuttle.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_run.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_iam-policy.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_validate-config.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_config-keygen.md -->

<!-- @include: ../../gen/cli/cargoship_ghostship_sign-config.md -->

<!-- @include: ../../gen/cli/cargoship_fleet.md -->

<!-- @include: ../../gen/cli/cargoship_fleet_status.md -->

<!-- @include: ../../gen/cli/cargoship_fleet_monitor.md -->

<!-- @include: ../../gen/cli/cargoship_fleet_lock-status.md -->
