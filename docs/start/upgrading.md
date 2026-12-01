---
title: Upgrading and behaviour changes
description: What changed for users in each release from v0.40 to v0.46, and what to do about it.
---

# Upgrading and behaviour changes

CargoShip is pre-1.0, so a minor release can change behaviour. Most changes from
v0.42 on make a command **refuse** something that used to lose data, cost money,
or do nothing. This page lists, per release, every change you can notice and what
to do about it. The [changelog](https://github.com/scttfrdmn/cargoship/blob/main/CHANGELOG.md)
has the full detail.

::: tip Before you upgrade
- **Read the sections between your version and the new one.** Scripts are what
  usually break: a new refusal, a new exit code, or a flag that now does something.
- **Archives stay readable.** Every release reads archives written by earlier ones.
  Going back is the risky direction: some archives written by v0.44.0 and later
  aren't found by older releases (see [v0.44.0](#v0-44-0)).
- **Fleet mode: upgrade the agents first**, then re-sign their configs
  ([v0.46.0](#v0-46-0)).
:::

## Check your existing data once

Several fixes don't repair data already in S3. If you uploaded with an earlier
release, check these once:

| If you uploaded before | Check | Fix |
|------------------------|-------|-----|
| v0.42.0 | Run `cargoship verify --deep` on uploads that were **resumed**, or that saw S3 errors (500, 503 `SlowDown`) or files changing during the run. A retried chunk could be stored empty (#901), resume could bind files to the wrong chunks (#904), and a changing file could be archived at the wrong size (#910). | Upload again any upload that fails. |
| v0.43.0, with `--kms-key-id` | `aws s3api head-object` on an object of each direct, `--transporter none` or resumed upload: `SSEKMSKeyId` should be your key (#946). | Upload again, or copy the objects in place: `aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive --sse aws:kms --sse-kms-key-id KEY --metadata-directive COPY` (add the objects' `--storage-class`; a copy otherwise lands in STANDARD). |
| v0.43.0, with `--encrypt-manifest` | Look for a plaintext `manifest.partial.json.gz` beside a completed upload's manifest (#913). | Delete it. |
| v0.44.0, with `--storage-class` | `aws s3api head-object` on a chunk: `StorageClass` should be the class you asked for (#1000). | Re-class the chunks (below). |

To re-class chunks stored as STANDARD by mistake (#1000), copy them in place and
leave the manifests in STANDARD. Add `--sse aws:kms --sse-kms-key-id KEY` for a
KMS upload:

```bash
aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive \
  --exclude '*' --include '*.tar.zst' --include '*.tar' \
  --storage-class DEEP_ARCHIVE --metadata-directive COPY
```

## Next release (unreleased)

These changes are on `main` and ship in the release after v0.46.0. The
[dev docs](https://cargoship.app/dev/) describe them.

| Change | What to do |
|--------|------------|
| **`restore`, `download`, `browse`, `shell` and the `dvc` commands read their URL as `info` does** (#1238). The bucket-root URL `upload` prints, `s3://BUCKET/uploads/ID`, now works; it used to 404. A URL without `uploads/ID`, such as `s3://BUCKET/PREFIX` or the bare `s3://BUCKET/ID`, is a usage error (exit `2`); it was read as an upload ID. A malformed URL now exits `2`, not `1`. | Use the URL `upload` prints. With `--dataset-id`, `S3_URL` is still the bucket and prefix. A restore job saved before v0.43.0 with a bare `s3://BUCKET/ID` URL can't be downloaded; run the restore again with the upload's URL. |
| **Fleet heartbeats are stored SSE-KMS under the fleet key** (#1212). Reading them (`fleet status`, `fleet monitor`, the dashboard's Fleet view) needs `kms:Decrypt` on the key. A heartbeat that exists but can't be read is reported, not skipped: `fleet status` lists the readable writers, then exits `1`, and `fleet monitor` fails the pass. | For a fleet with a KMS key, grant every control-side identity that reads the fleet `kms:Decrypt` on the fleet key. The writers' own policies need no change. |
| **`balance --execute` refuses an upload copied to another bucket** (#1209); it used to overwrite the original's manifest. | Rebalance the original, in its own bucket. |
| **With `XDG_DATA_HOME` set, restore jobs live in `$XDG_DATA_HOME/cargoship/restore-jobs`** (#1245), as documented; they were saved in `$XDG_DATA_HOME/restore-jobs`. The first `restore` or `restore jobs` command moves the jobs saved there. | Nothing. |
| **Generated `.dvc` files record `hash: md5`** (#1189), so DVC 3 no longer reports CRLF text files as modified. | Regenerate sidecars made earlier with `dvc export --force`. |
| **An upload without `--project` counts toward the global budget** when a budget store exists (#1211), and `budget status --global` shows the volume ceiling. | Check `cargoship budget status --global`. |
| **Glacier Instant Retrieval requests are priced at their own tier** (#1208) when live pricing is used. | Re-run estimates that used live pricing. |

## v0.46.0

Documented features that silently did nothing now work, which means settings you
wrote down long ago can start to take effect.

| Change | What to do |
|--------|------------|
| **Region** (#986). Commands no longer default to us-west-2 (some) or us-east-1 (others). The region is `--region`, else `AWS_REGION` / `AWS_DEFAULT_REGION` / the profile, else the config file's `aws.region`, else the bucket's own region. A wrong region is corrected with a note. | Nothing, usually. If `AWS_REGION` is set in your environment, it now applies to every command. |
| **The config file is read** (#989): `aws.region`, `aws.profile`, `storage.default_storage_class`, `storage.kms_key_id` and `security.require_encryption`. Each run lists the keys it doesn't read. | Run `cargoship config --validate`. A `storage.kms_key_id` now encrypts uploads, a `default_storage_class` now sets the class, and `require_encryption: true` now refuses unencrypted uploads and syncs. |
| **`sync` and fleet agents can use KMS** (#990): `--kms-key-id`, `--encrypt-manifest`, and `kms_key_id` / `encrypt_manifest` in a fleet config. Dropping encryption from an encrypted dataset needs `--force`. | Fleet writers provisioned earlier: **regenerate their IAM policy** (`ghostship iam-policy … --write-only --kms-key-arn …`) before adding a key; the old one lacks `kms:Decrypt` through S3. |
| **Signed fleet configs are bound to the writer and control prefix** (#1027). `ghostship sign-config` needs `--config-url`. Agents keep their last-good config across restarts and refuse a rolled-back `version`. | **Upgrade every agent before re-signing** its config: an older agent can't verify a bound signature. Old-format signatures are accepted, with a warning, until a writer adopts a bound one. |
| **Writer IDs are allow-listed** (#1028): `A-Z a-z 0-9 . _ -`; `.`, `*` and `?` are refused. | Rename any writer whose ID used other characters. |
| **Budgets cover `sync`, `resume` and every fleet cycle** (#991). `sync` gains `--project` and `--ignore-budget`. | A budget can now stop a sync. Check `cargoship budget status`. |
| **New uploads record each file's MD5** (#987), so `restore --hash`, `dvc export`, `dvc status` and `--generate-dvc-files` work. | These features don't work for uploads made earlier, which have no MD5. Upload again if you need them. |
| **`list` and `delete` take the `s3://…/uploads/<id>` URL** (#994). | Nothing; the flag form still works. |
| **`estimate` prices the headline in `--storage-class`** and models GLACIER_IR (#995). An unknown class exits `2`. | Re-run estimates you relied on. |
| **`lifecycle --export` writes the real rules**, and `--import` merges them back (#996). | Exports from earlier releases are empty; take a new one. |
| **`--tier bulk` and `--tier expedited` are honoured** (#998). Before, they were sent and priced as Standard. Expedited on DEEP_ARCHIVE is refused. `--older-than` takes days (`7d`). | Expect bulk restores to be slower and cheaper, as asked. |
| **Failures exit `1`** (#1029, #1045): `delete` and `scuttle` with keys S3 refused, `fleet monitor --once` with stale writers, `migrate` when it kept the original, `config --edit` with an invalid file. | Scripts that ignored these cases now see a failure. |
| **`ghostship iam-policy` scopes data like `init`** (#997): `writers/<id>/` at the bucket root, or under the base with `--data-under-base`. `ghostship run --shard-count` must be 1–100. | Regenerate policies made with `iam-policy` for a `--config-url` agent. |

## v0.45.0

`verify` and restore say exactly what they checked, and refuse more lookalikes.

| Change | What to do |
|--------|------------|
| **`verify` says what it checks** (#1153). Plain `verify` reads only the manifest; `--deep` reads and re-hashes the data. A missing bucket or upload ID, or a bad S3 URL, exits `2`. | Use `verify --deep` where you meant to check the data. |
| **`verify --deep` reports more accurately** (#1033, #1040, #980, #1046): a size mismatch is CORRUPTED, an unthawed Glacier object is ARCHIVED (not MISSING), a healthy sync chain no longer reports CORRUPTED. | Update scripts that parse its counts. |
| **Restore resolves a case- or normalization-only rename across versions newest-wins** (#1043), reporting the older name as `superseded`. `--as-of YYYY-MM-DD` is a local day, through its last instant. | Nothing. |
| **Restore refuses NFC/NFD name collisions** on macOS (#981). | Restore on a filesystem that keeps both names (such as Linux ext4), or restore the two files separately. |
| **A plaintext manifest that claims to be encrypted is refused** (#1039). | Nothing; it guards against a downgrade. |
| **An over-limit manifest fails the upload** (#1035), rather than leaving one readers reject. | Split very large trees into several uploads. |
| **`upload --incremental` refuses a `--prev-manifest` the destination doesn't hold** (exit `2`, #1087). | Use a previous manifest from the same bucket and prefix, or use `sync`. |
| **Flags that did nothing are wired, refused or deprecated** (#1044): `--direct-upload=false` works; `--shard-count` is validated (sync 1–100, upload 0–32); `--tracing` produces spans; `--transporter staging` and `adaptive` and `--disable-staging` are deprecated (they behave as `basic`, now the default); `--tag` without `--project` warns; `create --destination` moved to `create keys`. | Remove deprecated flags from scripts; fix any out-of-range `--shard-count`. |
| **`--auto-tier` picks each direct-mode object's class** (#1014), so small uploads can land in GLACIER or DEEP_ARCHIVE. | Restoring them now needs a thaw. |
| **`create upload dirA dirB` makes one upload per directory** (#1017). | Expect several upload IDs. |
| **Archives made on Windows use `/` names** (#1047). Files too large for S3's part or object limits are refused or re-planned before any bytes are sent. | Nothing. |

## v0.44.0

The first audit-2 release: data loss, money, and security.

::: warning Upgrade notes
- **Chunks uploaded with `--storage-class` may be stored as STANDARD** (#1000).
  Check and re-class them; see [the table above](#check-your-existing-data-once).
- **Upgrade before restoring an archive synced to a trailing-slash prefix**
  (`s3://bucket/prefix/`). Its chunks were stored at `prefix//uploads/…`, and only
  v0.44.0 and later restore them (#1105).
- **Lifecycle templates now tier only tagged chunks** (#1077). Tagging is opt-in:
  upload with `--tag-chunks` (needs `s3:PutObjectTagging`), and tag data uploaded
  earlier once with `cargoship lifecycle tag-existing s3://bucket/prefix` (try
  `--dry-run` first).
- **Two key layouts change for new uploads.** Direct-upload objects move under
  `uploads/<id>/files/` (#1020), which earlier releases still read. A bucket-root
  upload's manifest moves from `/uploads/` to `uploads/` (#1012), which **earlier
  releases don't find**, so don't read new bucket-root uploads with an older
  binary.
:::

| Change | What to do |
|--------|------------|
| **`delete --force` no longer bypasses safety guards** (#1026). `--yes`/`-y` skips the prompt; `--allow-dependents` and `--allow-unreadable` override one guard each. `--force` is a deprecated alias for `--yes`. A failed listing is always fatal. | Replace `delete --force` with `--yes`, and add an `--allow-…` flag only where you mean it. |
| **`delete` refuses a copied or moved upload** unless `--allow-relocated` (#1023). Prune and `balance --execute` refuse relocated data. | Delete copies with `--allow-relocated`, which removes only the copy. |
| **`sync` fails on an unreadable previous manifest** (#992) instead of re-uploading everything. Fleet agents fail the cycle, and use the manifest cache only when S3 denies access (#1024). | Fix the access, or run `sync --force` for a deliberate full sync. |
| **`restore` and `browse` exit `75` while chunks are still in Glacier** (#979); `--json` prints a `pending` status. | Treat `75` as "try later" in scripts; see [exit codes](/reference/exit-codes). |
| **Restored files keep their archived permissions** (#974). | Nothing; executables keep `+x`, private files stay private. |
| **File names that aren't valid UTF-8 are refused** (#1003); the run fails and names them. | Rename them before uploading. |
| **No hidden $1000/month budget** (#988). With no budget configured, uploads are never refused, and `0` means unlimited. A budget store that exists but can't be read stops `upload` and `ghostship run` (#1078). | Set real limits with `cargoship budget set`; use `--ignore-budget` to override. |
| **Lifecycle templates never archive manifests** (#993), and apply to your `--prefix`. | Re-apply templates set up earlier; their rules archived `manifest.json.gz` too. |
| **`--encrypt-manifest` never uses direct upload** (#1037), so object keys don't reveal file names. Combining it with `--direct-upload` is a usage error. | Drop `--direct-upload` from encrypted uploads. |
| **Manifest objects are stored SSE-KMS under `--kms-key-id`** (#1016). | Readers need `kms:Decrypt` on that key. |
| **`upload --incremental` requires `--prev-manifest`** (#1002), and uploads nothing when nothing changed. | Pass it, or use `sync`. |
| **`s3://b/p/` and `s3://b/p` are the same location** (#1012). | Nothing. |

**v0.44.1** changes no product code.

## v0.43.0

Finishes the first data-loss audit (#900).

| Change | What to do |
|--------|------------|
| **Restore doesn't replace existing local files** (#915): `restore`, `download`, `browse`, `restore jobs download` and shell `get` refuse before writing anything. | Restore into an empty directory, or pass `--overwrite` or `--skip-existing` (shell: `get -f`). |
| **`delete` and `dataset prune` refuse when a manifest can't be read** (#919). | Fix the access. `delete --allow-unreadable` (v0.44.0 and later) overrides. |
| **Resuming an encrypted upload without its KMS settings is refused** (#913), and resume carries `--kms-key-id` and `--encrypt-manifest`. | Resume with the same key. |
| **`ghostship scuttle --purge-data` needs the fleet base** (`s3://BUCKET/BASE`) (#920). | Pass the base. |
| **`migrate --delete-original` deletes the original only if the new upload holds the whole archive** (#911), and exits `1` otherwise. | Check the printed reason. |
| **`lifecycle` merges** with the bucket's rules, and `--remove` removes only `cargoship-*` rules. `scuttle --prefix backup` no longer matches `backup-2024/` (#920). | Check other teams' lifecycle rules if you applied a template earlier: it replaced them. |
| **`--kms-key-id` now encrypts every data object** (#946). | Check older uploads ([above](#check-your-existing-data-once)). |
| **A 3.x manifest is refused** with "upgrade cargoship"; an ambiguous `restore --file` fails and names the candidates (#921). | Give a longer path suffix. |

**v0.43.1** changes no product code.

## v0.42.0

Fixes the ten critical and high findings of the data-loss audit (#900).

| Change | What to do |
|--------|------------|
| **Restore fails loudly** when a requested file is missing, truncated or short, and refuses when two files would land on the same output path (`--flatten`, or case-only differences on macOS and Windows) (#905, #908). | Investigate failures; they used to exit `0`. |
| **Resuming a completed upload is refused**, and `--skip-existing` no longer skips a chunk just because an object exists at its key (#904). | Clear stale state with `cargoship resume clean --completed`. |
| **A failed upload writes no final manifest** (#902). `upload` deletes what the run stored; `sync` exits non-zero. | Re-run. In scripts, add `--resume` so an interrupted run is continued. |
| **`balance --execute` refuses encrypted uploads** (#903). | `--dry-run` still works. |
| **`setup` needs a typed `yes` or `--force` to update an existing config**, and `--non-interactive` refuses without `--force` (#909). | Add `--force` to automated `setup` runs. |

## v0.41.1

| Change | What to do |
|--------|------------|
| **`config --show` no longer rewrites your config file** (#891). Earlier, it deleted comments and unknown keys, including any `cost_control:` block. | If you ran it, check your config file. Budgets belong in `cargoship budget set` (the file's `cost_control:` keys aren't read). |
| **Config files are YAML only** (#890). A non-YAML `.cargoship.*` is ignored with a warning, and `config --file x.toml` exits `2`. | Convert TOML or JSON configs to YAML. |

## v0.41.0

| Change | What to do |
|--------|------------|
| **On Linux, `--congestion-control auto` (the default) uses BBR** when the kernel offers it (#881). An unknown value exits `2`. | Pass `--congestion-control cubic` to keep CUBIC. |

## v0.40.0

| Change | What to do |
|--------|------------|
| **macOS binaries are signed and notarized** (#381), so a downloaded binary runs. | Remove any quarantine-stripping (`xattr`) step from install scripts. |
| **Homebrew installs a cask** instead of a formula; existing installs move on `brew upgrade`. Homebrew 7 needs `brew trust scttfrdmn/tap` first. | Run `brew tap scttfrdmn/tap && brew trust scttfrdmn/tap`. See [Install](/start/install). |

## See also

- [Recovery & operations runbook](/reference/recovery) — every refusal message and what to do.
- [Project maturity](/project/maturity) and [versioning](/project/versioning).
- [Verification reports](/project/verification-reports) — the real-S3 result for each release.
