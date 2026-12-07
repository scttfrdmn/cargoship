# Troubleshooting

Common issues and how to resolve them, grouped by area: configuration,
credentials, uploads, sync, restore, budgets and pricing, and fleet mode. When in
doubt, re-run with `--verbose` (add `--trace` for even more detail) and validate
your setup with `cargoship config --validate-detailed`. For step-by-step recovery
from a refusal, see the [recovery runbook](/reference/recovery).

## First steps

```bash
cargoship --verbose <command>          # detailed logging
cargoship --verbose --trace <command>  # maximum detail
cargoship config --validate-detailed   # config + AWS connectivity + bucket access
cargoship config --show                # view the loaded configuration
```

## Configuration

**Config file not found.** CargoShip searches `~/.cargoship.yaml`,
`~/.config/cargoship/.cargoship.yaml`, then `./.cargoship.yaml`, and uses the
first it finds. Generate one with `cargoship setup` (wizard), or with
`cargoship config --generate > new.yaml` merged into your file by hand. `config`
also takes `--file /path/to/config.yaml`.

**A setting in the file has no effect.** Only the keys in
[Which keys are read](/reference/configuration#which-keys-are-read) change what a
command does. Each run names any other keys a file sets on stderr, and
`config --validate` lists them. No config key can be set through an environment
variable.

| Message | Cause & fix |
|---------|-------------|
| Exit `2` naming the config file and a parse error | Since v0.47.0 a config file that can't be parsed stops every command, rather than being ignored. Fix the YAML; `cargoship config --validate` points at it. |
| `cost_control.pricing.discounts[0] (EDP): percent must be at least 0 and below 100, not 150` (exit `2`) | A [contract pricing](/guides/cost/estimate#contract-pricing) value CargoShip can't use stops every command, naming the key: a percent outside [0, 100), a missing name or percent, an unknown storage class or component, a negative rate, or a wrong type. Fix the value. |
| `cost_control.require_live_pricing must be true or false`, or the same for `security.require_encryption` or `storage.sse_encryption` (exit `2`) | Set it to `true` or `false`, unquoted. A quoted `"true"` is a string, and `1` is a number; before v0.51.0 such a `require_encryption` was silently treated as unset. |
| `refusing to upload: FILE sets cost_control.max_monthly_budget, …, but CargoShip doesn't read budgets from the config file` (exit `2`) | Since v0.52.0 a command that checks budgets refuses a config file that sets one, because it would never be enforced. Set each with `cargoship budget set <project> --cost USD --volume GB` (or `--global`), then remove the keys from the file. Or pass `--ignore-budget`. |
| `cost_control.pricing.global_discount: CargoShip never read these. …` | An old discount key that no release read. Move it to `cost_control.pricing.discounts`, or a `custom_pricing` rate to `price_overrides`. |
| `cost_control.upload_history_location in FILE: "…" is a relative path; use an absolute path, ~/path, or true for the default file` (exit `2`) | Since v0.51.0 the key is read, and a relative path would depend on the directory each command runs in. Set an absolute or `~/` path, or `true`. |
| `FILE sets security.require_encryption, so COMMAND needs a KMS key: pass --kms-key-id or set storage.kms_key_id` (exit `2`) | Since v0.51.0 `create upload`, `migrate` and `ghostship run` read the config file's encryption keys, as `upload` and `sync` did. Give the command a key with `--kms-key-id` or `storage.kms_key_id`; for `ghostship run`, its config's `s3_config.kms_key_id` also counts. |

## AWS credentials & permissions

**Credentials not found.** Confirm your identity resolves:

```bash
aws sts get-caller-identity
```

If it fails, run `aws configure`, set `AWS_ACCESS_KEY_ID` /
`AWS_SECRET_ACCESS_KEY`, or use a profile — see
[AWS setup & credentials](/start/aws-setup).

**Permission denied.** Uploads need S3 `PutObject`, `GetObject`, `ListBucket`,
plus the multipart actions `AbortMultipartUpload`, `ListMultipartUploadParts`, and
`ListBucketMultipartUploads`. `--tag-chunks` also needs `PutObjectTagging`.
Encryption additionally needs the KMS permissions described in the
[Security model](/project/security). Live pricing needs `pricing:GetProducts`.

**Wrong region.** CargoShip takes the region from `--region`, then `AWS_REGION`,
`AWS_DEFAULT_REGION` or your profile, then the config file's `aws.region`, then the
bucket's own region. Since v0.46.0 a region that isn't the bucket's is corrected
on the first request, with a note. On an earlier release a mismatch fails with a
301 `PermanentRedirect`, and `upload` and `restore` had different default
regions, so pass `--region` with the bucket's region:

```bash
aws s3api get-bucket-location --bucket your-bucket-name
```

| Message | Cause & fix |
|---------|-------------|
| `failed to load AWS config` | Credentials missing or invalid. Run `aws configure` and check with `aws sts get-caller-identity`. |
| `failed to access bucket` | The bucket is missing, or you have no permission. Check IAM and the bucket name. |
| `encrypted manifest … exists but could not be read` | A KMS denial or a damaged object. Check `kms:Decrypt` on the upload's key. |

## Uploads

**Orphaned multipart uploads** after a crash are billed but don't appear in
`aws s3 ls`, and `aws s3 rm --recursive` doesn't remove them
([#715](https://github.com/scttfrdmn/cargoship/issues/715)). List and abort them:

```bash
aws s3api list-multipart-uploads --bucket your-bucket-name
aws s3api abort-multipart-upload --bucket your-bucket-name --key KEY --upload-id MPU_ID
```

A lifecycle rule with `AbortIncompleteMultipartUpload` cleans them up
automatically. See [Recovery](/reference/recovery#orphaned-s3-multipart-uploads).

**Interrupted uploads** resume when you re-run with `--resume`. Without it, a
script starts a new upload. See [Resuming interrupted uploads](/guides/resuming).

**Very large trees.** An upload whose manifest would be over its size limits fails
at the end. See [Limits and sizing](/reference/limits#manifest-size).

| Message | Cause & fix |
|---------|-------------|
| `invalid storage class` | Use one of STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, GLACIER_IR, DEEP_ARCHIVE. |
| `Non-interactive terminal detected - skipping resume prompt` | A script re-ran an interrupted upload. Without `--resume` it starts a new upload. Add `--resume`. |
| `"…" changed size during the upload (N bytes when scanned, M when read): this version stores it as it was read …` | Since v0.52.0 ([#1820](https://github.com/scttfrdmn/cargoship/issues/1820)), once for each such file. The file was written to after the scan found it, so the version stores it as it was when it was read, and records that size. If something was still writing it, the copy may be part written: upload again once the file is complete. A file large enough to be split into parts fails its chunk instead (`… changed size since the scan …; upload it again`). |
| `upload … already completed …; refusing to resume it` | The saved state belongs to a finished upload. Run `cargoship resume clean --completed`, or use `--force-restart`. |
| `upload … was started with --encrypt-manifest; resume it with the same KMS settings` | Resume with the upload's `--kms-key-id` and `--encrypt-manifest`. |
| `upload … was started with --kms-key-id …`, `… was started without a KMS key` or `… without --encrypt-manifest` (exit 2) | A resume keeps the encryption the upload started with. Resume without the encryption flags (the saved ones are used), or use `--force-restart` to start a new upload. |
| `cleanup incomplete: deleted X of N objects; K left: …` | A failed upload couldn't delete everything it stored. See [Recovery](/reference/recovery#cleanup-incomplete-a-failed-upload-left-objects-behind). |
| `Not archiving "…": its name is not valid UTF-8` | Since v0.44.0 such names are refused and the run fails. Rename the files ([#1003](https://github.com/scttfrdmn/cargoship/issues/1003)). |
| `refusing to read "…": its identity (…) changed since the scan …` (exit `1`) | Since v0.52.0 a file is read only if it is the one the scan found: the same device and inode (with its birth time on ext2/3/4, xfs, btrfs and tmpfs), or on Windows the same volume and file ID. The file, or a directory on its path, was replaced between the scan and the read, by a rename or a copy that writes a new file and renames it into place. Upload again once nothing is rewriting the tree. A change in place (`touch`, an append, a `chmod`) is not a replacement, on overlayfs too. On a Linux SMB (cifs) mount with `serverino`, the default, the inode number is the server's file ID; with `noserverino` the client makes inode numbers up, so only the device is compared, and the check is effectively off on that mount. An overlay mounted with `xino=off` over layers on different file systems can change a file's device and inode when a write copies it up, which fails the run this way. On a FUSE mount, see the next row. |
| `… its identity (device and inode) changed since the scan …` on a FUSE mount (sshfs, rclone `mount2`) | A FUSE file system served by a high-level libfuse daemon without `use_ino` can give a file a new inode number once the kernel forgets the old one, with no replacement, and the run fails loudly. sshfs is the main one, and rclone's `mount2` is another ([rclone#9830](https://github.com/rclone/rclone/issues/9830)). Mount sshfs with `-o noforget`, which keeps a file's inode number for the life of the mount, then upload again. |
| `refusing to read "…": it is a deduplicated file (Windows Data Deduplication), which cargoship can't read safely …` (exit `1`) | Since v0.52.0, on Windows, a file below the source root that is a reparse point is refused, and a Data Deduplication file is one. Upload it from a copy on a volume without deduplication, or exclude it. Another kind of reparse point is named by its tag. |
| `… is over the 5 GiB a single PutObject can write, so direct mode can't store it` | `--direct-upload` or `--force-direct-upload` with a file over 5 GiB. Drop the flag, so the file is packed into chunks. |
| `--bucket is required` (`list`, `delete`) | Before v0.46.0 these took only flags. Upgrade, or use `--bucket B --prefix P --upload-id ID`. |
| `upload ID … is already in use: s3://… exists; refusing to write over that upload (a new upload draws a new ID, so run it again)` | Since v0.51.0 a new upload checks that nothing is stored under its ID before it writes ([#1436](https://github.com/scttfrdmn/cargoship/issues/1436)). Run it again. The check needs `s3:ListBucket` on the prefix; without it the check is skipped, and the final manifest's write still refuses to replace another upload's. |
| `… upload ID … was taken by another upload while this one ran; its manifest is kept, and this run's objects are left in place, …` | Another upload stored a manifest under the same ID first. Nothing was deleted, since the two uploads share keys. Check that upload with `cargoship info` and `verify --deep`, then upload again, which draws a new ID. |
| `refusing to resume: … resuming it would add this run's files to it`, or `refusing to resume upload …: it is an upload of …, not of …` | Since v0.51.0 a resume must name the source and destination the upload was started with ([#1435](https://github.com/scttfrdmn/cargoship/issues/1435)). Use those, or start a new upload. See [Recovery](/reference/recovery#interrupted-upload-ctrl-c-network-drop-crash). |
| `upload … stores its chunks over N shards, and --shard-count M would resume it over M; …` (exit `2`) | Resume without `--shard-count`, or with the upload's own count, or use `--force-restart`. |
| `upload … is version N of dataset …, and its local resume state isn't on this host …` (`create upload --resume`, exit `2`) | Since v0.52.0 ([#1740](https://github.com/scttfrdmn/cargoship/issues/1740)). Only the local state records the files the version changes, so run `cargoship resume <upload-id>` on the host that started the upload, or run the command without `--resume` to start a new upload. |
| `no interrupted upload of DIR found under s3://…` (`create upload --resume`, exit `1`) | No partial manifest under the prefix records that source and destination. Check both against the run you meant to resume; the message counts the uploads it skipped. |
| `upload …, the version this upload builds on (--prev-manifest), is missing N of the M data objects its manifest names …` | Since v0.52.0 ([#1746](https://github.com/scttfrdmn/cargoship/issues/1746)). The version's manifest names data objects that aren't stored, so its files don't all restore. A `cargoship delete` interrupted after it removed data objects but before the manifest leaves a version so, as does removing its objects outside CargoShip. If a delete of it was interrupted, run the `cargoship delete` the message prints to finish it. Then upload again with `--prev-manifest` naming another version of the dataset, or without `--incremental` to store every file. See [Uploading](/guides/uploading). A resume says `upload …, the version upload … builds on, is missing …`: it removes its local state, and the message names two deletes, in order. First delete what the interrupted upload stored: while its partial manifest names the version, a delete of the version is refused. Then, if a delete of the version was interrupted, finish it. See [Resuming](/guides/resuming). |
| `--prev-manifest is upload …, of DIR-A, and this upload is of DIR-B …` (exit `2`) | Since v0.52.0 ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). `upload --incremental` was given the manifest of an upload of another directory. A version of one directory built on a version of another keeps the files it replaced, and `restore` refuses the chain. Upload without `--incremental` to start this directory's own chain, or pass the manifest of an upload of this directory. `--allow-mixed-roots` records the chain anyway. See [Uploading](/guides/uploading). |
| `the version this upload builds on, upload …, has a version chain that records N source roots (…)`, or `… holds files that aren't under the source root it records (…)` (exit `2`) | Since v0.52.0 ([#1827](https://github.com/scttfrdmn/cargoship/issues/1827)). `upload --incremental`, or a resume, would build on a chain that already doesn't share one source root: its versions were uploaded from different directories (with `--allow-mixed-roots`, or before v0.52.0), or `dataset prune` compacted such a chain. Readers warn about it and `restore` refuses it. Upload without `--incremental` to start this directory's own chain, or pass `--allow-mixed-roots` to build on it anyway. See [Uploading](/guides/uploading). |
| `upload … is of DIR-B, and builds on upload …, of DIR-A, and it was started without --allow-mixed-roots …` (`cargoship resume`, `upload --resume`, `create upload --resume`, exit `2`) | Since v0.52.0 ([#1827](https://github.com/scttfrdmn/cargoship/issues/1827)). A resume checks its directory against the version its upload builds on, under the `--allow-mixed-roots` the upload was run with. The local state is kept. Resume with `cargoship upload … --resume --incremental --prev-manifest FILE --allow-mixed-roots` to build on it anyway, or start this directory's own chain, as the message says. See [Resuming](/guides/resuming). |
| `upload …, the version this upload builds on (--prev-manifest), doesn't hold N of the M data objects the --prev-manifest file names …, and its manifest in the destination can't be read …` | S3 or KMS refused to read that version's manifest, so the check used your `--prev-manifest` file. The file may predate a `cargoship balance --execute`, which moves chunks, so don't delete the version on this message alone. Download its manifest again with a role that can read it and pass that, or upload without `--incremental`. |

## Sync

**Everything is uploaded again.** `sync` finds its previous version by the
source's absolute path, so moving or remounting the source looks like a first
sync. See the [FAQ](/reference/faq#why-did-my-nightly-job-re-upload-everything).

| Message | Cause & fix |
|---------|-------------|
| `cannot read the previous sync state under s3://…` | `sync` found a previous manifest it can't read. Fix the access, or `--force` for a full sync. See [Recovery](/reference/recovery#sync-exits-non-zero). |
| `source directory … holds no files` | Since v0.51.0 a sync of an empty source is refused, because a share that isn't mounted looks empty. Mount it; if it really is empty, pass `--allow-empty-source`. A fleet watch path sets `allow_empty_source: true` instead. |
| `refusing to upload a full version of … in place of upload …: the source holds no files …` | Since v0.52.0 ([#1642](https://github.com/scttfrdmn/cargoship/issues/1642)). `sync --force --allow-empty-source` of an empty source records nothing, so the dataset would keep every file while the sync said it was unchanged. To record the files deleted, run `sync` without `--force`, with `--allow-empty-source --track-deletes`. A `sync --allow-empty-source` of a dataset whose chain has the `//` chunks cargoship wrote before v0.44.0 is refused the same way, since it uploads a full version too, and can't record the deletes: check that the source is mounted, and if the files are really gone, delete the dataset's versions with `cargoship delete`. |
| `refusing to record N of the M files in the previous version of … deleted (…%, over the P% cap)` | With `--track-deletes`, a sync may record at most `--max-delete-percent` (default 50) of the previous version's files deleted, since a partly mounted source looks the same. Check the source; if the deletions are real, pass `--max-delete-percent 100` for that run (a watch path's `max_delete_percent`). |
| `refusing to upload a full version of … without N of the M files of the version it replaces (upload …; …%, over the P% cap)` | Since v0.52.0. A `sync --force` version leaves out the files of the dataset the scan doesn't find, so they drop out of the dataset, with or without `--track-deletes`. Check that the source is fully mounted, and the other causes the error names (a case-only rename, new excludes, files deleted without `--track-deletes`, a chain synced from different roots); if the files are really gone, pass `--max-delete-percent 100` for that run. See [An empty or shrinking source is refused](/guides/sync#an-empty-or-shrinking-source-is-refused). |
| `refusing to upload a full version of …: its scan found N files, M fewer than the K this writer's cycles found at …` | Since v0.52.0. A ghostship cycle whose expired manifest cache entry couldn't be re-validated, or whose cached version was deleted, would upload a full version without the files its earlier cycles found. Check that the source is fully mounted. If the files are really gone, delete the `.lastscan` file the error names, with the `docker compose exec ghostship rm …` command it gives (or `rm` on a host that runs the agent without compose), or raise the watch path's `max_delete_percent`. See [A full version is checked against the writer's last count](/enterprise/ghost-ship#a-full-version-is-checked-against-the-writer-s-last-count). |
| `the manifest cache entry for this source, as of upload …, had expired, and …. This cycle uploads every file again as a full version of the dataset …` (`ghostship run` heartbeat warning) | Since v0.52.0 ([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)). An expired entry is checked against what is stored and refreshed when all of it is there. This one couldn't be: a data object it names is gone, the manifest of a version a restore of it reads is gone, or, for a writer that can't read its manifests, isn't the object the entry records of it ([#1830](https://github.com/scttfrdmn/cargoship/issues/1830): written over, or replaced by a copy of another version's; a copy that gives the same bytes a new ETag reads the same, as one of an SSE-KMS object onto its own key does, or any multipart copy), the entry records no chain, or no size and ETag of a manifest, and the writer can't read its manifests, or listing the writer's `uploads/` was denied. A data object gone from a version whose manifest is gone too, as after a `cargoship balance --execute` and then a `dataset prune`, may have been replaced by the balance rather than lost: the writer can't tell, and says so. The cycle uploaded a full version, which restores, and the warning names each file of the dataset it leaves out. A file whose data is still stored stays only in the older versions until they are pruned: if it matters, restore it from an older version before a `dataset prune`. One whose data is gone is lost. A dry run says it would upload the full version, and uploads nothing. The warning is in the heartbeat for that cycle's interval only, and `fleet monitor` doesn't alert on it. For a denied listing, give the role the policy `cargoship ghostship iam-policy --write-only` prints. See [An expired cache entry is re-validated](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated). |
| `upload …, the version this cycle would build on, records its source root as …, and this cycle records …, so a version built on it would record two roots …` (`ghostship run` heartbeat warning) | Since v0.52.0 ([#1782](https://github.com/scttfrdmn/cargoship/issues/1782)). An agent before v0.52.0 recorded a root it was given relative (`./data`) as written, and an agent now backs up its absolute path. The two read as the same files, but a version built on the old one would record a second root, and restore and `dataset prune` refuse such a chain. The cycle uploaded a full version of the dataset instead, which restores, and the warning names each file of the dataset it leaves out: those stay only in the older versions until they are pruned. It happens once, at the first cycle with a change, and a cycle with no changes writes nothing. See the [`path` row](/enterprise/ghost-ship#watch-paths-reference). |
| `warning: the scan of … found N files, M fewer than the K this writer's cycles found at …` | Since v0.52.0, in a ghostship heartbeat, on every cycle until the files are back. The cycle went ahead, but the source has more than `max_delete_percent` fewer files than K. K is the count of the writer's last full version, or the most a cycle found since, less the deletions versions recorded since, and a drop counts from it however small each step was. Only a writer that diffs against its manifest cache (a write-only role) warns: one that reads its versions from S3 never uploads the full version K guards. The writer keeps K, and its next full version is refused until the files are back or the count is reset. Same page as above. |
| `the previous version this sync builds on (upload …) … while the sync ran; …` | That version was deleted, or rewritten by `dataset prune`, during the sync, so the new version wasn't recorded. Run `sync` again: it builds on the dataset as it is now. |
| `upload …, the version this sync builds on, is missing N of the M data objects its manifest names …` | Since v0.52.0. That version's own data objects are gone, so its files don't all restore. A `cargoship delete` interrupted after it removed data objects but before the manifest leaves a version so, as does removing its objects outside CargoShip. If a delete of it was interrupted, run the `cargoship delete` the message prints to finish it. The next `sync` then builds on the version before it. Or run `sync --force` to upload every file as a full version. A `ghostship run` cycle that reads its manifests fails the same way (heartbeat), and its next cycle builds on the version before it once the delete is finished. For its full version, run the `docker compose exec ghostship cargoship sync --force …` command the error names once, from the directory that holds `compose.yaml`. Since v0.52.0 that command carries the watch path's `exclude_patterns`, as `--exclude`, its encryption and the agent's chunk-shaping flags ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Before, the error named a bare `cargoship sync --force`, which backed up what the excludes leave out. See [Sync](/guides/sync). |
| `upload …, the version this source's manifest cache builds on, was rewritten since this writer cached it …`, or `upload …, a version the dataset this source's manifest cache builds on reads files from, was rewritten …` (`ghostship run` heartbeat warning) | Since v0.52.0. A `cargoship balance --execute` replaced chunks the writer's cache names with chunks under its own names (`shard-N/chunk-rebalance-M…`, numbered above the version's chunks and in its shards). The second form is of an older version, found when the writer re-validated its expired cache entry ([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)). Lost data beside anything else is reported as lost data instead. The writer can't read the new manifest, so it builds on the version as stored, as a restore reads it, without checking its data, and records what it listed (`<hash>.rewrites` beside the cache entry): until its next full version, a cycle that finds one of those objects gone uploads a full version. Nothing to do. It repeats until a cycle uploads a change; the cycles after that build on the new version. A loss between the balance and this cycle isn't seen, so to check the version's data, run `cargoship verify --deep` on it with a role that can read it. See [Sync](/guides/sync). |
| `upload …, a version this writer found rewritten since it cached it, and built on, at …, is missing N of the M data objects it listed …` (`ghostship run` heartbeat warning) | Since v0.52.0. An object the writer listed of a version a balance rewrote is gone: an interrupted `cargoship delete`, a removal outside CargoShip, or a second `balance --execute` of that version. The dataset chains through it, so the cycle uploaded a full version, which makes the dataset whole again, and cleared the record. Nothing to do, unless a delete of that version was interrupted: then run the `cargoship delete` the warning prints to finish it. When the warning goes on `…, and its manifest is gone, …`, a `dataset prune` removed the version's manifest, and the dataset still reads as many files from under it as when the writer recorded it, so the prune kept every object it listed ([#1801](https://github.com/scttfrdmn/cargoship/issues/1801)), and no version the dataset reads holds a `chunk-rebalance-*` chunk S3 lists as written since and the writer hasn't recorded, as a `balance --execute` that moved the object would leave: the object was removed outside CargoShip, or by a lifecycle rule. A cycle that ran while a balance was underway can also give this, safely: it recorded the balance's new chunks, and the balance then deleted the object it vacated. No delete was interrupted there. Check the bucket's lifecycle rules and who can delete under the writer's prefix. |
| `the record of the versions this writer found rewritten … can't be used …` (`ghostship run` heartbeat warning) | Since v0.52.0. The `<hash>.rewrites` file beside the cache entry is corrupt, isn't this source's, is larger than 16 MiB, or isn't a regular file (a link there isn't followed). The writer can't check the versions it named, so the cycle uploaded a full version; its success removes the file. |
| `the record of the versions this writer found rewritten, …, couldn't be cleared after this full version …` (`ghostship run` heartbeat warning) | Since v0.52.0. The cycle uploaded a full version, which stands, but couldn't remove the `<hash>.rewrites` file the warning names, as when a directory or a file the agent can't remove is there. Remove it: while it is there and can't be read, every cycle uploads a full version. |

## Restore and delete

| Message | Cause & fix |
|---------|-------------|
| `refusing to restore: N file(s) already exist at the destination` | Restore into an empty directory, or add `--skip-existing` or `--overwrite`. |
| Restore exits `75` | The Glacier retrieval isn't finished. See [Exit codes](/reference/exit-codes#pending-restores-75). |
| `this archive needs a newer cargoship: manifest format version 3.x is newer than this cargoship reads` | Upgrade CargoShip. |
| `this archive needs a newer cargoship: its manifest requires the format feature(s) …` | The upload uses a [format feature](/reference/format/#format-features) this version doesn't understand. Upgrade CargoShip. |
| `upload …'s data is stored with SSE-KMS …, but its plaintext manifest … is stored …: it is not trusted` | Since v0.51.0 a reader refuses a plaintext manifest that isn't stored under the data's KMS key, since it may have replaced an encrypted one. Find out how it got there before you pass `--trust-plaintext-manifest`. See [A restore refuses the manifest as not trusted](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted). |
| `refusing to restore upload …: its version chain records N source roots (…)` | The chain's versions were uploaded from different directories (an `upload --incremental --prev-manifest` of a parent from another directory). A restore would bring back files a newer version replaced, and write an older directory's files under their whole path. A version from before the directory changed has one root and restores as it was. Pass `--allow-mixed-roots` to restore this one as it is ([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)). `restore jobs download` of a job saved without the flag refuses the same way and takes the same flag. `download` and `dvc export` refuse files outside the version's source root, with the message below. |
| `refusing to restore upload …: some of its files aren't under the source root it records (…)` | A chain uploaded from different directories was compacted into one manifest by `dataset prune`, before v0.52.0 or with `--allow-mixed-roots`. The same restore problems apply. Pass `--allow-mixed-roots` to restore it as it is. |
| `refusing to download upload …: N of the files selected are outside the source root its version records …`, or `refusing to export upload …: N of its files are outside the source root its version records …` | Since v0.52.0 ([#1735](https://github.com/scttfrdmn/cargoship/issues/1735)). The version's chain was uploaded from different directories, or a prune compacted such a chain, and `download` (with a selection or without one) or `dvc export` would write a file outside the root the version records, which the message names, with one of those files. Such a file may be a copy a newer version replaced, and it is written under its whole path. For `download`, select only files under the root: a selection under it gets a warning only. Or pass `--allow-mixed-roots` to write them anyway. |
| `refusing to prune: compacting would merge a chain uploaded from different source directories into one manifest …` | A kept version's chain records more than one source root, and compacting it would hide that from readers. Prune with a `--keep-last` that keeps a version from before the directory changed, or pass `--allow-mixed-roots` to compact it anyway. |
| `prune would compact version … with the versions it builds on back to its full version …: the chain mixes direct-upload and chunked versions …` | The oldest version the prune keeps builds on versions stored partly as direct uploads and partly in chunks, and prune can't compact such a chain yet ([#1269](https://github.com/scttfrdmn/cargoship/issues/1269)). Every version still restores. Since v0.52.0 ([#1817](https://github.com/scttfrdmn/cargoship/issues/1817)) only that chain is checked, so prune with the `--keep-last` the message names: it keeps the chain's full version, and deletes the older versions whatever their mode. Or upload a full version (`sync --force` of the same directory to the same destination, which continues an `upload` dataset too; a plain `upload` starts a dataset of its own) and prune to it. |
| `prune does not yet support encrypted-manifest datasets (version …)` | A version of the dataset was uploaded with `--encrypt-manifest`. Prune refuses such a dataset whatever `--keep-last` would keep, and a later full version doesn't change that. Since v0.52.0 an `--encrypt-manifest` incremental of a direct dataset says so when it runs. |
| `the manifest records a different upload ID …; re-run with --allow-relocated to read it as upload …` | The manifest was copied or moved from another upload, so the keys it names are that upload's. Read the original, or pass `--allow-relocated` to read this copy from its own objects. |
| `refusing to restore: N file(s) from an older version have a name this destination can't tell apart from a newer version's file …` | The destination ignores case or Unicode normalization. Restore to a destination that tells the names apart, or pass `--newest-name-wins` to restore the newer file of each pair only. |
| `refusing to pick a version of dataset …: N upload manifest(s) under this prefix could not be read, and any of them could be its newest version …` | `--dataset-id` without `--version` can't know the newest version while a manifest is unreadable ([#1428](https://github.com/scttfrdmn/cargoship/issues/1428)). Fix the access, or name a version with `--version`. |
| `refusing to prune: N interrupted upload(s), with a partial manifest only, need what this prune removes, …` | An interrupted upload builds on a version the prune would remove, so a resume would record a version that can't be restored. Resume it on the machine that ran it (`cargoship resume <id>`), or delete it (`cargoship delete s3://…/uploads/<id>`), then prune again. A partial manifest that can't be read refuses the prune too, as an unreadable manifest does. |
| `refusing to prune: N interrupted upload(s)' partial manifest(s) could not be read, …` | An interrupted upload's partial manifest is corrupt, or under a KMS key you can't use, so prune can't tell whether it builds on a version it removes. Fix the access and prune again. If the upload is abandoned, run the `cargoship delete s3://…/uploads/<id> --allow-unreadable` the error names, which deletes every object under its `uploads/<id>/`, then prune again. A partial manifest that records another upload ID was copied or moved there: the error names `--allow-relocated`, which deletes only the copy's objects. |
| `refusing to prune: the kept versions record that this dataset's syncs don't track deletes …` | Since v0.52.0 ([#1757](https://github.com/scttfrdmn/cargoship/issues/1757)). Every version the prune keeps was written by a sync, or a `ghostship run`, without `--track-deletes`, so the dataset keeps a file deleted from the source. The prune would remove the last versions that hold the files it names, which no version recorded deleted: a full version left them out. `sync --force` uploads one, and so does a ghostship cycle whose cached version was deleted, or whose manifest cache entry expired: at every expiry, every 30 days, before v0.52.0, and since then when the entry [can't be re-validated](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated), as when a data object or a manifest it needs is gone, or listing the writer's `uploads/` was denied (that cycle's heartbeat warning says why). A file a version recorded deleted while the syncs tracked deletes isn't one: the prune names it and goes ahead. Restore the named files from an older version if they matter, keep more versions, or pass `--allow-dropping-files`. The data stays restorable until you do. |
| `refusing to delete …: N dependent upload(s) … would be stranded` | A newer version chains through this upload. Delete the dependents first, or `--allow-dependents` (they become unrestorable). A dependent listed as `interrupted, with a partial manifest only` is a run that stopped: resume it, or delete it, first. |
| `refusing to delete …: N upload manifest(s) under this prefix could not be read` | Fix access to those manifests. `--allow-unreadable` deletes anyway. |
| `refusing to delete …: it has no final manifest, and its partial manifest was saved … ago, so the upload may still be running …` | An interrupted upload is deleted only once its partial manifest is 5 minutes old, since a running upload saves it every 30 seconds. Make sure the upload has stopped, then retry. |
| `refusing to delete …: it has no final manifest, and an object under it was written … ago, so the upload may still be running …` | An interrupted upload whose partial manifest is old, but which stored an object in the last 5 minutes. A running upload whose partial-manifest saves fail shows only by the chunks it stores. Make sure the upload has stopped, then retry once nothing under `uploads/<id>/` has been written for 5 minutes. |
| `refusing to delete …: it has no manifest, and an object under it was written … ago, …` | An upload with no manifest, such as a failed one, is deleted only once nothing under it has been written for 15 minutes. Make sure no run is still writing it, then retry. |
| `refusing to delete …: a multipart upload under uploads/<id>/ received a part … ago, …` | Any upload, complete, interrupted or with no manifest: a multipart upload under it that received a part in the last 15 minutes is a run still storing a chunk there. Make sure no upload, sync or balance is writing there, then retry once none has received a part for 15 minutes. |
| `deletion stopped, nothing was deleted: N multipart upload(s) under uploads/<id>/ could not be aborted, …` | S3 refused `AbortMultipartUpload`, usually because the role lacks `s3:AbortMultipartUpload`. `delete` aborts them before it deletes any object, so the upload is as it was. Grant the action (the [minimal IAM policy](/start/aws-setup#minimal-iam-policy) has it) and run `delete` again. |

## Budgets & pricing

**An upload is refused for its budget.** Waiting doesn't help: budgets are
cumulative and never reset, and deleting data already uploaded doesn't lower the
recorded spend. Raise the limit, upload less, or pass `--ignore-budget` to go
ahead deliberately. With contract pricing set, the spend in the message is net.
See [Budgets & volume quotas](/guides/cost/budgets).

**Spend doesn't match the AWS bill.** CargoShip's spend is its own estimate,
recorded once per upload, priced before compression. See
[Budgets & volume quotas](/guides/cost/budgets) for what it counts.

| Message | Cause & fix |
|---------|-------------|
| `project budget exceeded: project=P, max_budget=…, current_spend=…, additional_cost=…` | This upload would take project `P` over its cost budget. `cargoship budget status P`, then `budget set P --cost NEW`, or `--ignore-budget`. |
| `project volume quota exceeded: project=P, max_volume=… GB, …` | The same for the volume quota (GB before compression): `budget set P --volume NEW`. |
| `global budget exceeded: …`, `global volume quota exceeded: …` | The org-wide ceiling. Once a budget store exists, every upload counts toward it, with or without `--project`. `budget status --global`, then `budget set --global --cost NEW` or `--volume NEW`. |
| `refusing to upload: budgets can't be enforced because the budget store could not be loaded: …` | The store exists but can't be parsed or read, or an S3 store can't be reached with no local copy. Repair the store (the error names it), restore access to it, or pass `--ignore-budget` to go ahead without any budget check. See [Recovery](/reference/recovery#the-budget-store-can-t-be-loaded). |
| `budget store: cargoship may not read or write the accrual ledger …`, `budget store: a newer cargoship wrote the accrual ledger …`, `budget store: the accrual ledger can't be read …` | A warning, not an error, since v0.52.0: budgets are enforced on the store's records, as before. For access, grant `s3:GetObject` and `s3:PutObject` on the store's `accrual/*` (the warning names the resource). A ledger that can't be read is kept as found: repair it or move it aside. A later release refuses in these cases, so fix them now. See [the accrual ledger](/guides/cost/budgets#the-accrual-ledger). |
| `budget reconcile`: `N entries in buckets S3 says don't exist (BUCKET) were left open, unreconciled …` | S3 answered NoSuchBucket for a bucket the ledger's entries are in. A wrong endpoint (`AWS_ENDPOINT_URL`, an S3-compatible store) answers that for a bucket that exists, so reconcile closes nothing on it alone. Check the endpoint and the bucket name. Once you've confirmed the bucket is gone, run again with `--bucket-gone BUCKET`. See [Reconciling the ledger with S3](/guides/cost/budgets#reconciling-the-ledger-with-s3). |
| `cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table …` | The budget gate couldn't price this upload live. Allow `pricing:GetProducts` for the credentials and check they can reach the Price List (in us-east-1), or pass `--ignore-budget` for this run. See [Recovery](/reference/recovery#an-upload-is-refused-by-require-live-pricing). |
| `cost_control.require_live_pricing is set, and the budget check's cost estimate failed: …` | The same, when the estimate itself failed. |
| `⚠️  pricing: … priced from CargoShip's built-in table (verified DATE, N days old): REASON` | A warning, not an error: that price came from CargoShip's dated table. Most often the credentials aren't allowed `pricing:GetProducts`, or there are no credentials or network. Allow `pricing:GetProducts` to price live; `estimate --offline-pricing` uses the table on purpose. See [live pricing](/guides/cost/estimate#live-pricing). |
| `budget … --store X`: a note that the gates read another store | `budget --store` applies to that one command. Set `cost_control.budget_store_location` or `CARGOSHIP_BUDGET_STORE` to `X` so `upload`, `sync` and `ghostship run` enforce it. |

## Fleet mode

| Message | Cause & fix |
|---------|-------------|
| `refusing to sign: N unknown key(s), which the agent would ignore` | `ghostship sign-config` found keys nothing reads. Run `ghostship validate-config` to see each by path and line, with a "did you mean" hint, fix them, and sign again. |
| `refusing to sign: N unimplemented key(s) (watch_paths[0].min_age, s3_config.concurrency, …), which the agent would ignore` | Keys no ghostship agent acts on: `include_patterns`, `min_age` and `recursive` on a watch path (whatever their value), and since v0.51.0 the settings only the legacy ghost-ship daemon read, such as `s3_config.concurrency`, `optimization_config` and `max_concurrent_jobs` ([#1462](https://github.com/scttfrdmn/cargoship/issues/1462)). `ghostship validate-config` names each with what the agent does instead. Remove them, bump `version`, and sign. Use `exclude_patterns` to leave files out. Before v0.51.0 the message said `unimplemented watch-path key(s)`. |
| `refusing … under --strict: N unknown key(s) …` or `… unimplemented key(s) …` | `ghostship run --strict` refused the config: the same keys. Fix the config, bump `version`, re-sign. A refused pulled config falls back to the last-good one; if that has the keys too, the agent has nothing to run under `--strict`. See [Recovery](/reference/recovery#a-fleet-agent-refuses-its-config). |
| `refusing config version N: could not save it as this writer's baseline (…)` | A writer adopts only a config it can save, since every later start checks a pulled config against the saved one ([#1419](https://github.com/scttfrdmn/cargoship/issues/1419)). Make the directory the message names writable by the agent's user: `--config-baseline-dir`, by default `~/.cargoship/fleet-baseline`. |
| `SOURCE_DIR S3_URL needs a writer id (--writer-id ID, --writer-id auto, or CARGOSHIP_WRITER_ID)` (exit `2`) | Since v0.51.0 `ghostship run SOURCE_DIR S3_URL` refuses to run without a writer id ([#1448](https://github.com/scttfrdmn/cargoship/issues/1448)). An agent without one used to write to `S3_URL` itself, outside `writers/<id>/`, where `fleet status` and `fleet monitor` never look. Pass `--writer-id`; the first sync under `writers/<id>/` finds no previous version there, so it uploads everything. |
| `writer id "fleet" is reserved: …` (or `"writers"`) | Those ids name segments of a fleet's layout ([#1424](https://github.com/scttfrdmn/cargoship/issues/1424)). Pick another writer id. |
| `fleet base "…" has a "writers" segment: …` | A control prefix under such a base would be inside a writer's data prefix, which that writer can write ([#1424](https://github.com/scttfrdmn/cargoship/issues/1424)). Use a base without a `writers` segment. |
| `refusing config version N: this writer already adopted version M, so it is a rollback or a replayed older config` | Publish the change with a `version` above `M`. |
| `refusing config version N (sha256 …): this writer already adopted a different config at version N …` | An edit without a version bump, an unversioned config edited in place included. Bump `version` and re-sign. |
| `refusing config: widens scope without allow_scope_expansion (…)` | The new config reads more than the old one. If you meant it, set `allow_scope_expansion: true` in that version and re-sign. |
| `refusing config version N: its signature isn't bound to this writer and control prefix (the old format) …` | Re-sign with `ghostship sign-config --config-url`. |
| `watch path P is a symbolic link to D, and ghostship follows a symlinked watch path only when its config sets follow_root_symlink: true on it`, or `watch path P resolves to D through the symbolic link L, and …` | Set `follow_root_symlink: true` on that watch path (a scope widening, so with `allow_scope_expansion: true`), or watch `D` itself. Since v0.51.0 a symbolic link in a parent directory of the watch path counts too ([#1417](https://github.com/scttfrdmn/cargoship/issues/1417)). |
| `watch path P is a symbolic link to D2, but this writer pinned it to D1 when it first backed it up` | The link moved after the writer pinned it. Point it back at `D1`, or publish a config version with `allow_scope_expansion: true`, which lets the writer pin it afresh. |
| `cannot read the previous backup state under s3://…` (`ghostship run` heartbeat) | The previous manifest exists but can't be read, and S3 didn't deny access. Fix the cause, or run the `docker compose exec ghostship cargoship sync --force …` command the error names once, from the directory that holds `compose.yaml`, to start a new full version. Since v0.52.0 that command carries the watch path's `exclude_patterns`, as `--exclude`, and its encryption ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Before, the error named a bare `cargoship sync --force`, which backed up what the excludes leave out. |
| `refusing to back up on top of the previous version under s3://…: … refusing a possible downgrade to a plaintext manifest …` (`ghostship run` heartbeat) | A manifest of the chain the cycle builds on isn't stored as it was written ([#1629](https://github.com/scttfrdmn/cargoship/issues/1629)). Find out who wrote it. Once you know the dataset is genuine, run the command the error names. A writer that read S3 gets a `cargoship sync --force` that keeps the watch path's excludes and encryption. A writer on its manifest cache gets the `docker compose exec ghostship rm …` of its cache entry, and its next cycle uploads a full version of a new dataset. A `sync --force` doesn't help that writer: its cycles stay on the entry ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). |
| `can't use the manifest cache entry for s3://…: manifestcache: the entry was written by a newer cargoship …` | After a downgrade, a write-only writer's cache entry is one this version can't read ([#1582](https://github.com/scttfrdmn/cargoship/issues/1582)). Run the CargoShip that wrote it. To start a new dataset on purpose, remove the entry with the `docker compose exec ghostship rm …` command the error names. Before v0.52.0 the error named `cargoship sync --force`, after which the cycles still refused the entry ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). |
| `No writers have reported under s3://BUCKET/BASE.` | Agents started with `--config-url` report at the bucket root, not under the base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)). Run `fleet status s3://BUCKET`. |
| `fleet status` exits `1` after listing writers | A heartbeat exists but can't be read, usually for lack of `kms:Decrypt` on the fleet key. Grant it to the identity reading the fleet. |
| `fleet check: no writers found (pass --allow-empty for a fleet whose agents haven't reported yet)` (`fleet monitor`, exit `1` with `--once`) | Since v0.51.0 an empty fleet is an alert ([#1421](https://github.com/scttfrdmn/cargoship/issues/1421)): check the URL (signed-config agents report at the bucket root, [#958](https://github.com/scttfrdmn/cargoship/issues/958)), or pass `--allow-empty` while the agents are still being deployed. |
| `fleet check: N of M writer(s) unhealthy` (`fleet monitor`, exit `1` with `--once`) | Since v0.51.0 `fleet monitor` alerts on a writer that is reporting but failing ([#1420](https://github.com/scttfrdmn/cargoship/issues/1420)): its last config pull was refused, its heartbeat lists no sources, or a source has had no successful backup within the threshold. The log line names each problem. |
| `its clock is … ahead of S3's (more than …), so its updated_at can't be trusted; …` | The writer's clock runs fast ([#1418](https://github.com/scttfrdmn/cargoship/issues/1418)), so it counts as unhealthy, and its age is taken from when S3 stored the heartbeat. Fix the host's time sync (NTP). |

See [Fleet mode](/enterprise/ghost-ship) for the rules behind each refusal.

## Performance

**High memory.** Memory scales with chunk size × workers. Lower `--shard-count`,
or cap it with `--memory-limit 4GB` (slower but avoids OOM). Tuning `GOGC` (e.g.
`GOGC=50`) makes garbage collection more aggressive.

**High CPU / slow uploads.** Lower `--compression-level`, for example `1`.
Already-compressed content is stored with little or no compression automatically.
[Benchmark](/guides/features/benchmarking) on your data, and profile a run with
`cargoship profile collect --cpu --memory --duration 60` then
`cargoship profile stats`. See [Limits and sizing](/reference/limits#shards-and-upload-concurrency)
for what bounds upload concurrency.

## Getting help

Collect `cargoship --version`, the output of `cargoship config --show`, and logs
from `--verbose --trace`, then file an issue at
[GitHub Issues](https://github.com/scttfrdmn/cargoship/issues). `config --show`
redacts `secret_access_key` and `session_token`; check the logs and the output for
anything else private before you post them.

## See also

- [Recovery & operations runbook](/reference/recovery) — step-by-step recovery for interrupted uploads, damaged chunks, credential/KMS issues, budget and fleet refusals, and partial restores.
- [Limits and sizing](/reference/limits).
- [FAQ](/reference/faq).
- [AWS setup & credentials](/start/aws-setup).
- [Security model](/project/security).
