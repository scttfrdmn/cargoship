# Destructive operations

::: danger These commands permanently remove data from S3
`delete` and `scuttle` cannot be undone. Always run with `--dry-run` first to
preview exactly what will be removed. `delete --yes` and `scuttle --force` skip
confirmation — reserve them for automation you trust, and prefer reviewing a
`--dry-run` in the same script before the real run.
:::

- **`delete`** removes a **single upload** (by upload ID). Scoped — it won't touch
  other uploads in the same bucket. It refuses to delete an upload that is still
  needed — one a newer version chains through, or whose objects another upload
  names — and checks again after the confirmation prompt. `--yes` skips only the
  prompt; `--allow-dependents` overrides that refusal, and makes those uploads
  unrestorable. It also refuses when a manifest under the prefix can't be read
  (`--allow-unreadable` overrides), when the uploads can't be listed at all (no
  override), and when the upload was copied or moved from another prefix
  (`--allow-relocated` deletes only the copy). `--force` is a deprecated alias
  for `--yes`.
- **`scuttle`** removes **all** CargoShip data under a bucket/prefix. It requires
  triple confirmation and is intended for tearing down an entire archive location.

If S3 refuses any key (Object Lock, a bucket policy, a missing permission), both
commands say the deletion is **incomplete**, list the keys, and exit 1. `delete`
removes an upload's data objects before its manifest and keeps the manifest when
any of them failed, so running the same `delete` again retries the rest.

See [Clean up](/start/cleanup) for the recommended workflow.

::: tip Generated reference
Flag tables below are generated from the CLI and kept in sync by a drift check.
:::

[[toc]]

<!-- @include: ../../gen/cli/cargoship_delete.md -->

<!-- @include: ../../gen/cli/cargoship_scuttle.md -->
