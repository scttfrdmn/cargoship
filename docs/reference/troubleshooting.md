# Troubleshooting

Common issues and how to resolve them. When in doubt, re-run with `--verbose`
(add `--trace` for even more detail) and validate your setup with
`cargoship config --validate-detailed`.

## First steps

```bash
cargoship --verbose <command>          # detailed logging
cargoship --verbose --trace <command>  # maximum detail
cargoship config --validate-detailed   # config + AWS connectivity + bucket access
cargoship config --show                # view the loaded configuration
```

## Configuration

**Config file not found.** CargoShip searches `~/.cargoship.yaml`,
`~/.config/cargoship/.cargoship.yaml`, then `./.cargoship.yaml`. Generate one with
`cargoship setup` (wizard), or with `cargoship config --generate > new.yaml`
merged into your file by hand. `config` also takes `--file /path/to/config.yaml`.

**A setting in the file has no effect.** Only a few keys are read: `aws.region`,
`aws.profile`, `storage.default_storage_class`, `storage.kms_key_id`,
`security.require_encryption` and `magika.*`. Each run names any other keys a file
sets on stderr, and `config --validate` lists them. No config key can be set
through an environment variable. See [Configuration schema](/reference/configuration).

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
[Security model](/project/security).

**Wrong region.** CargoShip takes the region from `--region`, then `AWS_REGION`,
`AWS_DEFAULT_REGION` or your profile, then the config file's `aws.region`, then the
bucket's own region. Since v0.46.0 a region that isn't the bucket's is corrected
on the first request, with a note. On an earlier release a mismatch fails with a
301 `PermanentRedirect`, and `upload` and `restore` had different default
regions, so pass `--region` with the bucket's region:

```bash
aws s3api get-bucket-location --bucket your-bucket-name
```

## Upload issues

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

## Performance

**High memory.** Memory scales with chunk size × workers. Lower `--shard-count`,
or cap it with `--memory-limit 4GB` (slower but avoids OOM). Tuning `GOGC` (e.g.
`GOGC=50`) makes garbage collection more aggressive.

**High CPU / slow uploads.** Lower `--compression-level`, for example `1`.
Already-compressed content is stored with little or no compression automatically.
[Benchmark](/guides/features/benchmarking) on your data, and profile a run with
`cargoship profile collect --cpu --memory --duration 60` then
`cargoship profile stats`.

## Common error messages

| Message | Cause & fix |
|---------|-------------|
| `failed to load AWS config` | Credentials missing or invalid. Run `aws configure` and check with `aws sts get-caller-identity`. |
| `failed to access bucket` | The bucket is missing, or you have no permission. Check IAM and the bucket name. |
| `invalid storage class` | Use one of STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, GLACIER_IR, DEEP_ARCHIVE. |
| `--bucket is required` (`list`, `delete`) | Before v0.46.0 these took only flags. Upgrade, or use `--bucket B --prefix P --upload-id ID`. |
| `Non-interactive terminal detected - skipping resume prompt` | A script re-ran an interrupted upload. Without `--resume` it starts a new upload. Add `--resume`. |
| `upload … already completed …; refusing to resume it` | The saved state belongs to a finished upload. Run `cargoship resume clean --completed`, or use `--force-restart`. |
| `upload … was started with --encrypt-manifest; resume it with the same KMS settings` | Resume with the upload's `--kms-key-id` and `--encrypt-manifest`. |
| `refusing to restore: N file(s) already exist at the destination` | Restore into an empty directory, or add `--skip-existing` or `--overwrite`. |
| `refusing to delete …: N dependent upload(s) … would be stranded` | A newer version chains through this upload. Delete the dependents first, or `--allow-dependents` (they become unrestorable). |
| `refusing to delete …: N upload manifest(s) under this prefix could not be read` | Fix access to those manifests. `--allow-unreadable` deletes anyway. |
| `cannot read the previous sync state under s3://…` | `sync` found a previous manifest it can't read. Fix the access, or `--force` for a full sync. |
| `Not archiving "…": its name is not valid UTF-8` | Since v0.44.0 such names are refused and the run fails. Rename the files ([#1003](https://github.com/scttfrdmn/cargoship/issues/1003)). |
| `manifest format version 3.x is newer than this cargoship reads` | Upgrade CargoShip. |
| `encrypted manifest … exists but could not be read` | A KMS denial or a damaged object. Check `kms:Decrypt` on the upload's key. |
| Restore exits `75` | The Glacier retrieval isn't finished. See [Exit codes](/reference/exit-codes#pending-restores-75). |

The [recovery runbook](/reference/recovery) walks through each refusal.

## Getting help

Collect `cargoship --version`, the output of `cargoship config --show`, and logs
from `--verbose --trace`, then file an issue at
[GitHub Issues](https://github.com/scttfrdmn/cargoship/issues). `config --show`
redacts `secret_access_key` and `session_token`; check the logs and the output for
anything else private before you post them.

## See also

- [Recovery & operations runbook](/reference/recovery) — step-by-step recovery for interrupted uploads, damaged chunks, credential/KMS issues, and partial restores.
- [FAQ](/reference/faq).
- [AWS setup & credentials](/start/aws-setup).
- [Security model](/project/security).
