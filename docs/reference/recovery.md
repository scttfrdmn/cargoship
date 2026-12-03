# Recovery & operations runbook

What to do when something goes wrong mid-upload or mid-restore. CargoShip only
reads your source directory during an upload, and since v0.42–v0.44 it refuses,
loudly, the operations that used to lose data. Most scenarios below start from
one of those refusals.

## Retries, resume and what a re-run does

- **Retries.** The AWS SDK retries each failed S3 request (a PUT, a multipart
  part) with its standard backoff. CargoShip retries a whole chunk only when no
  byte of the chunk's stream has been read yet. Once any of it has been sent, a
  retry could upload only the remainder, so the chunk fails and the error says
  why ([#901](https://github.com/scttfrdmn/cargoship/issues/901)). The config
  file's `aws.max_retries` is not read.
- **Uploads are isolated.** Every upload writes under its own
  `…/uploads/<upload-id>/` prefix, and every new upload gets a new ID. Running
  `upload` again never overwrites an earlier upload. It makes a second copy.
- **A failed chunk ends the run.** The final manifest is written only when every
  chunk succeeded ([#902](https://github.com/scttfrdmn/cargoship/issues/902)).
  After a failure, `upload` deletes the objects that run stored and exits `1`,
  and the next run starts again.
- **An interrupted run can be resumed.** After Ctrl-C, a crash or a killed
  process, the chunks already stored stay in S3, a partial manifest
  (`manifest.partial.json.gz`, or `manifest.partial.encrypted.json.gz` for an
  `--encrypt-manifest` upload) records them, and a state file stays in
  `~/.cargoship/state/`. Resuming skips a chunk only when a stored chunk holds
  exactly the same files, with the same sizes and modification times
  ([#904](https://github.com/scttfrdmn/cargoship/issues/904)).

::: warning Re-running `upload` resumes only if you ask
- **In a terminal**, re-running the same command asks whether to resume. It asks
  only for a state under 7 days old that is at least 1% complete.
- **In a script or cron job** there is no prompt. Without `--resume`, a new
  upload starts under a new ID, and the partial upload stays in S3, billed.
- **`--resume`** resumes the interrupted upload of the same source and
  destination without asking, whatever its age. With nothing to resume it starts
  a new upload, so it is safe in a retry loop.
- **`--force-restart`** ignores the saved state and starts a new upload.
:::

## Scenarios

### Interrupted upload (Ctrl-C, network drop, crash)

Re-run the same command with `--resume`:

```bash
cargoship upload ./data s3://my-bucket/archives/ --resume
# → 🔄 Resuming upload 20260721-a1b2c3d4 — already-uploaded chunks will be skipped.
```

`cargoship resume list` shows the saved states, and `cargoship resume <upload-id>`
resumes one without retyping the source and destination. See
[Resuming interrupted uploads](/guides/resuming).

- **The resume carries the upload's encryption.** It reuses the saved
  `--kms-key-id` and `--encrypt-manifest`. A different `--kms-key-id` is an
  error, and an encrypted upload resumed without its KMS settings is refused
  rather than finished in plaintext.
- **`resume clean` deletes interrupted states too.** Without `--completed`, it
  also removes the state of interrupted uploads. Their objects then stay in S3,
  billed, with nothing pointing at them. Remove them with
  `cargoship scuttle --bucket my-bucket --prefix archives/uploads/<upload-id> --dry-run`
  (then without `--dry-run`), and abort their multipart uploads (below).

### "refusing to resume it": the upload already completed

```
upload 20260721-a1b2c3d4 already completed (s3://…/manifest.json.gz exists); refusing to resume it, …
```

A finished upload can't be resumed: the resumed run would overwrite its chunks
and manifest ([#904](https://github.com/scttfrdmn/cargoship/issues/904)). Clear
the stale state with `cargoship resume clean --completed`, or start a new upload
with `--force-restart`.

### "cleanup incomplete": a failed upload left objects behind

```
Error: pipeline completed with 2 errors; cleanup incomplete: deleted 5 of 7 objects; 2 left: s3://my-bucket/archives/uploads/20260721-a1b2c3d4/files/a.txt (AccessDenied), …
```

When an upload fails, it deletes what it stored. S3 refused some of those
deletes, so the objects listed are still there. They are billed, and no manifest
points at them. Each one is also printed above the error, as
`⚠️  Could not delete s3://…: CODE: message`.
Releases up to v0.47.1 counted refused deletes as deleted and said
`✅ Cleanup complete`
([#1359](https://github.com/scttfrdmn/cargoship/issues/1359)).

`AccessDenied` usually means your identity lacks `s3:DeleteObject` on the
prefix. A bucket policy or Object Lock can also refuse. Once you can delete,
remove each listed object with `aws s3 rm s3://…`. Or, if the upload has no
`manifest.json.gz` (it failed, so it shouldn't), remove the whole upload:
`cargoship scuttle --bucket my-bucket --prefix archives/uploads/<upload-id>/ --dry-run`,
then run it again without `--dry-run`.

### Orphaned S3 multipart uploads

A killed upload can leave incomplete multipart uploads. They are billed, they
don't appear in `aws s3 ls`, and `aws s3 rm --recursive` does not remove them
([#715](https://github.com/scttfrdmn/cargoship/issues/715)). List and abort them:

```bash
aws s3api list-multipart-uploads --bucket my-bucket --prefix archives/
aws s3api abort-multipart-upload --bucket my-bucket --key KEY --upload-id MPU_ID
```

Better, add a lifecycle rule that aborts them after a few days. Merge it into the
bucket's rules with `cargoship lifecycle --bucket my-bucket --import rule.json`:
`aws s3api put-bucket-lifecycle-configuration` replaces every rule on the bucket.

### Missing or unreadable manifest

The manifest is the index of an upload. If `info`, `list` or `restore` can't read
it, the error says which case you're in:

- **`NoSuchKey`: no manifest.** Check the exact path with
  `aws s3 ls s3://my-bucket/archives/uploads/<upload-id>/`. Only a
  `manifest.partial.json.gz` (or `manifest.partial.encrypted.json.gz`) means the
  upload never completed: resume it, or upload again.
- **"exists but could not be read" or "could not be parsed".** The manifest is
  there, and reading it failed. For `manifest.encrypted.json.gz` that is usually a
  KMS denial: your identity needs `kms:Decrypt` on the key the upload used. Before
  v0.43.0 this case was reported as `NoSuchKey`
  ([#912](https://github.com/scttfrdmn/cargoship/issues/912),
  [#919](https://github.com/scttfrdmn/cargoship/issues/919)).
- **"is newer than this cargoship reads … upgrade cargoship".** The manifest has a
  newer major format version (3.x). Install a newer CargoShip.

Without a usable manifest the data is still recoverable by hand: chunks are
`tar.zst` (or `.tar`) objects and direct-upload objects are the files themselves.
See [Manual extraction](/reference/format/archive-layout#manual-extraction-with-standard-tools).

### A chunk fails verification / looks damaged

```bash
cargoship verify s3://my-bucket/archives/uploads/<upload-id> --deep
```

Plain `verify` checks only the manifest. `--deep` downloads the stored objects,
re-hashes them, and exits `1` on any mismatch. A completed upload can't be
repaired in place. If it is damaged:

1. Upload the source again. That creates a new upload ID.
2. Run `verify --deep` on the new upload.
3. Delete the damaged one with `cargoship delete s3://my-bucket/archives/uploads/<old-id> --dry-run`,
   then without `--dry-run`.

### Expired or rotated credentials mid-run

You'll see `AccessDenied` or expired-token errors. Refresh the credentials (renew
SSO, a new session token), confirm with `aws sts get-caller-identity`, then re-run
with `--resume`.

### KMS permissions changed after upload

If a key policy or your role changed, reading a KMS-encrypted manifest or
SSE-KMS objects fails with a KMS `AccessDenied`. Restore `kms:Decrypt` (and
`kms:GenerateDataKey` for new uploads) on the key the upload used. The manifest
records the key's ARN in its encryption metadata. See
[Encryption metadata](/reference/format/encryption).

### Data uploaded before v0.43.0 or v0.44.0 isn't stored as you asked

- **KMS (#946, fixed in v0.43.0).** `--kms-key-id` was applied only by the
  optional transporter. Direct uploads, `--transporter none` and resumed uploads
  stored data with the bucket's default encryption, while the manifest recorded
  KMS.
- **Storage class (#1000, fixed in v0.44.0).** Chunks uploaded with
  `--storage-class` on the default transporter were stored, and billed, as
  STANDARD.

Objects keep the encryption and class they were stored with. Check one with
`aws s3api head-object` (`ServerSideEncryption`, `SSEKMSKeyId`, `StorageClass`).
To fix them, upload again, or copy the objects in place:

```bash
# #1000: re-class the chunks; the manifests stay in STANDARD.
aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive \
  --exclude '*' --include '*.tar.zst' --include '*.tar' \
  --storage-class DEEP_ARCHIVE --metadata-directive COPY
  # add --sse aws:kms --sse-kms-key-id KEY for a KMS upload

# #946: re-encrypt every object of the upload under your key.
aws s3 cp s3://BUCKET/PREFIX/uploads/ID/ s3://BUCKET/PREFIX/uploads/ID/ --recursive \
  --sse aws:kms --sse-kms-key-id KEY --metadata-directive COPY
```

A copy lands in STANDARD unless you pass `--storage-class`, and an object in
GLACIER or DEEP_ARCHIVE must be restored before it can be copied.

### Restore refused: files already exist

```
refusing to restore: 3 file(s) already exist at the destination and would be replaced (…); re-run with --overwrite to replace them or --skip-existing to keep them
```

Since v0.43.0, `restore`, `download`, `browse`, `restore jobs download` and shell
`get` don't replace existing local files
([#915](https://github.com/scttfrdmn/cargoship/issues/915)). Nothing was written.
Restore into an empty directory, or re-run with `--skip-existing` (keep what's
there, restore the rest) or `--overwrite` (replace atomically). In the shell, use
`get -f`.

### Partial or failed restore

A restore fails loudly when a requested file is missing, truncated or doesn't
match its checksum, and prints the reasons. `restore --json` lists them in an
`errors` array. Re-run with the same selection (`--file`, `--hash`, `--dvc-stage`
or `--all`) and `--skip-existing`, so the files that already landed are kept and
only the rest are fetched again.

For Glacier and Deep Archive, a restore whose objects haven't thawed requests the
retrieval and exits `75` ([exit codes](/reference/exit-codes#pending-restores-75)).
Finish it with `cargoship restore jobs list|check|download`, or retry with
`--wait`. A job refused because files exist stays retryable with `--overwrite` or
`--skip-existing`, and a job saved before v0.43.0 with a relative directory needs
`restore jobs download --output DIR`. See [Restoring files](/guides/restoring).

### Delete or prune refused: a manifest can't be read

```
refusing to delete 20260721-a1b2c3d4: 1 upload manifest(s) under this prefix could not be read, so a version that depends on it can't be ruled out (…)
```

`delete` and `dataset prune` must read every manifest under the prefix to know
which uploads depend on the one being removed
([#919](https://github.com/scttfrdmn/cargoship/issues/919)). Fix the access
(usually `kms:Decrypt` or `s3:GetObject`) and retry. `delete --allow-unreadable`
deletes anyway, and any upload that depended on it becomes unrestorable. Prune has
no override. See [Destructive operations](/reference/commands/destructive).

### `sync` exits non-zero

- **A chunk failed.** No new version was written, so nothing claims the failed
  files are backed up. Fix the cause and run `sync` again.
- **"cannot read the previous sync state".** The previous manifest exists but
  can't be read: a 403, a KMS denial, throttling, an archived or corrupt
  manifest, or a broken chain. Since v0.44.0, `sync` refuses rather than quietly
  re-uploading everything as a new chain
  ([#992](https://github.com/scttfrdmn/cargoship/issues/992)). Fix the access, or
  run with `--force` for a deliberate full sync.

`sync` finds its previous version by the source's **absolute** path. Moving or
remounting the source directory looks like a first sync, and uploads everything.

### `migrate --delete-original` kept the original

`migrate` deletes the original archive only when every extracted file is in the
new upload at its size, and the archive held nothing the new format can't store
([#911](https://github.com/scttfrdmn/cargoship/issues/911)). Otherwise it keeps
the original, prints the reason, and exits `1`. Your data is in both places.
Check the reason before you delete the original by hand.

### Recovering a fleet writer

A [fleet](/enterprise/ghost-ship) writer's backups don't depend on the box that
wrote them. Recovery needs read access to the bucket and, for encrypted data,
`kms:Decrypt` on the key. It never needs the writer's identity or local state.

- **Find the data.** It depends on how the agent ran:
  - An agent started with `ghostship run --config-url s3://BUCKET/BASE` (signed
    config) writes to `s3://BUCKET/writers/<id>/`, at the **bucket root**
    ([#958](https://github.com/scttfrdmn/cargoship/issues/958)).
  - An agent started as `ghostship run SOURCE s3://BUCKET/BASE`, and
    `sync --writer-id`, write to `s3://BUCKET/BASE/writers/<id>/`.

  `cargoship fleet status s3://BUCKET --json` (or `s3://BUCKET/BASE` for the
  second form) lists each source's latest `upload_id`.
- **Restore the whole upload** into an empty directory:
  `cargoship restore s3://BUCKET/writers/<id>/uploads/<upload-id> ./out --all`.
  Restore is self-describing: the manifest carries the chunk layout and the
  encrypted data-key references.
- **Use a break-glass role, not the agent.** The restore identity needs
  `s3:GetObject` and `s3:ListBucket` on the writer's prefix and `kms:Decrypt` on
  the fleet key. The agent's own policy can't read its data back.
- **Config recovery is automatic.** An agent keeps running its last-good signed
  config when a refresh fails. Push a fixed, re-signed config (with a higher
  `version`) and the next cycle adopts it.
- **Check the immutability backstop** with `cargoship fleet lock-status s3://BUCKET`
  (versioning, Object Lock, abort-incomplete-MPU) before relying on point-in-time
  recovery.
- **The KMS key is the single point of failure.** Losing the fleet key loses the
  data. Back up or multi-Region the key. See [security](/project/security).

## See also

- [Fleet mode (ghostship)](/enterprise/ghost-ship) · [Fleet tutorial](/enterprise/fleet-tutorial)
- [Resuming interrupted uploads](/guides/resuming)
- [Verifying integrity](/guides/verifying)
- [Restoring files](/guides/restoring)
- [Exit codes](/reference/exit-codes)
- [Troubleshooting](/reference/troubleshooting) · [FAQ](/reference/faq)
