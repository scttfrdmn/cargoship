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
| `cost_control.pricing.global_discount: CargoShip never read these. …` | An old discount key that no release read. Move it to `cost_control.pricing.discounts`, or a `custom_pricing` rate to `price_overrides`. |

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
| `upload … already completed …; refusing to resume it` | The saved state belongs to a finished upload. Run `cargoship resume clean --completed`, or use `--force-restart`. |
| `upload … was started with --encrypt-manifest; resume it with the same KMS settings` | Resume with the upload's `--kms-key-id` and `--encrypt-manifest`. |
| `upload … was started with --kms-key-id …`, `… was started without a KMS key` or `… without --encrypt-manifest` (exit 2) | A resume keeps the encryption the upload started with. Resume without the encryption flags (the saved ones are used), or use `--force-restart` to start a new upload. |
| `cleanup incomplete: deleted X of N objects; K left: …` | A failed upload couldn't delete everything it stored. See [Recovery](/reference/recovery#cleanup-incomplete-a-failed-upload-left-objects-behind). |
| `Not archiving "…": its name is not valid UTF-8` | Since v0.44.0 such names are refused and the run fails. Rename the files ([#1003](https://github.com/scttfrdmn/cargoship/issues/1003)). |
| `… is over the 5 GiB a single PutObject can write, so direct mode can't store it` | `--direct-upload` or `--force-direct-upload` with a file over 5 GiB. Drop the flag, so the file is packed into chunks. |
| `--bucket is required` (`list`, `delete`) | Before v0.46.0 these took only flags. Upgrade, or use `--bucket B --prefix P --upload-id ID`. |

## Sync

**Everything is uploaded again.** `sync` finds its previous version by the
source's absolute path, so moving or remounting the source looks like a first
sync. See the [FAQ](/reference/faq#why-did-my-nightly-job-re-upload-everything).

| Message | Cause & fix |
|---------|-------------|
| `cannot read the previous sync state under s3://…` | `sync` found a previous manifest it can't read. Fix the access, or `--force` for a full sync. See [Recovery](/reference/recovery#sync-exits-non-zero). |

## Restore and delete

| Message | Cause & fix |
|---------|-------------|
| `refusing to restore: N file(s) already exist at the destination` | Restore into an empty directory, or add `--skip-existing` or `--overwrite`. |
| Restore exits `75` | The Glacier retrieval isn't finished. See [Exit codes](/reference/exit-codes#pending-restores-75). |
| `manifest format version 3.x is newer than this cargoship reads` | Upgrade CargoShip. |
| `this archive needs a newer cargoship: its manifest requires the format feature(s) …` | The upload uses a [format feature](/reference/format/#format-features) this version doesn't understand. Upgrade CargoShip. |
| `refusing to delete …: N dependent upload(s) … would be stranded` | A newer version chains through this upload. Delete the dependents first, or `--allow-dependents` (they become unrestorable). |
| `refusing to delete …: N upload manifest(s) under this prefix could not be read` | Fix access to those manifests. `--allow-unreadable` deletes anyway. |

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
| `cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table …` | The budget gate couldn't price this upload live. Allow `pricing:GetProducts` for the credentials and check they can reach the Price List (in us-east-1), or pass `--ignore-budget` for this run. See [Recovery](/reference/recovery#an-upload-is-refused-by-require-live-pricing). |
| `cost_control.require_live_pricing is set, and the budget check's cost estimate failed: …` | The same, when the estimate itself failed. |
| `⚠️  pricing: … priced from CargoShip's built-in table (verified DATE, N days old): REASON` | A warning, not an error: that price came from CargoShip's dated table. Most often the credentials aren't allowed `pricing:GetProducts`, or there are no credentials or network. Allow `pricing:GetProducts` to price live; `estimate --offline-pricing` uses the table on purpose. See [live pricing](/guides/cost/estimate#live-pricing). |
| `budget … --store X`: a note that the gates read another store | `budget --store` applies to that one command. Set `cost_control.budget_store_location` or `CARGOSHIP_BUDGET_STORE` to `X` so `upload`, `sync` and `ghostship run` enforce it. |

## Fleet mode

| Message | Cause & fix |
|---------|-------------|
| `refusing to sign: N unknown key(s), which the agent would ignore` | `ghostship sign-config` found keys nothing reads. Run `ghostship validate-config` to see each by path and line, with a "did you mean" hint, fix them, and sign again. |
| `refusing to sign: N unimplemented watch-path key(s) (include_patterns, min_age or recursive), which the agent would ignore` | Remove those keys from each watch path (whatever their value), bump `version`, and sign. Use `exclude_patterns` to leave files out. |
| `refusing … under --strict: N unknown key(s) …` or `… unimplemented watch-path key(s) …` | `ghostship run --strict` refused the config: the same keys. Fix the config, bump `version`, re-sign. A refused pulled config falls back to the last-good one; if that has the keys too, the agent has nothing to run under `--strict`. See [Recovery](/reference/recovery#a-fleet-agent-refuses-its-config). |
| `refusing config version N: this writer already adopted version M, so it is a rollback or a replayed older config` | Publish the change with a `version` above `M`. |
| `refusing config version N (sha256 …): this writer already adopted a different config at version N …` | An edit without a version bump, an unversioned config edited in place included. Bump `version` and re-sign. |
| `refusing config: widens scope without allow_scope_expansion (…)` | The new config reads more than the old one. If you meant it, set `allow_scope_expansion: true` in that version and re-sign. |
| `refusing config version N: its signature isn't bound to this writer and control prefix (the old format) …` | Re-sign with `ghostship sign-config --config-url`. |
| `watch path P is a symbolic link to D, and ghostship follows a symlinked watch path only when its config sets follow_root_symlink: true on it` | Set `follow_root_symlink: true` on that watch path (a scope widening, so with `allow_scope_expansion: true`), or watch `D` itself. |
| `watch path P is a symbolic link to D2, but this writer pinned it to D1 when it first backed it up` | The link moved after the writer pinned it. Point it back at `D1`, or publish a config version with `allow_scope_expansion: true`, which lets the writer pin it afresh. |
| `No writers have reported under s3://BUCKET/BASE.` | Agents started with `--config-url` report at the bucket root, not under the base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)). Run `fleet status s3://BUCKET`. |
| `fleet status` exits `1` after listing writers | A heartbeat exists but can't be read, usually for lack of `kms:Decrypt` on the fleet key. Grant it to the identity reading the fleet. |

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
