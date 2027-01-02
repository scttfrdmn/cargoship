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
  and the next run starts again. A failed write of the final manifest is read
  back first, since S3 may have stored it
  ([below](#may-or-may-not-be-stored-the-final-manifest-s-write-failed)).
- **An interrupted run can be resumed.** After Ctrl-C, a crash or a killed
  process, the chunks already stored stay in S3, a partial manifest
  (`manifest.partial.json.gz`, or `manifest.partial.encrypted.json.gz` for an
  `--encrypt-manifest` upload) records them, and a state file stays in
  `~/.cargoship/state/`. Resuming skips a chunk only when a stored chunk holds
  exactly the same files, with the same sizes and modification times
  ([#904](https://github.com/scttfrdmn/cargoship/issues/904)). A stored chunk
  it can't skip, because one of its files changed, is uploaded again; since
  v0.51.0 the final manifest leaves the old chunk out and the resume deletes its
  object once that manifest is stored, or names it in a warning if it can't
  ([#1440](https://github.com/scttfrdmn/cargoship/issues/1440)). Before, the old
  chunk stayed listed with no file bound to it, and stayed billed.

::: warning Re-running `upload` resumes only if you ask
- **In a terminal**, re-running the same command asks whether to resume. It asks
  only for a state under 7 days old that is at least 1% complete.
- **In a script or cron job** there is no prompt. Without `--resume`, a new
  upload starts under a new ID, and the partial upload stays in S3, billed.
- **`--resume`** resumes the interrupted upload of the same source and
  destination without asking, whatever its age. With nothing to resume it starts
  a new upload, so it is safe in a retry loop. If the upload it would resume
  already completed, it says so and exits `0`, uploading nothing, while the
  source is unchanged since that upload. Once the source changes, it starts a
  new upload ([below](#already-completed-nothing-to-resume)). If it can't look
  for an interrupted upload, as when the state directory `~/.cargoship/state`
  can't be read, it exits `1` and uploads nothing (since v0.54.0,
  [#2385](https://github.com/scttfrdmn/cargoship/issues/2385)). Before, it
  warned "Failed to check for interrupted uploads" and started a new upload,
  sending every file again. Fix the directory as the message says, and run it
  again. So too when a state file can't be read, as a corrupt one, and it may
  be the upload's: when no readable state of the upload is found, when the
  one found completed, or when the skipped file was saved after the one found
  was last saved, so it may be a later run of the same upload. The message
  names each file. Fix it, move it aside, or remove it with
  `cargoship resume clean <upload-id>`. An interrupted state of the upload is
  resumed beside a skipped file saved before it, with a warning for the file.
- **`--force-restart`** ignores the saved state and starts a new upload.
:::

## Scenarios

### Interrupted upload (Ctrl-C, network drop, crash)

Re-run the same command with `--resume`:

```bash
cargoship upload ./data s3://my-bucket/archives/ --resume
# → 🔄 Resuming upload 20260721-a1b2c3d4e5f60718 — already-uploaded chunks will be skipped.
```

`cargoship resume list` shows the saved states, and `cargoship resume <upload-id>`
resumes one without retyping the source and destination. See
[Resuming interrupted uploads](/guides/resuming).

- **The resume carries the upload's encryption.** It reuses the saved
  `--kms-key-id` and `--encrypt-manifest`. A different `--kms-key-id` is an
  error, and an encrypted upload resumed without its KMS settings is refused
  rather than finished in plaintext. `create upload --resume` reuses the key
  the upload's partial manifest records (or its local resume state, when the
  partial manifest records no encryption), and refuses another one (exit `2`)
  since v0.52.0.
- **The resume keeps the upload's shard count** (since v0.51.0). A
  `--shard-count` that disagrees with the one the upload started with exits `2`:
  resume without `--shard-count`, or start a new upload with `--force-restart`.
- **`create upload --resume` keeps the upload's storage class and shard count**
  (since v0.52.0), from its local resume state. Another `--storage-class`, or a
  `--shards` that disagrees, exits `2`: resume without the flag, or run it without
  `--resume` to start a new upload. Without the local state, it keeps the class
  the upload's stored objects are listed in.
- **The resume keeps the upload's project** (since v0.52.0). Every resume records
  the cost under the project the upload's local state records, and a `--project`
  that names another exits `2`.
- **A resume refuses another source's upload** (since v0.51.0): `refusing to
  resume: upload … is an upload of source … (this run: …)`, or of another bucket
  or prefix. Resuming it would add this run's files to that upload. Resume it with
  the source and destination it was started with, or start a new upload.
  `create upload --resume DIR` with no interrupted upload of `DIR` says
  `no interrupted upload of DIR found under …` and exits `1`.
- **`resume clean` deletes interrupted states too.** Without `--completed`, it
  also removes the state of interrupted uploads. Their objects then stay in S3,
  billed, and can't be resumed by re-running the command. Remove them with
  `cargoship delete s3://my-bucket/archives/uploads/<upload-id> --dry-run`
  (then without `--dry-run`); since v0.52.0 it also aborts their multipart
  uploads (below). Since v0.51.0 `delete` reads an interrupted upload's partial
  manifest. It keeps any
  object another upload names, and refuses while the partial manifest is less
  than 5 minutes old, since the upload may still be running. See
  [Deleting an interrupted upload](/guides/resuming#deleting-an-interrupted-upload).
- **Under a cost budget, the interrupted run leaves its reservation** (since
  v0.56.0; under a volume quota too, since v0.57.0). Every upload that shares
  the budget store counts what the run stored for 7 days, or until a resume
  records it and replaces the reservation. Neither `resume clean` nor
  `delete` removes it. After you delete the upload instead, `cargoship
  budget release <upload-id>` does, once a second dry run of the same URL
  says `nothing else is stored under its uploads/<upload-id>/`, after a first
  that listed its objects. A run stopped in its first chunk may have stored
  nothing, so its first dry run says that already: see
  [A run stopped in its first chunk](/guides/cost/budgets#a-run-stopped-in-its-first-chunk),
  and [Uploads in flight](/guides/cost/budgets#uploads-in-flight) for the rest.

### A resume is refused

Since v0.52.0 a resume checks what it would complete before it uploads
anything: the version an `--incremental` upload builds on, against the
[snapshot](/reference/glossary#parent-snapshot) the upload saved of it; the
dataset's version numbers; the version chain; the upload's encryption; and
its [source root](/reference/glossary#source-root). A refusal before the
resume writes anything keeps the local state, and the message says why and
what to run.

1. **Read the message.** It names the check and the way on. Exit `2` is a
   usage error, such as a version number another upload took, or a weaker
   encryption than the version it builds on; exit `1` is a version that
   changed, was deleted, or can't be read.
2. **When the version it builds on changed or is gone,** the interrupted
   upload can't be completed. Delete what it stored
   (`cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id> --dry-run`, then
   without `--dry-run`) and its state (`cargoship resume clean <upload-id>`).
   Then run the sync again, let a fleet agent run its next cycle, or
   `upload --incremental` with the dataset's current manifest as
   `--prev-manifest`, whichever the message names.
3. **When a check couldn't run** (a `503 SlowDown`, a timeout), nothing was
   deleted and the state is kept: run the resume again.
4. **When a listing is denied,** grant the permission the message names, then
   run the resume again.
5. **When the files it stored aren't there:**
   `refusing to resume upload …: N of the M files it stored from … are not there now, over the default 50% cap: …`
   (since v0.53.0, [#2204](https://github.com/scttfrdmn/cargoship/issues/2204)),
   or `refusing to resume upload …: it stored N files from …, and none of them is there now`
   (since v0.52.0). Resuming would drop those files from the upload and
   delete the objects that hold them, so nothing was stored or deleted, and
   the state is kept.
   - **Look at the files it names** (the first five, relative to the
     source). Files under one directory that is empty now usually mean a
     share or sub-mount isn't mounted there: `df` on that directory names the
     filesystem above it, not the share. Mount it and run the resume again.
     Files missing from all over the tree, among others that are there, look
     more like deletions.
   - **If the files really were deleted,** the upload can't be completed as
     it was. Remove its state, then what it stored, and start again:

     ```bash
     cargoship resume clean <upload-id>
     cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id> --dry-run
     cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id>
     ```

     `delete` refuses while the upload may still be running: within 5
     minutes of anything written under it, or 15 minutes of a part sent to a
     multipart upload there. Then run the upload or the sync again.
   - **The cap can't be raised for a resume.** It is the `--max-delete-percent`
     the sync ran with, or the watch path's `max_delete_percent` for a fleet
     cycle; for an upload it is 50%.
6. **When its partial manifest isn't trusted** (an `--encrypt-manifest`
   upload, since v0.54.0,
   [#2364](https://github.com/scttfrdmn/cargoship/issues/2364)). The partial
   manifest records which files the interrupted run stored, which the resume
   skips, so a resume reads only one sealed under the upload's own KMS key.
   Nothing was stored, and the state is kept.
   - `… is sealed under KMS key …, not under the upload's key, …`: if the
     message says `(now key …)`, the upload's `--kms-key-id` alias was
     re-pointed while it was interrupted. Point the alias back at the key it
     named when the upload started, and run the resume again. Otherwise
     someone stored a partial under another key: start the upload again as
     a new one.
   - `refusing a possible downgrade to a plaintext manifest: … is a plaintext one, …, stored …`
     (or `… which S3 gave no date for …`): the encrypted partial manifest
     isn't there, and a plaintext one is. Only a release before v0.43.0
     stored an `--encrypt-manifest` upload's partial in plaintext. Start the
     upload again as a new one (without `--resume`) and remove the state
     with `cargoship resume clean <upload-id>`.
   - `… its partial manifest is encrypted, …. The plaintext partial manifest beside it (manifest.partial.json.gz) is not read …`
     (`create upload --resume`, exit `2`), or
     `… Its partial manifest is encrypted, …; the plaintext one beside it (manifest.partial.json.gz) is not read …`
     (a resume without the KMS settings): resume it with
     `cargoship resume <upload-id>`, on the host that started it, which reads
     the encrypted one.
   - `… stored s3://… under KMS key …, and nothing else records the key it was started with …`
     (`create upload --resume`, exit `2`): this host has no local resume
     state of the upload, so only its partial manifest, if it has one,
     records its key, and anyone who may write to the bucket can store that.
     An object it stored is under a KMS key this run wouldn't store the rest
     under. Resume it with `cargoship resume <upload-id>` on the host that
     started it. With no partial manifest, an upload started without
     `--encrypt-manifest` also resumes here with `--kms-key-id` set to the key
     the message names. If it names an alias with the key it points at now,
     or the bucket's default encryption, and that changed while the upload was
     interrupted, an upload started without `--encrypt-manifest` may point the
     alias or set the default back and resume here. If
     it says instead that the encryption of the objects `can't be checked`
     (exit `1`), grant what it names (`s3:ListBucket`, `s3:GetObject`,
     `s3:GetEncryptionConfiguration` or `kms:DescribeKey`) and run the command
     again, or pass the key you know it was started with (`--kms-key-id ""` for
     none, which is right only if the key the message names is the bucket's
     default). Pass it only for an upload started without `--encrypt-manifest`:
     `create upload` writes the manifest in plaintext, and with the encrypted
     partial manifest gone nothing here tells whether it was. Resume one that
     was with `cargoship resume <upload-id>` on the host that started it.
   - `refusing to resume upload …: its local resume state records that it was started without --encrypt-manifest, and an encrypted partial manifest is stored for it, …, so the two disagree …`
     (exit `1`):
     anyone who may write to the bucket can store that object. If the upload
     was started without `--encrypt-manifest`, delete the object the message
     names, and run the resume again.

   To start again, first delete what the interrupted run stored
   (`cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id> --dry-run`, then
   without `--dry-run`), or it stays billed.

See [What a resume keeps](/guides/resuming#what-a-resume-keeps) for each
check, and [Troubleshooting](/reference/troubleshooting#uploads) for the
messages.

### "already completed": nothing to resume

```
✅ Upload 20260721-a1b2c3d4e5f60718 already completed — nothing to resume: its final manifest s3://…/manifest.json.gz is stored.
   Its local resume state is marked completed now, so nothing offers to resume it again, and `cargoship resume clean --completed` removes it.
   /data/projects is unchanged since, so there is nothing to upload.
```

A finished upload isn't resumed: the resumed run would overwrite its chunks and
manifest ([#904](https://github.com/scttfrdmn/cargoship/issues/904)). Its local
resume state was left by a run that stopped after it stored the manifest and
before it removed the state (`kill -9`, the OOM killer, a crash, a closed SSH
session). Since v0.52.0 the resume marks that state completed and says so, so
nothing offers to resume the upload again
([#1756](https://github.com/scttfrdmn/cargoship/issues/1756)), and exits `0`:
there is nothing to resume, so a retry loop around `upload --resume` ends
([#1786](https://github.com/scttfrdmn/cargoship/pull/1786)). `upload --json`
prints the upload's `upload_id` and `manifest_key`, with
`"already_completed": true`, and `create upload --resume --progress-format json`
prints the directory's line with them.

`upload --resume` and `create upload --resume` do nothing only while the source
is unchanged since that upload: no file new, changed or gone, by size and
modification time, as an incremental upload compares a file. The upload's
exclude patterns apply. An incremental upload records only what changed in it,
so the source is compared with the files of its whole chain, and a file gone
doesn't count, since `upload --incremental` records none. Once the source has
changed, the run is a new upload, as with no state, and removes the completed
upload's state, which it supersedes:

```
--resume: upload 20260721-a1b2c3d4e5f60718 already completed, and /data/projects changed since (1 new, 0 changed and 0 gone): starting a new upload. The completed upload's local resume state is removed.
```

Before v0.52.0 it exited `1`, `already completed … refusing to resume it`,
changed source or not, until the state was removed, so a retry or cron loop
around `upload --resume` never ended, and stored none of the source's changes
([#1786](https://github.com/scttfrdmn/cargoship/pull/1786)). If the
completed upload's manifest, or the versions it builds on, can't be read, the
run exits `1`: whether the source changed can't be told.
`cargoship resume <upload-id>` names its upload, and never starts another, so it says "already
completed" without comparing.

Nothing is done only under the encryption, storage class and tiers the upload
was stored with, too. These exit `2` and keep the state, as the resume of an
interrupted upload is refused for them
([#1786](https://github.com/scttfrdmn/cargoship/pull/1786)):

- `upload --resume` with a `--kms-key-id` or `--encrypt-manifest` the upload
  wasn't started with, or `create upload --resume` with such a `--kms-key-id`,
  or either under `security.require_encryption` when it was started without a
  key;
- a `--storage-class` that names another class, or, on `create upload
  --resume`, any `--storage-class` on an upload stored with `--auto-tier`,
  whose tiers it keeps;
- `--auto-tier` added to an upload started without it, or left off one started
  with it;
- a `--tier-*` flag with another value.

Flags that only shape how a run writes, such as `--shard-count`, the chunk
flags or `--direct-upload`, don't matter: nothing is written. Once the source
has changed, the new upload takes the run's own flags, a `--kms-key-id`
included.

A resume keeps the encryption an upload was started with, so the new upload
doesn't silently drop the completed one's
([#1786](https://github.com/scttfrdmn/cargoship/pull/1786)). When that upload
was stored under a KMS key, or with `--encrypt-manifest`, and the run names no
encryption (no `--kms-key-id`, no `--encrypt-manifest`, no `storage.kms_key_id`
in the config file), it exits `2`, names what the upload was stored with, and
keeps the state. So does every other run that would store less encryption
than the completed upload has, the data with no key or the manifest in
plaintext, whatever it passes: a key and not `--encrypt-manifest`, of an
upload stored with `--encrypt-manifest`; `--kms-key-id ""`;
`--encrypt-manifest=false`. Another key, with `--encrypt-manifest` kept, is
taken. Pass `--kms-key-id` (and `--encrypt-manifest`) to store the new upload
encrypted, or run without `--resume`, the way to store less, to store it
unencrypted.
`create upload` takes no `--encrypt-manifest`, so for an upload stored with it
`create upload --resume` always exits `2`, and names the `cargoship upload …
--encrypt-manifest` command that stores the new upload as the completed one is.

`create upload --resume --upload-id ID` of a completed upload this machine has
no local resume state of (it ran on another host, or `cargoship resume clean`
removed the state) compares the directory with the upload's final manifest
too. Unchanged, there is nothing to do; a `--kms-key-id` the manifest doesn't
record exits `2`, and so does any `--storage-class`, which the manifest doesn't
record, so it can't be checked: run without it. Changed, the run is a new
upload, held to the encryption as above.

The completed upload stays changed since, so each later `create upload
--resume --upload-id ID` of the changed directory starts another new upload.
The run that starts one names it on stderr:

```
⚠️  --resume: upload 20260721-a1b2c3d4e5f60718 is complete, and /data/projects changed since it, so this run starts new upload 20260722-9f3a6c2e1b0d4f57. A later run with --upload-id 20260721-a1b2c3d4e5f60718 starts another new upload, every time: run it with --upload-id 20260722-9f3a6c2e1b0d4f57 instead.
```

A script that resumes by `--upload-id` passes the new ID from then on.

A state marked completed whose final manifest S3 refuses to check (a `HeadObject`
that fails other than with 404) exits `1`, as the resume of a state not marked
does. Before, the run started a new upload of the source, under a new ID. Use
`--force-restart` to start a new upload regardless.

1. An upload is killed after its final manifest is stored.
2. A later run offers to resume it, from the state it left.
3. The resume finds the upload complete, as above, marks the state completed
   and exits `0`. `cargoship resume <upload-id>` and `create upload --resume`
   do the same.
4. Another `upload --resume` says the same while the state is kept and the
   source is unchanged. It doesn't start a new upload of the source until the
   source changes.
5. `cargoship resume clean --completed` removes the state.

Before v0.52.0 the state wasn't marked, so `resume clean --completed` didn't
remove it, and the resume was refused with "refusing to resume it" and exit
`1`. If the run warns that the state couldn't be marked, delete the files it
names: the state file, and the parent snapshot beside it if there is one. To
upload the source again as a new upload, run the command without `--resume`,
or with `--force-restart`.

### A run left files out: exit 1, with its manifest stored

```
⚠️  Upload 20260721-a1b2c3d4e5f60718 left out 2 files that vanished, were replaced or changed while they were read. Its manifest records every other file; run it again to store them as they are then:
   • "db/app.db", changed: …
```

Since v0.53.0 a file that vanished, was replaced or changed while an
`upload`, `sync`, `create upload`, `migrate` or fleet cycle read it is left out
of the run, rather than stored torn or failing the whole run
([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)). The run stored
and recorded every other file and wrote its manifest, so that version
restores. It exits `1`, and `--json` lists the files under `skipped_files`. A
sync doesn't record a file it left out as deleted, so the version before it
still restores its copy. A fleet cycle shows it as a warning beside a healthy
source. See [Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload).

1. **Run it again once the files hold still.** The next sync, or the next
   fleet cycle, stores them as they are then. An `upload` run again is a new
   upload of the whole source, a second copy.
2. **Files written all the time,** such as a database, a VM image or a busy
   log, change during every run. Back them up from a filesystem snapshot or
   the application's dump, or pause their writers during the run, and exclude
   the live files from the run that reads the rest. See
   [Backing up live data](/guides/backing-up-live-data).
3. **Too many left out:** `refusing to record the upload: it left out N of M files (more than P%) …`
   wrote no manifest. A share unmounted, or deleted, while the run read it
   looks like files vanishing one by one. Check the source and run it again.
   If the source really changes that much, a sync's `--max-delete-percent`,
   or a watch path's `max_delete_percent`, raises the share (`100` turns the
   check off); an upload's is 50%.

#### The object of a file left out

```
⚠️  Left s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/files/logs/active.log, the object of a file the run left out because it changed while it was uploaded, which this run doesn't delete. No manifest lists it, and it is stored and billed until you delete it; the budget counts it
```

A file uploaded as its own object (direct mode) that changed during each of
its uploads leaves an object under the run's `uploads/<upload-id>/` when any
of those uploads stored one, or may have. The run deletes it once its
manifest is stored. Before v0.54.0 only the last upload was looked at, so an
object an earlier one stored was neither deleted, named nor counted
([#2311](https://github.com/scttfrdmn/cargoship/issues/2311)). Since
v0.58.0 an upload stored nothing only when S3 refused each of its attempts,
the SDK's retries included, or none connected. Before, its last attempt's
refusal was taken for the whole upload, so an attempt before it whose answer
was lost, or was a `5xx`, which S3 can still store, left an object nothing
deleted or counted ([#3153](https://github.com/scttfrdmn/cargoship/issues/3153)). A
fleet writer's role can't delete, so a ghostship cycle leaves it and names
it, as does a run whose delete S3 refused (`which it couldn't delete: …`).
A fleet writer's object is under `s3://BUCKET/writers/<id>/uploads/<upload-id>/`
(at `BASE/writers/<id>/` for an agent run without a signed config), and its
location is the part before `/uploads/`.

Removing it is safe, because no manifest names that object: the file isn't
in this version, and the version that stores it next stores it under its own
upload. `cargoship delete` would remove the whole version, and `cargoship
scuttle` removes only whole prefixes. So remove that one key, as the warning
prints it, from an operator role with `s3:DeleteObject` there (not the
writer's role), then let the budget see that it is gone:

```bash
aws s3 rm 's3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/files/logs/active.log'
cargoship budget reconcile PROJECT --location s3://my-bucket/archives          # a preview
cargoship budget reconcile PROJECT --location s3://my-bucket/archives --apply
```

- `PROJECT` is the run's `--project`. For a run with none, leave it out: the
  reconcile then checks every project's entries. Run it with the budget store
  the run recorded to. It corrects the upload's entry to what is stored
  (`resized`). Within 15 minutes of the run (`--min-age`) it leaves the entry
  for a later run. With no budget store, the `aws s3 rm` is all.
- In a versioned bucket, as a fleet bucket with Object Lock is, `aws s3 rm`
  adds a delete marker. The object's version stays, and is billed, until a
  lifecycle rule expires noncurrent versions, or until that version is deleted
  once any Object Lock retention on it ends. The reconcile counts it as gone
  meanwhile, which errs low.

### "cleanup incomplete": a failed upload left objects behind

```
Error: pipeline completed with 2 errors; cleanup incomplete: deleted 5 of 7 objects; 2 left: s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/files/a.txt (AccessDenied), …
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
remove the rest of the upload with `cargoship delete`, previewing first:

```bash
cargoship delete s3://my-bucket/archives/uploads/<upload-id> --dry-run
cargoship delete s3://my-bucket/archives/uploads/<upload-id>
```

Since v0.51.0 `delete` removes an upload that saved no manifest, as a failed one
hasn't ([#1563](https://github.com/scttfrdmn/cargoship/issues/1563)): it lists
`uploads/<upload-id>/`, deletes only what is there, keeps any object another
upload names, and refuses while anything there was written in the last 15
minutes, since the run may still be going. You can also remove each listed object
with `aws s3 rm s3://…`. As a last resort, `scuttle` removes everything under a
prefix with none of `delete`'s checks:
`cargoship scuttle --bucket my-bucket --prefix archives/uploads/<upload-id>/ --dry-run`,
then run it again without `--dry-run`.

### "may or may not be stored": the final manifest's write failed

```
⚠️  Upload 20260721-a1b2c3d4e5f60718: the final manifest is unconfirmed
Error: the final manifest s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/manifest.json.gz may or may not be stored: its write failed (…), and reading it back failed (…). Nothing was deleted, so every object it would name is kept. Run the same command with --resume: it writes the manifest if it isn't stored, and if it is, says the upload already completed, which it then is
```

Or, when the key was read back and nothing was there:

```
Error: the final manifest s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718/manifest.json.gz may or may not be stored: its write failed (…), and a read of the key found nothing there, but S3 got an attempt of the write that it didn't refuse, which it can still store, so the manifest may yet appear. Nothing was deleted, so every object it would name is kept. Run the same command with --resume: …
```

A write can fail after S3 stored it: the response, and the response to every
retry, was lost, as when the network drops. So when the final manifest's write
fails, `upload` and `sync` read the manifest's key back before they delete
anything ([#1622](https://github.com/scttfrdmn/cargoship/issues/1622)). They
skip the read when the write already settles it: each attempt of it stored
nothing, so nothing is stored, or the write's own check found another
upload's manifest at the key. An attempt stored nothing when S3 answered it
with a 4xx such as `AccessDenied`, or with `501 NotImplemented`, or when its
connection was never made, as when the endpoint's name didn't resolve or its
dial was refused, so none of it was sent. A `412` or `409` isn't such an
answer: each says an object is at the key, or is about to be. Nor is a reset
or a timeout once the connection was made. One refused retry doesn't settle
it: the SDK retries an attempt that got no answer, or a `5xx`, and S3 can
still store that attempt
([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)).

- **The manifest stored there is this run's**, byte for byte: the upload is
  complete, and the run says
  `✅ Manifest uploaded: … (stored; the response to its write was lost)`.
- **Another upload's manifest is stored there**: the run failed, as above.
- **Nothing is stored there, and S3 got an attempt it didn't refuse**: one
  whose answer was lost, or was a `5xx`, `412` or `409`. S3 can store such an
  attempt after the read, or the object a `412` or `409` says is at the key,
  so the manifest may yet appear. The run deletes nothing and keeps
  its resume state, as when the key can't be read back (below), and its error
  says `may or may not be stored … the manifest may yet appear`. Rerun as
  below: a resume finds the manifest if it has appeared, and writes it if
  not. Before v0.58.0 the run failed and, with cleanup on, deleted what it
  stored, so a write S3 stored later published a manifest that named deleted
  data ([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)).
- **Each attempt stored nothing**: S3 refused it, or it was never sent, as
  above. The run doesn't read the key, and failed. With cleanup on, as in a
  default `upload` or `sync`, it deletes what it stored, as above, and says
  `Upload incomplete: every file was stored, but the final manifest was not written, so the next run uploads them again`.
  Since v0.52.0 a run with cleanup off (`create upload --cleanup-on-failure=false`,
  or a [`ghostship`](/enterprise/ghost-ship) cycle) and a resumed run keep
  their partial manifest and resume state instead, and say
  `…; resuming the upload writes it`
  ([#1899](https://github.com/scttfrdmn/cargoship/issues/1899)). Fix the
  cause, for example grant `s3:PutObject` on
  `uploads/<upload-id>/manifest.json.gz` after an `AccessDenied`, then run
  `cargoship resume <upload-id>`.
- **The key can't be read back either**: the run deletes nothing, keeps its
  resume state, prints the message above on stderr and exits `1`. After
  `upload` (or `create upload`), run the same command with `--resume`. It
  writes the manifest if it isn't stored, and if it is, says "already
  completed — nothing to resume" and exits `0`: the upload is then complete. If
  the source changed since, it starts a new upload instead (as
  [above](#already-completed-nothing-to-resume)). After `cargoship resume <upload-id>`,
  run it again. After `sync`, run `sync` again. If the manifest is stored, it
  finds that version; if not, it uploads the changes again, and the first run's
  objects stay under `uploads/<upload-id>/`, so its version restores if its
  manifest appears later. After `migrate`, which keeps the original archive,
  run `cargoship resume <upload-id>`. Since v0.58.0 `migrate` keeps the
  extracted files and the upload's resume state for it, with `--keep-temp` or
  without, and says where the files are: remove them once the resume
  completes. Before v0.54.0 `migrate` said only
  `pipeline completed with errors: 1 errors`
  ([#2314](https://github.com/scttfrdmn/cargoship/issues/2314)). Before
  v0.58.0, without `--keep-temp`, it removed the extracted files and said to
  check the upload with `cargoship verify`, and if it wasn't stored, to
  `cargoship delete` it. Don't delete an upload whose manifest may yet
  appear: a manifest stored after the delete names objects that are gone
  ([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)). A [`ghostship`](/enterprise/ghost-ship) agent
  logs the error, and its next cycle is the rerun. Since v0.52.0 an agent
  whose role can't read its manifests, as a policy made before v0.51.0 can't,
  records the version first, beside its manifest cache entry
  ([#1952](https://github.com/scttfrdmn/cargoship/issues/1952)). Its next
  cycle lists the manifest's key, which the role may list. If S3 lists the
  manifest the cycle sent, by its size and ETag, the cycle builds on that
  version. If nothing is there, it uploads the changes again. Before, the next
  cycle built on the version before, as its cache still named it, so when the
  manifest was stored, the dataset got a second version of the same change.
  That still happens when another object is at the key, or the listing is
  denied. The heartbeat warning says so from the first cycle that finds it,
  failed or not, until a cycle stores that second version. Under a KMS key
  the manifest's ETag isn't the MD5 of its bytes, so its size alone is
  matched when the config sets `s3_config.kms_key_id`, or S3 reported SSE-KMS
  on the agent's writes, as for a bucket whose default encryption is SSE-KMS.
  Without either, as on an S3-compatible store whose ETags aren't MD5s, the
  cycle uploads the changes again, and warns.

A `sync` or `ghostship` cycle whose only change is deletions writes its
manifest itself: the version stores nothing else. Since v0.52.0 it settles a
failed write the same way
([#1933](https://github.com/scttfrdmn/cargoship/issues/1933)). Its own manifest
at the key is the version recorded. A key that can't be read back fails with
the message above, and `sync` adds
`Run sync again: if the manifest is stored, it finds upload <upload-id> as the newest version; if not, it records the deletions again`.
So, since v0.58.0, does nothing at the key after an attempt S3 didn't refuse,
with `… the manifest may yet appear` in the message
([#3136](https://github.com/scttfrdmn/cargoship/issues/3136)). A write each
of whose attempts stored nothing, as above, fails without a read, with
`record deletions: no manifest was written, so the deletions aren't recorded: …`.
In v0.51.1 each failed with only `record deletions: …`, so a version S3 had
stored failed its sync, and nothing said a version might exist.

The run that lost the response fails before it records the upload's cost in
the budget. Since v0.52.0 the run that finds the upload stored records it, once,
from its final manifest at `s3://<bucket>/<prefix>`
([#1934](https://github.com/scttfrdmn/cargoship/issues/1934)): `upload --resume`,
`create upload --resume` or `cargoship resume <upload-id>` that finds the final
manifest stored and says "already completed", or the next `sync` or ghostship
cycle that builds on the version. It records it as it records an upload of its
own, with the budget rules that apply to any upload: it records when it has a
project or a budget store exists, and a ghostship cycle only into a budget store
that exists. The project is the one the upload's resume state records, the one
it was started under, as every resume takes it, with the `--tag` values the
state records; the run's own `--project` and `--tag` only when the state
records no project. A dry run records nothing. It records only what
this machine's resume state names, and only while the budget has no entry of the
upload, so a second run records nothing. A ghostship agent reads the budget
store again before it checks, so it doesn't record a version that a resume or a
reconcile recorded since its last cycle. A resume state that can't be read is a
warning naming the reconcile command below, and a cycle that then fails carries
that warning in its error. `cargoship resume` of a state already marked completed doesn't
look at S3, so it records nothing; `upload --resume` of it does. The manifest
doesn't say which class each object is in, so an `--auto-tier` upload is
recorded whole in one class, the one its resume state names, not per class as a
run that stores it records it; `cargoship budget reconcile` checks it against
the classes S3 lists. When nothing records it (the resume state was removed or
can't be read, the run was on another host, or the manifest couldn't be read),
record it with
`cargoship budget reconcile <project> --location s3://<bucket>/<prefix> --adopt --apply`,
after a dry run without `--apply`.

Releases up to v0.51.1 counted every failed manifest write as a failed run, and
its cleanup deleted the objects a stored manifest names. In a `sync` (v0.51.0 and
v0.51.1) that was silent: the next sync found the stored version, which matched
the source, and uploaded nothing. `cargoship verify --deep` on a version reports
any object it names that is gone.

### Orphaned S3 multipart uploads

A killed upload can leave incomplete multipart uploads. They are billed, they
don't appear in `aws s3 ls`, and `aws s3 rm --recursive` does not remove them
([#715](https://github.com/scttfrdmn/cargoship/issues/715)). Since v0.52.0
`cargoship delete` aborts those under the upload it deletes, once none of them
has received a part for 15 minutes
([#1616](https://github.com/scttfrdmn/cargoship/issues/1616)). For any other,
list and abort them:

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
  upload never completed: resume it, upload again, or remove it with
  `cargoship delete`. Chunks with no manifest at all are what a run that stopped
  before it saved one leaves, such as a `sync` that was interrupted or crashed.
  `cargoship delete` removes those too, since v0.51.0.
- **"exists but could not be read" or "could not be parsed".** The manifest is
  there, and reading it failed. For `manifest.encrypted.json.gz` that is usually a
  KMS denial: your identity needs `kms:Decrypt` on the key the upload used. Before
  v0.43.0 this case was reported as `NoSuchKey`
  ([#912](https://github.com/scttfrdmn/cargoship/issues/912),
  [#919](https://github.com/scttfrdmn/cargoship/issues/919)).
- **`this archive needs a newer cargoship: manifest format version "3.x" is newer
  than this cargoship reads`.** The manifest has a newer major format version.
  Install a newer CargoShip. Before v0.51.0 this message began
  `manifest format version …`
  ([#1582](https://github.com/scttfrdmn/cargoship/issues/1582)). Since v0.52.0
  a newer format that changes the type of another field gets it too: such a
  manifest failed to parse, and read as damaged
  ([#1849](https://github.com/scttfrdmn/cargoship/issues/1849)).
- **"this archive needs a newer cargoship: its manifest requires the format
  feature(s) …".** The manifest requires a
  [format feature](/reference/format/#format-features) this version doesn't
  understand, and reading it anyway could misread it. Install a newer CargoShip.
- **"refusing a possible downgrade to a plaintext manifest" / "… is not
  trusted".** See [below](#a-restore-refuses-the-manifest-as-not-trusted).

Without a usable manifest the data is still recoverable by hand, given access
to its objects and keys: chunks are `tar.zst` (or `.tar`) objects and
direct-upload objects are the files themselves.
See [Manual extraction](/reference/format/archive-layout#manual-extraction-with-standard-tools).

### A restore refuses the manifest as not trusted

```
restore refused: upload 20261203-9f3a6c2e1b0d4f57's data is stored with SSE-KMS under arn:aws:kms:…:key/… (object …), but its plaintext manifest s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57/manifest.json.gz is stored with SSE-S3 (AES256), not under a KMS key. … it is not trusted; if you know the manifest is genuine (…), pass --trust-plaintext-manifest
```

Since v0.51.0, `restore` (and so a `dvc pull`), `restore jobs download`, `download`,
`browse`, the archive shell and `verify --deep` refuse a plaintext manifest that
isn't stored under the KMS key of the data it describes; plain `verify` warns
([#1560](https://github.com/scttfrdmn/cargoship/issues/1560),
[#1581](https://github.com/scttfrdmn/cargoship/issues/1581)). CargoShip has stored
such a manifest under the data's key since v0.44.0, and storing an object under a
key takes the right to use it. So a manifest stored without the key may have been
written by someone who can write to the bucket but can't use the key: for example,
to replace an encrypted manifest and leave a file out of the restore. Nothing was
written from it. Before you pass `--trust-plaintext-manifest`, find out where it
came from:

1. **Is there an encrypted manifest?** List the upload:
   `aws s3 ls s3://my-bucket/archives/uploads/<upload-id>/`. A
   `manifest.encrypted.json.gz` beside the plaintext one means the upload was
   encrypted with `--encrypt-manifest`, and the plaintext manifest shouldn't be
   there at all. On a bucket with Versioning, list the manifest key's history too:
   `aws s3api list-object-versions --bucket my-bucket --prefix archives/uploads/<upload-id>/manifest`.
   An older version of the key stored under the KMS key, or a delete marker on the
   encrypted manifest, shows what was replaced.
2. **Who wrote it?** CloudTrail data events, if they're on for the bucket, record
   each `PutObject` on the key, with the identity and time. A write by your own
   upload role at the time of the upload points to a genuine manifest; one by
   another identity, or later, doesn't.
3. **Is there an innocent explanation?** A manifest copied or rewritten by hand
   (`aws s3 cp` without `--sse aws:kms`, or a copy to another bucket) is stored
   under the bucket's default encryption, and so is one written by a CargoShip older
   than v0.44.0 after that release. Compare it with your own record of the upload,
   such as `upload --json` output or the files you expect it to hold. A version
   that records only deletions, written by `sync --track-deletes` after
   `--kms-key-id` changed, was refused this way by v0.52.x, naming the old key
   as the data's and the new one as the manifest's. That was a false refusal
   ([#2194](https://github.com/scttfrdmn/cargoship/issues/2194)), and a release
   with the fix reads it without the flag. A plaintext version over an encrypted
   one, refused as stored under another key than the encrypted version's data
   ([#2232](https://github.com/scttfrdmn/cargoship/issues/2232)), is genuine only
   if an `upload --incremental` without `--encrypt-manifest`, by a CargoShip
   older than v0.52.0, wrote it after the key changed.

From Glacier or Deep Archive, since v0.54.0, the restore finds this before it
requests any retrieval. It doesn't retrieve the chunks whose reads it would
refuse, so you aren't billed for them and the restore doesn't wait on them. It
names them, and restores the rest
([#2148](https://github.com/scttfrdmn/cargoship/issues/2148); see
[Chunks whose reads would be refused](/guides/restoring#refused-chunks)).
It doesn't read such a chunk in GLACIER_IR or an IA class either, since S3
bills each GB read
([#2458](https://github.com/scttfrdmn/cargoship/issues/2458)).
A restore with the flag then prices them, and requests the retrieval of the
archived ones. For a saved job, pass the flag to the restore, run again, not
to `restore jobs download`: the job's download doesn't read the chunks its
restore didn't retrieve or price. When none of them is archived, and the
first job's restored copies are still readable, the restore restores them at
once. Otherwise it saves a new job: download that one, as the first stays
`ready`.

If the manifest is genuine, pass `--trust-plaintext-manifest` to the command (the
DVC remote can't pass it; see
[the DVC plugin](/guides/dvc/plugin#a-plaintext-manifest-is-refused)). To stop
needing the flag, copy the manifest object in place under the data's key:
`aws s3 cp s3://…/manifest.json.gz s3://…/manifest.json.gz --sse aws:kms --sse-kms-key-id KEY`.

If it isn't genuine, treat it as an incident: someone with write access to the
bucket wrote it. On a versioned bucket, restore the earlier version of the
manifest key (or remove the delete marker over the encrypted manifest), then run
`verify --deep` again. Rotate the credentials that wrote it, and review who can
write to the bucket. See the [security model](/project/security#plaintext-manifests-over-kms-encrypted-data).

Since v0.55.0 `balance --execute`, its dry run and `--repair` make this check
of the upload's version chain before they plan or write anything.
`--execute` and `--repair --execute` refuse such a manifest, exit `1`, and
change nothing. A dry run says the run would be refused, and exits `1`
([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). Before, a
balance rewrote the files such a manifest names into new chunks outside KMS
and deleted the chunks under the key, and `--repair --execute` stored it again
under the key its content records, after which readers trusted it. For a
genuine manifest, pass `balance --trust-plaintext-manifest`. What that run
stores of it is stored as the manifest was, so readers still refuse it
without the flag: store it again under its data's key, as above, to have
them trust it. A repair of a manifest readers trust is stored as its data
is stored, with its algorithm and S3 Bucket Key setting, or, when none of
its data is under a KMS key, as the manifest object is stored: never under a
key only the manifest's content records, which whoever wrote the manifest
chose. When a repair is to be stored and how its data is stored can't be
read, it stops with nothing changed, and a dry run of it exits 1 too
([#2654](https://github.com/scttfrdmn/cargoship/issues/2654)). A repair
of a manifest whose content records no key is stored the same way, as far
as that can be told, and is never refused for it. When nothing shows how it
is stored, the repair is stored as the bucket stores objects by default, as
before, and a warning says so. A rerun that removes a
pre-#1012 copy, and has to store the manifest again, stores it as it was
stored ([#2841](https://github.com/scttfrdmn/cargoship/issues/2841)).

`sync`, `upload --incremental` and a `ghostship` cycle make the same check of
the version chain they build on, and refuse such a manifest too: `sync` and
`upload --incremental` exit `1`, and a cycle fails with the refusal as the
source's `last_error`
([#1629](https://github.com/scttfrdmn/cargoship/issues/1629),
[#1652](https://github.com/scttfrdmn/cargoship/issues/1652)). For a genuine
manifest, pass `sync` or `upload --incremental` `--trust-plaintext-manifest`.
Otherwise store a full version that doesn't build on it: `sync --force`, an
`upload` without `--incremental`, or, for a fleet writer, the full-version
command its refusal names.

Since v0.55.0 `dataset prune` makes the check too, of each version it keeps
and the versions each builds on, before it plans anything, in a dry run too.
It refuses such a manifest, exits `1`, and changes nothing
([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). Before, it
compacted a planted version, stored the compaction under the dataset's key, and
deleted the data of the files the plant recorded deleted, and `verify --deep`
then passed. For a genuine manifest, pass `dataset prune`
`--trust-plaintext-manifest`. A kept version it compacts is then stored again
as its manifest was, and readers still refuse it without the flag: store it
again under its data's key, as above, to have them trust it. A kept version
it doesn't compact stays as it was. If the manifest isn't genuine, treat it
as an incident, as above, before you prune.

#### Data stored over since its manifest

```
⚠️  The manifest is not trusted: upload 20261203-…'s plaintext manifest s3://my-bucket/archives/uploads/20261203-…/manifest.json.gz couldn't be checked against how the data it reads is stored: its data was copied or re-stored outside KMS, or stored over, since its manifest was written: upload 20261203-…'s data object s3://my-bucket/archives/uploads/20261203-…/shard-0/chunk-0.tar.zst (and 2 more of its data objects) is stored outside KMS, and S3 dates it after its manifest …
```

Since v0.54.0 ([#2397](https://github.com/scttfrdmn/cargoship/issues/2397)).
Genuine data is stored before its manifest, so data outside KMS that S3 dates
after its version's manifest was stored there since. It shows nothing of the key
the version records, or that its manifest is stored under. When every data object
of the version that was looked at is like that, or some are and the rest are
outside KMS too, as the first objects of a version a resume before v0.51.0
stored outside KMS ([#1527](https://github.com/scttfrdmn/cargoship/issues/1527)),
nothing shows how its data was stored. The version, and every version that builds on it, isn't trusted: plain
`verify` warns, a read of data under a KMS key through it is refused, and `sync`,
`upload --incremental` and a `ghostship` cycle refuse to build on it.

Since v0.54.0 ([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)),
data under a KMS key is judged the same way when the version's manifest
records no key, unless the manifest is stored under that key. Data under
another key that S3 dates after the manifest gets `… is stored with SSE-KMS
under arn:aws:kms:…, and S3 dates it after its manifest …, which records no
key and isn't stored under that one`. A manifest that records a key is judged
by it instead: data under another key is a change of key (below). Anyone who may write to the bucket can store an object under a
key they may use, so it shows nothing of the key the version's data was
stored under. If you copied the dataset or stored its objects again under
another key, store them all, its manifests too, under that key
(`--sse aws:kms --sse-kms-key-id KEY`), so the manifests show the key. Find
out which it is:

- **A copy or a re-store outside KMS.** A copy to a bucket whose default
  encryption is SSE-S3 (`aws s3 sync`, S3 Batch Operations, DataSync), or the
  objects stored again in place without `--sse aws:kms`. Store each object it
  names under the dataset's key again, for example
  `aws s3 cp s3://BUCKET/KEY s3://BUCKET/KEY --sse aws:kms --sse-kms-key-id KEY_ARN`,
  and, when the version's manifest records no key, its manifests too (each
  `manifest*.json.gz` under its `uploads/ID/`), or pass
  `--trust-plaintext-manifest`. When an encrypted version builds on
  it, that flag isn't enough, and no other gets past it either (below).
- **Someone stored junk over it,** to erase the evidence of the version's key
  and plant a version over it that leaves files out. `verify --deep` of the
  version stored over checks each chunk against the SHA-256 its manifest
  records. Treat it as an incident, as above. On a versioned bucket, restore the
  objects' earlier versions.

A writer can also store a full version that doesn't build on the chain:
`sync --force`, or an `upload` without `--incremental`.

**Under an encrypted version.** A version sealed over plaintext ones is judged
by the key of each data under a KMS key below it, down to an encrypted version
([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). Data stored over
there shows no key, and no flag can name a key that isn't shown. So since
v0.54.0 ([#2541](https://github.com/scttfrdmn/cargoship/issues/2541)) the
encrypted version is left unchecked whatever is trusted:

```
upload 20261214-…'s encrypted manifest s3://my-bucket/archives/uploads/20261214-…/manifest.encrypted.json.gz couldn't be checked against how the data of upload 20261203-…, a plaintext version below it, is stored: its data was copied or re-stored outside KMS, or stored over, since its manifest was written: … No key trusted names a key that isn't shown, so no trust flag gets past this, …
```

A read refuses it, `verify` says it couldn't check the manifest, and `sync`,
`upload --incremental` and a `ghostship` cycle sealing under that key refuse to
build on it. A `HEAD` of that data that fails gets the same, with the failure
in place of the date. Run the command again, as one that S3 or the network may
not fail again clears. If it fails again, or the data was stored over, store
the data again under the KMS key its manifest records, which the refusal
names, as above, or write a full version
(`sync --force --kms-key-id KEY_ARN --encrypt-manifest`). Each read and write
after a full version needs no flag. A restore that selects an older version
still reads through the one stored over. The walk goes on below the data
stored over, so a key below it that isn't the encrypted version's is refused
too, and needs both keys trusted, as any change of key does.

A version whose data was found outside KMS while its plaintext manifest records
a KMS key, and is stored outside KMS since v0.44.0, gets the refusal
`… records its data stored with SSE-KMS under …, but is stored …: it is not
trusted` instead (#2397). It has the same two causes, a copy that didn't keep
the key or a manifest stored again after junk, and the same ways past. When an
encrypted version builds on it, nothing shows that version's key either: with
`--trust-plaintext-manifest` it is refused for its key, and takes
`--trust-manifest-key` too.

Since v0.54.0 ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)),
when that data was stored outside KMS since v0.52.0, no flag gets past it below
an encrypted version: the encrypted version is left unchecked whatever is
trusted, and `sync`, `upload --incremental` and a `ghostship` cycle refuse to
build on it:

```
upload 20261214-…'s encrypted manifest s3://my-bucket/archives/uploads/20261214-…/manifest.encrypted.json.gz couldn't be checked against how the data of upload 20261203-…, a plaintext version below it, is stored: its data is stored outside KMS while its manifest records a KMS key for it: upload 20261203-…'s data object s3://my-bucket/archives/uploads/20261203-…/… is stored with SSE-S3 (AES256), not under a KMS key, on 2026-12-15T…, while its manifest records its data under arn:aws:kms:…:key/…. No CargoShip writer since v0.52.0 stores a version's own data outside KMS while its manifest records a key … Trusting a key, the account's aws/s3 key or any other, doesn't vouch for data outside KMS. … If you stored that data outside KMS, or a release before v0.52.0 did, run since v0.52.0 shipped (2026-12-12), by a create upload --resume without the upload's --kms-key-id (#1624) or, before v0.51.0, a resume that added --kms-key-id (#1527), store it again under arn:aws:kms:…:key/…, the KMS key its manifest records (aws s3 cp with --sse aws:kms --sse-kms-key-id arn:aws:kms:…:key/…, onto itself), or write a full version, which builds on none …
```

No CargoShip writer since v0.52.0 stores that, and data outside KMS shows
nothing of the key it was stored under, so a trusted key, the account's
`aws/s3` key or any other, can't vouch for it. Someone may have stored the
version's data and its manifest again with SSE-S3, which takes no KMS key, to
plant a version over it under their own key. Store the data again under the
key its manifest records
(`aws s3 cp s3://BUCKET/KEY s3://BUCKET/KEY --sse aws:kms --sse-kms-key-id KEY_ARN`),
or write a full version (`sync --force --kms-key-id KEY_ARN --encrypt-manifest`).
If nobody you know stored it outside KMS, treat it as an incident, as above.
The manifest may record an alias, which needs no `kms:DescribeKey` here: what
it records shows a KMS key, whichever key the alias names.

The cut-off is the release of v0.52.0 (2026-12-12), not when you upgraded. Two
older releases stored part of an upload outside KMS in just this way:
- a `create upload --resume` of v0.51.x, run without the upload's
  `--kms-key-id`, stored the rest of its chunks with SSE-S3 while the final
  manifest records the key
  ([#1624](https://github.com/scttfrdmn/cargoship/issues/1624));
- a resume of a release before v0.51.0, adding `--kms-key-id` to an upload
  started without it, stored the first part of the upload outside KMS
  ([#1527](https://github.com/scttfrdmn/cargoship/issues/1527)).

Data they stored before the cut-off is judged as before. Data one of them stored
after it leaves a version sealed over it unchecked too. The ways out are the
same: store that data again under the key its manifest records, or write a full
version.

This judges a version's own data. A version `dataset prune` compacted that names
none of its own, as after a deletion-only sync, is judged by the objects it names
of its pruned ancestors, and those are outside KMS genuinely when the dataset
moved from no key to one: its first versions were written without
`--kms-key-id`, and the compacted version records the newest version's key.
Such an object shows no key, as data outside KMS under a manifest that records
none doesn't, and the dataset reads as before
([#2598](https://github.com/scttfrdmn/cargoship/pull/2598)). One under another
KMS key is a change of key still, as above.

#### Objects missing below an encrypted version

A version sealed over plaintext ones is judged by the key of each data under a
KMS key below it, down to an encrypted version
([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). A version there
none of whose objects the check looks for is there, or whose `HEAD`s S3
refuses (S3 answers 403 for a missing object to a caller without
`s3:ListBucket`, and for any object to one without `s3:GetObject` on it),
shows no key, and anyone who may delete objects in the bucket can make a
version so. So since v0.54.0
([#2569](https://github.com/scttfrdmn/cargoship/issues/2569)) the encrypted
version is left unchecked for a read whatever is trusted:

```
upload 20261214-…'s encrypted manifest s3://my-bucket/archives/uploads/20261214-…/manifest.encrypted.json.gz couldn't be checked against how the data of upload 20261203-…, a plaintext version below it, is stored: that data wasn't seen (none of its data objects looked for is there, the first s3://my-bucket/archives/uploads/20261203-…/…: …). … no trust flag gets past this, … If you deleted or lost them, store upload 20261203-…'s missing data objects again, under arn:aws:kms:…:key/…, the KMS key its manifest records, or write a full version, which builds on none (sync --force, or an upload without --incremental). Otherwise someone deleted them: treat the dataset as tampered with
```

A read refuses it, even of the encrypted version's own files, and `verify` says
it couldn't check the manifest and names each object missing. `sync`,
`upload --incremental` and a `ghostship` cycle sealing under that key refuse to
build on it when they find those objects missing. A writer that S3 refuses the
`HEAD`s (403) can't tell whether they are there, and S3 refuses a write-only
fleet writer, which may read no data, each one: such a writer builds on the
version, judged by the key its manifest records, and notes that it couldn't
check the data (a `ghostship` cycle's heartbeat carries the note). Don't give a
write-only writer `s3:GetObject` for this. A read that may read the data
checks it. Find out why the objects are gone:

- **They were lost or deleted by you.** Store each one again, as it was stored,
  under the KMS key its version's manifest records (the refusal names it), from
  a copy you keep (on a versioned bucket, its
  earlier version). When the manifest records no key, store them under the
  dataset's key, and the version's manifests too unless they are stored under
  it already: data stored again under a KMS key after a manifest that records
  none is judged stored over unless that manifest is stored under the key
  ([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). Or write a full version
  (`sync --force --kms-key-id KEY_ARN --encrypt-manifest`), after which each
  read of the new version, and each write over it, needs no flag. The
  version over the missing objects is still refused: a restore that selects
  it, and every other read of it, fails as before.
- **Nobody you know deleted them.** Treat it as an incident: deleting a
  version's objects is how a version planted under another key over the
  dataset's own got its own files read (#2569). Check who may delete objects
  in the bucket, and its CloudTrail data events.
- **A read's 403 for objects that are there.** The reader lacks
  `s3:GetObject` on them, or a bucket policy denies it. Give the reader
  `s3:GetObject` on them, and `kms:Decrypt` on their key to read them, and run
  the command again. When S3 refused the `HEAD`s, the refusal and its hint say
  so. This is for a reader: a writer isn't refused for a 403 (above).

#### Data under another key than its manifest records

```
restore refused: upload 20261214-…'s encrypted manifest s3://my-bucket/archives/uploads/20261214-…/manifest.encrypted.json.gz is sealed under KMS key arn:aws:kms:…:key/NEW, but the data of upload 20261203-…, the version it builds on, is stored with SSE-KMS under arn:aws:kms:…:key/NEW (object …), while its manifest records its data under arn:aws:kms:…:key/OLD. … a change of key is trusted only when both keys are. If arn:aws:kms:…:key/OLD and arn:aws:kms:…:key/NEW are both keys of this dataset (a move from …/OLD to …/NEW, as storing upload 20261203-…'s data again under …/NEW, and not its manifest, makes: if nobody you know did, someone else stored it), pass --trust-manifest-key arn:aws:kms:…:key/OLD --trust-manifest-key arn:aws:kms:…:key/NEW. …
```

Since v0.54.0 a version below an encrypted one is judged by the key its
manifest records as well as by the key its data is stored under
([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)). When they
disagree, its data was stored again under another key, and its manifest
wasn't written again. `sync`, `upload --incremental` and a `ghostship` cycle
refuse it too, naming the recorded key, unless that key is trusted.

A manifest that records an alias (`--kms-key-id alias/my-key`) is judged by the
key the alias names now, which the read or writer resolves with
`kms:DescribeKey`. The refusal then reads `… under alias/my-key, which names
arn:aws:kms:…:key/… now`, and its way out says so. An alias re-pointed since
that data was stored names the new key, so a re-point is a change of key here
too: trust both keys, or write a full version. A role that may not call
`kms:DescribeKey` on the alias (denied, the alias not found, or no KMS client)
notes `… records its data under alias/my-key, an alias this reader couldn't
resolve to the key it names (kms:DescribeKey: …)` and judges the version as
before, which leaves the change of key unchecked for it. Below a version
sealed over plaintext ones, that version's data that S3 dates after its
manifest, which isn't stored under that data's key, shows no key: the sealed
version is refused for its key, `… an alias this reader couldn't resolve
(kms:DescribeKey: …) … give this reader kms:DescribeKey on the alias to judge
the version by that key`, until `--trust-manifest-key` names it, if it is
this dataset's key, even when a version further below has its data under it
([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). Give it
`kms:DescribeKey` on the alias. A failure KMS or the network may not repeat (a
throttle, a 5xx, a timeout) leaves the encrypted version unchecked instead,
`… and kms:DescribeKey of it failed: … That is a failure KMS or the network
may not repeat`: run the command again. Any other failure (an expired token, a
TLS or certificate failure, an invalid ARN, an answer that names no key) leaves
it unchecked too, `… Running the command again fails the same way until what
that failure names is fixed`: fix the credentials, the KMS endpoint or region,
or the alias, and run the command again. If no one can resolve the alias,
write a full version (`sync --force`). A cancelled request leaves it unchecked
too, `… The request was cancelled`. A writer given the alias itself
(`--kms-key-id alias/my-key`, or a fleet config's `kms_key_id`) takes a
version that records it as its own, and makes no `kms:DescribeKey` for it.

- **You stored the data again under the new key** (an in-place
  `aws s3 cp --sse aws:kms --sse-kms-key-id NEW`, or S3 Batch Operations): both
  keys are this dataset's. Pass `--trust-manifest-key` with each, or write a
  full version under the new key
  (`sync --force --kms-key-id NEW --encrypt-manifest`), after which a read of
  the new version needs no flag. If you stored only the data again, the
  version's manifests are still under the old key, which its own check
  refuses: store them again under NEW too, or pass `--trust-plaintext-manifest`
  as well.
- **Nobody you know did.** Treat it as an incident: storing a version's data
  again under another key, over the dataset's own, is how a version planted
  under that key got its own files read. Don't trust the key. Check who may
  store objects in the bucket, and its CloudTrail data events. Someone who
  also edited the manifest's record leaves nothing to find here
  ([security](/project/security)). Versioning, with S3 Object Lock so no one
  can delete the versions it keeps, preserves each overwrite for an audit to
  find and to recover from. Only no `s3:PutObject` on the dataset's prefix for
  roles you don't trust prevents it.

#### An encrypted manifest sealed under another key

```
restore refused: upload 20261214-…'s encrypted manifest s3://my-bucket/archives/uploads/20261214-…/manifest.encrypted.json.gz is sealed under KMS key arn:aws:kms:…:key/NEW, but upload 20261203-…, the version it builds on, is sealed under arn:aws:kms:…:key/OLD. … it is not trusted; a change of key is trusted only when both keys are. If arn:aws:kms:…:key/OLD and arn:aws:kms:…:key/NEW are both keys of this dataset (a move from …/OLD to …/NEW, as a sync with --kms-key-id …/NEW after one with …/OLD makes), pass --trust-manifest-key arn:aws:kms:…:key/OLD --trust-manifest-key arn:aws:kms:…:key/NEW. If either isn't a key you know, someone else sealed or stored that version, and the dataset was tampered with
```

Since v0.54.0 a reader judges the KMS key an encrypted manifest is sealed under
against the dataset's key
([#2300](https://github.com/scttfrdmn/cargoship/issues/2300)): the key of the
version it builds on, and the key its data is stored under. Anyone who may write
to the bucket and use some KMS key you may decrypt with can seal a manifest that
opens. A genuine key rotation looks the same: a `sync --kms-key-id NEW
--encrypt-manifest` over versions sealed under the old key, or a sync whose alias
now points at a new key. Either key can be the one someone else used: a version
planted under their key, or an older version stored in place under their key
below yours ([#2415](https://github.com/scttfrdmn/cargoship/issues/2415)). The
refusal can also name a plaintext version above the one refused: `upload V1's
encrypted manifest … is sealed under KMS key OLD, but upload V2, which builds on
it, has a plaintext manifest stored with SSE-KMS under NEW`. A release before
v0.52.0 stored such a version for an `upload --incremental --kms-key-id NEW`
without `--encrypt-manifest` after a move from OLD, and before v0.54.0's release
a read only warned about it. It is a change of key like any other. If the
refusal adds that the plaintext version `records no KMS key for its data: it was
stored without --kms-key-id, under the bucket's default key`, a release before
v0.52.0 stored it for an `upload --incremental` without `--kms-key-id`, under the
bucket's default encryption. If that is the dataset's history, trust both keys
for the read. When the second key is the account's `aws/s3` key, trusting it
accepts any plaintext version stored under it over the encrypted one, which
anyone who may write to the bucket can store: trust it only for that read,
knowing that. A full version (`sync --force --kms-key-id KEY --encrypt-manifest`,
with the encrypted version's key) builds on neither, and stays encrypted, so the
versions after it need neither key. If the refusal says the plaintext version
`has a plaintext manifest written before v0.44.0 that records its data under
NEW`, a release before v0.44.0 stored it for an `upload --incremental
--kms-key-id NEW` without `--encrypt-manifest`, and its manifest under the
bucket's default encryption. It is judged by the key it records, so trust OLD
and NEW, not the bucket's default key. If it says the plaintext version `records
its data under alias/…, an alias, which names no one key`, it was written the
same way with `--kms-key-id alias/…`, and the alias is no key to compare. This is
no change of key: the one key to judge is the key the encrypted version is sealed
under, which the refusal names. Ask whether it is a key the alias named while the
dataset was written; the alias may have been re-pointed between the two versions.

1. **S3's dates, with no CloudTrail.** `aws s3api head-object --bucket BUCKET
   --key KEY --region REGION`, on one of the plaintext version's own data objects
   (the refusal names one, or the folder they are in), shows as `SSEKMSKeyId` the
   key the object is stored under. That is the key the alias named then only if
   the plaintext version's upload stored the object, and its `LastModified`, which
   can't be set back, says whether it did: it must be no later than the date the
   refusal gives, when the plaintext version's manifest was stored. Anyone who may
   write to the bucket can store an object again under another key, dated then.
   So a later `LastModified` shows nothing, and an object stored again under the
   very key the refusal names is a sign of tampering, not evidence for that key,
   unless you copied it in place yourself, as the #946 and #1000 steps
   [below](#data-uploaded-before-v0-43-0-or-v0-44-0-isn-t-stored-as-you-asked) do.
   If the object shows no `SSEKMSKeyId`, or the bucket's default key (`aws s3api
   get-bucket-encryption --bucket BUCKET --region REGION` shows today's), or a key
   that was the bucket's default then, a release before v0.43.0 may have stored
   it under that in place of the alias's key, and it shows nothing of the alias:
   use the alias's history. The encrypted version's own
   data objects, under its upload's folder, show the same of when it was written,
   and the same date bounds them, as that version is older: one dated later was
   stored since.
2. **The alias's history.** `aws kms describe-key --key-id alias/… --region
   REGION` shows the key the alias names now. An alias is per region, so give the
   bucket's region. CloudTrail shows each change since: an `UpdateAlias`, or a
   `DeleteAlias` then a `CreateAlias`. Its Event history keeps 90 days; anything
   older needs a trail or CloudTrail Lake.

If it is such a key, pass `--trust-manifest-key` with its ARN, or write a full
version under it (`sync --force --kms-key-id KEY --encrypt-manifest`). Reads of
that version, and of the versions after it, needn't trust the key, but a restore
that selects the plaintext version, or a version that builds on it, still reads
both, and needs it. If it is no key the alias named while the dataset was
written, someone else stored the encrypted version again: treat it as an
incident, as above. Otherwise, find out which it is, for each key the refusal
names:

1. **Did you change the key?** Compare the new key with your own record: your sync
   commands, config, or the alias's history (CloudTrail `UpdateAlias`, or
   `DeleteAlias` then `CreateAlias`). AWS KMS
   automatic rotation keeps the key's ARN, so it never causes this refusal.
2. **Who wrote it?** CloudTrail data events record each `PutObject` on the manifest
   key, and KMS events record the `GenerateDataKey` on the new key. A write by your
   own sync role points to a rotation, and one by another identity doesn't.

If both keys are the dataset's, pass `--trust-manifest-key OLD_KEY_ARN
--trust-manifest-key NEW_KEY_ARN` to each read (`restore`, `restore jobs download`,
`download`, `browse`, `shell`, `verify`, the `dvc` commands, and `list`, `info`,
`dataset list`, `dataset versions` and `dataset diff`, which only warn). A change
of key is trusted only with both keys: trusting one of them, even your own,
accepts nothing. A key that only data or a plaintext manifest is stored under,
not an envelope, can be the account's AWS managed key, `aws/s3`, whose ARN looks
like any other's. Check that it isn't before you trust it (`aws kms describe-key
--key-id alias/aws/s3` shows that key's ARN), since S3 lets anyone who may write
to the bucket store objects under it. The flag takes a key ARN or
key ID, not an alias, and can be repeated or given a comma list. To stop needing it, write a full
version under the new key: `sync --force --kms-key-id NEW --encrypt-manifest`. If
either key isn't the dataset's, treat it as an incident, as above, and give readers
`kms:Decrypt` on the dataset's keys only.

If the refusal says a version's manifest `was stored on DATE, after its data`,
and names `dataset prune`'s compaction, that data was stored before v0.44.0,
which a release before v0.43.0 may have stored under the bucket's default key
([#946](https://github.com/scttfrdmn/cargoship/issues/946)). Data that old gets
only a warning when its version's manifest is as old, but a compaction stores the
manifest again, dated when it ran
([#2396](https://github.com/scttfrdmn/cargoship/issues/2396)). Compaction
explains only the data's age, not the key the encrypted manifest is sealed
under. If you compacted that version and that key is the dataset's, trust both
keys as above, or store its data again under the dataset's key, as the #946
steps
[below](#data-uploaded-before-v0-43-0-or-v0-44-0-isn-t-stored-as-you-asked) do.
Otherwise treat it as an incident.

If the refusal names two data objects of one plaintext version, one under each
key (`…, and its data object … under KMS key …`), that version's data is stored
under both ([#2586](https://github.com/scttfrdmn/cargoship/issues/2586)). The
read compares the first three objects the version's manifest names. These leave
a version so:
- A re-store of its objects in place under a new key that isn't finished, which
  the refusal may say (`sampled data is under two keys`). Finish it, with every
  object of the upload under the new key, its manifest too. When its manifest
  records the old key (`--kms-key-id OLD`), that isn't enough: the data then
  disagrees with what the manifest records, a change of key
  ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)), and it reads
  with both keys trusted, as above, or after a full version.
- A version `dataset prune` compacted that names its pruned ancestors' objects
  from both sides of a key rotation. (Across a move from no key to a key, its
  pruned objects outside KMS show no key, and it reads as before.)
- An upload a resume before v0.52.0 continued under another key.
- An upload whose `--kms-key-id` alias was re-pointed to another key while it
  ran.

For the last three, trust every key the refusal names, as above, if each is the
dataset's, or write a full version (`sync --force --kms-key-id KEY
--encrypt-manifest`). Otherwise someone stored an object under their key over one
of the version's, with its manifest again, and the dataset was tampered with:
treat it as an incident.

If the refusal says the manifest names data stored with SSE-S3, or with no
server-side encryption, not under a KMS key, no CargoShip writer since v0.51.0
stored that data. Find out which of these it is:

- **A resume before v0.51.0 that added `--kms-key-id` and `--encrypt-manifest`**
  to an upload started without them left what it uploaded first outside KMS
  ([#1527](https://github.com/scttfrdmn/cargoship/issues/1527)). So did a release
  before v0.43.0, for a direct upload, when it ran after v0.44.0 shipped
  ([#946](https://github.com/scttfrdmn/cargoship/issues/946)); one that ran before
  gets a warning instead.
- **A copy that didn't name the key.** S3 stores a copy under the destination's
  default encryption unless the copy names one.
- **Someone else stored them there.**

In the first two cases, store the objects again under the dataset's key, for
example `aws s3 cp s3://BUCKET/KEY s3://BUCKET/KEY --sse aws:kms --sse-kms-key-id KEY_ARN`
for each object the refusals name, or pass `--trust-manifest-key KEY_ARN` with the
dataset's own key to each read. Otherwise treat it as an incident.

If it says KMS didn't report which key unwrapped the manifest's data key, the read
went through a KMS endpoint that doesn't report it. AWS KMS always does, so read
it through AWS KMS.

`sync`, `upload --incremental`, a resume of an incremental upload and a
`ghostship` cycle build only on encrypted versions sealed under the writer's own
`--kms-key-id` or a key `--trust-manifest-key` names. An alias is resolved to the
key it points at now. They refuse any other chain (exit `1`, or the cycle's
`last_error`) ([#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). One
whose alias can't be resolved refuses every encrypted version, and says why the
alias failed first: give the key's ARN. The
refusal names the key, the key it was judged against, and the version above:

- **`… is sealed under KMS key OLD, and this writer would seal the version it writes
  over it under NEW`**, or **`…, and upload V, which builds on it, is sealed under
  NEW`.** After a move to NEW, as a sync with a new `--kms-key-id` or an alias
  re-pointed, OLD is the dataset's old key. Pass `--trust-manifest-key OLD` on each
  run while a version sealed under it is in the chain, or write a full version under
  NEW, after which no run needs it. For a fleet agent, list OLD in the signed
  config's `trust_manifest_keys` beside the new `kms_key_id`
  ([#2416](https://github.com/scttfrdmn/cargoship/issues/2416); see [moving a fleet
  to a new KMS key](/enterprise/ghost-ship#moving-a-fleet-to-a-new-kms-key)).
  Trusting NEW gets nothing past it. If you don't
  know OLD, someone else sealed that version: treat it as an incident, as above.
  Data stored under OLD shows nothing, as anyone who may seal under a key may
  store data under it too.
- **`the data of upload V, OBJECT, a plaintext version, is stored under KMS key
  OLD, and …`.** A version sealed over a plaintext one is judged, as a read judges
  it, by the key of each data under a KMS key at or below the plaintext version,
  down to the first encrypted version
  ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). After `sync
  --kms-key-id NEW --encrypt-manifest` over a plaintext dataset under OLD, pass
  `--trust-manifest-key OLD` on each run while the plaintext versions are in the
  chain, or write a full version under NEW. The same goes after `sync
  --kms-key-id NEW` and then `sync --kms-key-id NEW --encrypt-manifest`: the
  plaintext version under NEW doesn't vouch for the versions under OLD below it,
  nor does one that only deleted files
  ([#2501](https://github.com/scttfrdmn/cargoship/issues/2501)).
  After two moves, the refusal names each older key. A fleet
  agent lists OLD in the signed config's `trust_manifest_keys`. Reads of the
  result need both keys, `--trust-manifest-key OLD --trust-manifest-key NEW`, as
  for any change of key.
  If OLD is the account's `aws/s3` key, don't trust it on each run: write the full
  version instead (`sync --force`, or an `upload` without `--incremental`). If you
  don't know OLD, someone else stored that version, maybe under the account's
  `aws/s3` key, which anyone who may write to the bucket can use: treat it as an
  incident, as above.
- **`the data of upload V, OBJECT, a plaintext version, is stored with SSE-KMS
  under a key S3 doesn't name, …`.** S3 reported no key ID for that data, as an
  S3-compatible store may for the AWS managed key. A read refuses such data
  too, and no `--trust-manifest-key` names it. If you know the data, store it
  again under the writer's key (`aws s3 cp s3://BUCKET/KEY s3://BUCKET/KEY --sse
  aws:kms --sse-kms-key-id KEY_ARN`), and its version's manifests too when that
  version records no key, or write a full version. Otherwise treat it
  as an incident, as above.
- **`… was read from its encrypted manifest …, but what it holds records no
  manifest encryption`.** CargoShip never seals such a manifest, and no flag gets
  past it. Treat it as an incident, as above.

Either way, `sync --force` (or an `upload` without `--incremental`) stores a full
version that doesn't build on it. `cargoship resume` takes `--trust-manifest-key`
since v0.55.0, and its refusal names it
([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)).
`create upload --resume` takes none: its refusal names the
`cargoship upload --resume --incremental` that does.

### A chunk fails verification / looks damaged

```bash
cargoship verify s3://my-bucket/archives/uploads/<upload-id> --deep
```

Plain `verify` checks only the manifest. `--deep` downloads the stored objects,
re-hashes them, and exits `1` on any mismatch. A completed upload can't be
repaired in place, except for the files an old balance moved (next scenario).
If it is damaged:

1. Upload the source again. That creates a new upload ID.
2. Run `verify --deep` on the new upload.
3. Delete the damaged one with `cargoship delete s3://my-bucket/archives/uploads/<old-id> --dry-run`,
   then without `--dry-run`.

### When `verify --deep` reports MISBALANCED

```
❌ Balanced files FAIL
```

with files listed as `MISBALANCED` or `UNRESOLVED` under
`🔎 Files a balance before v0.52.0 moved`. A `balance --execute` of v0.31.0 to
v0.51.1, run after `dataset prune` compacted the version, stored another
version's bytes under those files' names
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)).

1. **Change nothing yet.** Don't prune, delete or balance the version: each can
   remove the chunks the repair points back at. Since v0.54.0, `dataset prune`,
   `delete` and `balance --execute` refuse such a version, their dry runs too
   (`refusing to prune: version … holds N file(s) …`, exit `1`), until it is
   repaired or `--accept-unresolved` marks it checked
   ([#2450](https://github.com/scttfrdmn/cargoship/issues/2450) for balance). They refuse a version
   with an ORDER UNKNOWN file too, until their own `--accept-unresolved`
   ([#2432](https://github.com/scttfrdmn/cargoship/issues/2432)). Of a copy,
   which `balance --repair` refuses, `delete` only warns, and `dataset prune`
   refuses until its `--accept-unresolved`: repair the original and copy it
   again instead, where you can. A release
   before v0.54.0 doesn't, so stop any scheduled prune, delete or balance that
   one runs.
   If a refusal names an archived chunk, restore it first: it may be the only
   copy of the file's own bytes.
2. **See the repair:** `cargoship balance s3://BUCKET/PREFIX/uploads/UPLOAD_ID --repair`,
   the command the output names, is a dry run. It shows each MISBALANCED file it
   would point back at its original chunk, which still holds its own bytes, and
   each it can't repair.
3. **Store it:** the same command with `--execute`, then `verify --deep` again.
4. **A file it can't repair:** if the source still holds it, `sync --force`
   stores a full version with its own bytes. On a versioned bucket, the
   manifest's noncurrent version from before the balance names the original
   chunks, as a last resort.

See [Files an old balance moved](/guides/verifying#files-an-old-balance-moved) and
[Repairing what an older balance moved](/guides/inspecting#repairing-what-an-older-balance-moved-repair-since-v0-52-0).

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

Two refusals come before anything is fetched for the files they name, both
changed in v0.53.0:

- **`refusing to restore: N output path collision(s), so a file would be silently lost …`.**
  Two files of the restore are one name on the destination's filesystem, as
  that filesystem compares names: Unicode case folding on a case-insensitive
  APFS volume, which takes `ſ.txt` and `s.txt` as one name, or NTFS's upcase
  table ([#2192](https://github.com/scttfrdmn/cargoship/issues/2192)).
  Nothing was written. Restore to a case-sensitive filesystem, or each such
  file into its own directory with `--file`. Before v0.53.0 names were compared
  lower-cased, so a pair such as `ſ.txt` and `s.txt` was restored into one
  file, and the restore exited `0`.
- **`PATH: refusing to restore under DIR: path component is not a directory`**
  (or `… is a symlink`). Something at the destination is in the way of the
  file's path. That file fails, and the others are restored, exit `1`. A
  Glacier or Deep Archive restore requests no retrieval of a chunk only such
  files need ([#2193](https://github.com/scttfrdmn/cargoship/issues/2193)).
  Move what is in the way aside, then restore those files again with `--file`,
  or the whole restore with `--skip-existing`.

For Glacier and Deep Archive, a restore whose objects haven't thawed requests the
retrieval and exits `75` ([exit codes](/reference/exit-codes#pending-restores-75)).
Finish it with `cargoship restore jobs list|check|download`, or retry with
`--wait`. Since v0.52.0 a job keeps the restore's `--overwrite` or
`--skip-existing`, for its own directory: a download with `--output` naming
another applies only its own flags. A job refused because files exist stays retryable with
either flag, and a job saved before v0.43.0 with a relative directory needs
`restore jobs download --output DIR`. See [Restoring files](/guides/restoring).

### Files a balance moved restore as `0644`

`balance --execute` before v0.52.0 wrote each file it moved into its new chunk
with mode `0644`
([#1954](https://github.com/scttfrdmn/cargoship/issues/1954)), and restore
applies the mode a chunk records. So a version balanced then restores those
files as `0644`: a `0600` key comes back readable by every user, and a script
loses its execute bits. Since v0.52.0 a file balance moves keeps the mode, owner
and group its source chunk recorded. That doesn't change a chunk an earlier
balance wrote, so a file it moved keeps `0644`, through later balances too.

1. **Find the affected files.** They are the files whose entry names a chunk
   balance wrote, `shard-<n>/chunk-rebalance-<m>.tar.zst` (`.tar` when
   uncompressed):

   ```bash
   cargoship list s3://my-bucket/archives/uploads/<upload-id> --json |
     jq -r '.files[] | select(.s3_key | test("chunk-rebalance-[0-9]+\\.tar")) | .path'
   ```

   The list also has files a balance since v0.52.0 moved from a chunk the
   upload wrote, whose mode is right. Compare each with its source if you can.
2. **Set the modes again.** After the restore, `chmod` each listed file to the
   mode it had: from the source, or from a copy you trust.
3. **On a bucket with S3 Versioning or Object Lock, the original modes are
   still stored.** Balance deletes a source chunk it vacated without a version
   ID, so S3 keeps that chunk, tar headers included, as a noncurrent version. A
   source chunk it didn't vacate is still current. List the upload's chunks
   with their history, then list the members of each noncurrent `chunk-<m>`
   version with their modes:

   ```bash
   aws s3api list-object-versions --bucket my-bucket --prefix archives/uploads/<upload-id>/shard-
   aws s3api get-object --bucket my-bucket --key archives/uploads/<upload-id>/shard-<n>/chunk-<m>.tar.zst \
     --version-id <version-id> chunk.tar.zst
   zstd -dc chunk.tar.zst | tar -tvf -
   ```

   A version `dataset prune` compacted names the chunks of the versions it
   merged, under their own `uploads/<id>/`, so list those uploads' chunks too.

### Delete or prune refused: a manifest can't be read

```
refusing to delete 20260721-a1b2c3d4e5f60718: 1 upload manifest(s) under this prefix could not be read, so a version that depends on it can't be ruled out (…)
```

`delete` and `dataset prune` must read every manifest under the prefix to know
which uploads depend on the one being removed
([#919](https://github.com/scttfrdmn/cargoship/issues/919)). Fix the access
(usually `kms:Decrypt` or `s3:GetObject`) and retry. `delete --allow-unreadable`
deletes anyway, and any upload that depended on it becomes unrestorable. Prune has
no override. Since v0.52.0 prune also reads interrupted uploads' partial manifests
([#1714](https://github.com/scttfrdmn/cargoship/issues/1714)). If one of those can't
be read and the upload is abandoned, run the `cargoship delete … --allow-unreadable`
the refusal names: it deletes every object under that upload's `uploads/<id>/`. Then
prune again. See [Destructive operations](/reference/commands/destructive).

### `dataset prune` exits 1 and leaves a `.pre-compact.bak`

When another command, such as a `balance`, rewrites a version while
`dataset prune` compacts the chain, or prune can't check its compaction
afterwards, prune deletes nothing and exits `1`. It may leave the compacted
manifest and its backup, `uploads/<id>/manifest.json.gz.pre-compact.bak`,
beside it. Since v0.52.0 the error says which case it is.

1. **Keep the `.pre-compact.bak`.** It may be the only manifest of the version
   as it was before the compaction.
2. **Do what the error says.** Most often that is to run the prune again. When
   it names the backup to store as the version's manifest again, first check
   that the manifest there is still the compaction, with the
   `aws s3api head-object` command and the ETag (or SHA-256) the error gives:
   a `balance` of the version may have stored its own manifest there since,
   and the backup would replace it. When the error says a balance's manifest
   stands, don't store the backup over it. Once the version is settled, the
   error says what to do with the backup, by one rule: keep it, marked
   checked, while the version's manifest is a compaction (it records no
   `previous_manifest_id`), and delete it once the manifest builds on the
   version before it, as it then marks nothing and stops every later prune
   from compacting the version (since v0.55.0,
   [#2659](https://github.com/scttfrdmn/cargoship/issues/2659)).
3. **Run `verify --deep` on the version.** If it fails, don't prune the dataset
   or delete the version until it is repaired
   ([When `verify --deep` reports MISBALANCED](#when-verify-deep-reports-misbalanced)).

See [Datasets and versions](/guides/inspecting#datasets-and-versions) for how
`dataset prune` checks a compaction.

### Delete or prune: a delete isn't confirmed

```
Error: 3 object(s) failed to delete: p/uploads/20260721-a1b2c3d4e5f60718/manifest.json.gz: the answer to its DeleteObjects doesn't list it as deleted, and it is still stored, so its delete isn't confirmed; …
```

Since v0.52.0 `delete` and `dataset prune` count an object as deleted only
when the answer to their `DeleteObjects` lists it as deleted, or a `HEAD`
finds it gone ([#2015](https://github.com/scttfrdmn/cargoship/issues/2015)).
S3 lists each key it deleted, and each it couldn't, with its error. A key the
answer lists neither way is checked with a `HEAD`. An answer's key isn't
always the key sent: XML reads a carriage return as a line feed, so a file
named `Icon\r`, as macOS makes them, comes back as another key, and an answer
holding a character XML can't carry can't be read at all; each key of such an
answer is checked with a `HEAD` too. That applies only to a `2xx` answer. An
error answer, such as a throttled `503`, stops the run whether it can be read
or not, as a request that fails does. So does a `2xx` answer cut short before
its root element; one cut short inside it is checked key by key with a `HEAD`.
A key S3 no longer stores is deleted. One
still stored, or whose `HEAD` fails, as from a store or proxy that answers
`200` with an empty body and deletes nothing, is reported as one that failed
to delete, with the code `NotConfirmed`. It isn't counted, the budget store
doesn't close its storage, and the command exits `1`; `delete` keeps the
manifest, so running it again retries the rest. Each key is counted once in
`N object(s)`, though a refusal whose key XML misread is listed beside it,
as it came. Such a refusal names no key sent, so when every key sent is
deleted, it alone isn't a failure. Check how the endpoint
answers `DeleteObjects`. Before v0.52.0 both asked for errors only (Quiet
mode), so such an answer read as every key deleted, and `prune` said it had
deleted objects that were still stored.

Each `HEAD` is a request, billed as a `GET` is; there is one only for a key
the answer doesn't confirm.

### Delete or prune: a version stored while it ran may not restore

```
Error: the delete of upload 20260721-a1b2c3d4e5f60718 deleted 12 object(s), but 1 version(s) or interrupted upload(s) under s3://BUCKET/PREFIX, stored or stored again since its checks before the deletes, need what it removed, counting each object it sent a delete of, whether or not S3 confirmed it:
  - 20260721-0f1e2d3c4b5a6978 (s3://BUCKET/PREFIX/uploads/20260721-0f1e2d3c4b5a6978) builds on upload 20260721-a1b2c3d4e5f60718, whose manifest this delete removed
…
```

`delete` and `dataset prune` check the versions under the prefix again just
before they delete, but nothing keeps a version from being stored after that
check: S3 has no lock across objects. A cron `sync` that builds on the newest
version checks that version once, just before it stores its own manifest. So
when a `delete` of that version runs at the same time, each can pass its check,
and both go ahead. A prune and an `upload --incremental` or a fork that builds
on a version the prune removes can do the same, and so can a run that saves an
interrupted upload's partial manifest, a resume that finishes one, and a
command that stores a version's manifest again, as a balance or another
prune does. The version stored then may build on one that is gone, so it
doesn't restore, and the command that stored it exits `0`.

Since v0.58.0 `delete` and `dataset prune` list the manifests under the
prefix again once their deletes are done, final and partial, whether every
delete succeeded or one failed
([#3139](https://github.com/scttfrdmn/cargoship/issues/3139)). They judge each
manifest that listing finds that is new or changed since their last check
before the deletes: one that check didn't read, a version's manifest read
from another key or with another ETag (stored again since), a partial
manifest that records something else now, and a version that was an
interrupted upload then. An interrupted upload whose partial manifest is gone
by the time it is read may have been finished by a resume meanwhile, so its
final manifest is read and judged. When it has none, and nothing of it is
left that `cargoship delete` of it would remove, no object under its
`uploads/<id>/` and no multipart upload in progress there or under
`/PREFIX/uploads/<id>/` and `/PREFIX//uploads/<id>/`, a delete of it removed
it, as one of an abandoned interrupted upload does: it restores nothing and
needs nothing, so it is left out. Like `cargoship delete`, it lists the
multipart uploads before the objects, so a chunk a resume finishes storing
between the two listings is in one of them. When S3 refuses the listing of
those two roots, as it does to a role whose policy covers only `PREFIX/*`, it
goes on, as `cargoship delete` does, unless the upload's ID, or a version
under the prefix, says an earlier release may have stored it there. The
objects a release before v0.52.0 stored of it under those roots, or under the
prefix with its `//` collapsed, aren't counted: `cargoship delete` never
removes them, and no run of this release writes there. That check judged every other one, so the check after the
deletes doesn't name one of them: a manifest `--allow-unreadable` let it
past, and a dependent `--allow-dependents` let it strand, even once its
manifest changes, as a running interrupted upload saves its partial manifest
every 30 seconds. It judges each one as
`restore` reads it: by its whole chain, and by the files of the dataset that
chain merges to. It counts as removed every object the command sent a delete
of, whether or not S3 confirmed it, as a delete S3 applied whose answer was
lost removed the object all the same. That costs a LIST of the prefix's
`uploads/` for each 1,000 objects there, and a GET of each manifest there and
of each version a judged one's chain names. They exit `1` and name, with its
URL and why, each version or interrupted upload that:

- builds on a version whose manifest they removed, however far down its
  chain;
- reads an object they removed, at any key `dataset prune` counts it at: its
  own, its other keys, and the copy a resume kept under the prefix as
  `path.Join` cleaned it. A compaction reads the objects of the versions it
  merged, and a version reads the files of the one it builds on that it
  doesn't replace.

Of the others that listing finds, none that is new or changed since the check
before the deletes, and that the check after could judge, needs what they
removed, and the check before judged the rest. When the check after couldn't
judge some, its error says so, and names them below the ones that need what
was removed.
The check after the deletes can't see a version or an interrupted upload whose
manifest is stored after its listing, and may miss one stored while it lists:
nothing keeps one from being stored while a `delete` or a prune runs. The
fence that will is planned for v0.59.0
([#3112](https://github.com/scttfrdmn/cargoship/issues/3112)). Until then,
don't run `delete` or `dataset prune` on a dataset while a sync, an upload, a
resume or a balance writes to it. The check doesn't list the manifests a
release before v0.44.0 stored under `/PREFIX/uploads/`
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)), which v0.58.0
no longer reads ([#3111](https://github.com/scttfrdmn/cargoship/issues/3111)).

When a manifest new or changed since can't be read, or one its chain names
can't be (a throttled `GET`, a KMS failure, `AccessDenied`), or an
interrupted upload's partial manifest is gone with no final one stored, and
objects of it, or a multipart upload in progress, as a resume still storing a
chunk has, are left that `cargoship delete` of it would remove, or can't be
listed (the error says what to allow or fix first), the
command exits `1` too, with `couldn't confirm that no version needs what it
removed`, and names each, saying which are interrupted uploads: any of them
may be one that needs what it removed. Fix what stops each read
(`s3:GetObject`, or `kms:Decrypt` on its key), then run
`cargoship verify --deep s3://BUCKET/PREFIX/uploads/<id>` on each version it
names. `verify` reads a final manifest only, so it can't check an interrupted
upload; for one, see step 4 below.

When the listing after the deletes fails, the command exits `1` with
`couldn't confirm that no version needs what it removed: listing the uploads
under s3://BUCKET/PREFIX again failed`. It can't tell which versions were
stored since, so check every upload under the prefix once S3 lists it:

1. List every object under it, as `aws s3 ls s3://BUCKET/PREFIX/ --recursive`
   does. Each `uploads/<id>/` that holds `manifest.json.gz`,
   `manifest.json`, `manifest.encrypted.json.gz` or
   `manifest.encrypted.json` is a version. Each that holds only
   `manifest.partial.json.gz` or `manifest.partial.encrypted.json.gz` is an
   interrupted upload.
2. Run `cargoship verify --deep s3://BUCKET/PREFIX/uploads/<id>` on each
   version: every fork, and every older version, not only the newest of each
   dataset, as a fork of an older version may be the one that needs what was
   removed. `verify` takes several URLs.
3. Don't resume an interrupted upload; see step 4 below.

What to do about the versions and interrupted uploads the error names, or
that a `verify --deep` refuses:

1. **Store a full version now.** Run `cargoship sync --force` from the
   dataset's source, with the sync's usual flags, or, for a version an
   `upload --incremental` stored, that upload without `--incremental`. It
   uploads every file, and builds on no version, so later versions don't
   build on the ones named. `sync` builds on the dataset's newest version.
   When that version is one named, or builds on one, a `sync` without
   `--force` is refused until then, and names `--force`: `cannot read the
   previous sync state` where a version it builds on is gone, and `… of those
   objects are missing` where objects it reads are gone, though its chain is
   whole ([#2196](https://github.com/scttfrdmn/cargoship/issues/2196)). When
   the versions named are a fork off the newest one, syncs go on as before.
2. **Keep the versions it names.** Their own objects are still stored under
   their `uploads/<id>/`, and the full version holds the source as it is now,
   not as they saw it: a file the source has changed or lost since may be
   stored only in one of them. For one that only reads objects the run
   removed, `cargoship verify --deep s3://BUCKET/PREFIX/uploads/<id>` names
   those objects, and so the files that don't restore from it; the rest of
   its files do. `restore` and `verify` refuse one that builds on a version
   that is gone, as its chain can't be read, though its own objects stay
   stored.
3. **Removing one is optional cleanup.** Do it only once you have checked
   that the source, or a newer version, holds every file it stored.
4. **Don't resume an interrupted upload it names.** An interrupted upload has
   a partial manifest only, so nothing restores from it, and `verify` can't
   check it; a resume of one the error names can't record a version that
   restores. Store its files in full from the machine that ran it
   (`cargoship sync --force`, or the upload without `--incremental`), then
   `cargoship delete s3://BUCKET/PREFIX/uploads/<id>` removes what it stored,
   once nothing of it is newer than the wait the error names, as its run may
   still be going: 5 minutes for one with a partial manifest, and 15 minutes
   for one whose partial manifest is gone, which `delete` takes as an upload
   that saved no manifest.

### `sync` exits non-zero

- **A chunk failed.** No new version was written, so nothing claims the failed
  files are backed up. Fix the cause and run `sync` again.
- **Exit `130` or `143`: the sync was interrupted** (since v0.54.0,
  [#2314](https://github.com/scttfrdmn/cargoship/issues/2314)), by Ctrl-C or
  `SIGTERM`, as a `systemctl stop` or a shutdown sends. No version was written,
  but the sync keeps what it stored, its partial manifest and its resume state,
  and its error names the way on: `cargoship resume <upload-id>` continues it.
  Running the sync again instead uploads the changes as a new upload, and
  leaves the interrupted one's objects stored until `cargoship delete
  s3://BUCKET/PREFIX/uploads/<upload-id>` removes them. A sync run with
  `--trust-manifest-key` or `--trust-plaintext-manifest` that builds on a
  version needs them on the resume too, and its error names them:
  `cargoship resume <upload-id> --trust-manifest-key OLD_KEY_ARN` (since
  v0.55.0, [#2620](https://github.com/scttfrdmn/cargoship/issues/2620)). A sync stopped before
  its first write stored nothing, and says that running it again is all it
  takes. One stopped after it saved its resume state but before it stored
  anything says so too: its `cargoship resume <upload-id>` starts the upload
  over, as running it again does, and `cargoship resume clean <upload-id>`
  removes the state (since v0.55.0, [#2627](https://github.com/scttfrdmn/cargoship/issues/2627)). See
  [Resuming interrupted uploads](/guides/resuming#how-it-works).
- **"upload …'s encrypted manifest … is sealed under KMS key …, and this writer
  would seal the version it writes over it under …"** (since v0.54.0,
  [#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). The version
  the sync builds on is sealed under another KMS key than the sync's own, as
  after a move to a new key. If both keys are your dataset's, pass
  `--trust-manifest-key OLD_KEY_ARN` on each run, and on the
  `cargoship resume <upload-id>` of an interrupted one (since v0.55.0,
  [#2620](https://github.com/scttfrdmn/cargoship/issues/2620)), while a version under the old
  key is in the chain, or write one full version under the new key (`sync
  --force --kms-key-id NEW --encrypt-manifest`). A key you don't know means
  someone else stored that version: see
  [An encrypted manifest sealed under another key](#an-encrypted-manifest-sealed-under-another-key).
- **"left out N files that vanished, were replaced or changed while they were
  read"** (since v0.53.0). The version was written, with every other file.
  Run `sync` again once those files hold still, or back them up from a
  snapshot. See [A run left files out](#a-run-left-files-out-exit-1-with-its-manifest-stored).
- **"reads files from data objects that other uploads stored, and N of those
  objects are missing"** (since v0.53.0,
  [#2196](https://github.com/scttfrdmn/cargoship/issues/2196)). The version
  the sync builds on names objects of earlier versions that are gone, so the
  files the error names don't restore from it. A `cargoship delete
  --allow-dependents` interrupted before it removed a version's manifest
  leaves it so, as does removing a version's objects by hand or by a
  lifecycle rule. A version built on it would record those files as stored,
  so nothing was recorded. Run `cargoship sync --force`, with your usual
  flags, to upload every file as a full version. A fleet writer's error
  names the `docker compose exec ghostship cargoship sync --force …` command
  that keeps the watch path's excludes and encryption; run it once from the
  directory that holds the agent's `compose.yaml`. Where no KMS key is
  configured (`s3_config.kms_key_id`, `storage.kms_key_id` or
  `--kms-key-id`), the agent has no encryption to keep: its error says that
  command stores a plaintext manifest, and that setting the key and
  `encrypt_manifest: true` first stores it encrypted. Where a key is
  configured with no `encrypt_manifest: true`, its error says the command
  keeps the data under the key, but stores a plaintext manifest, and to set
  `encrypt_manifest: true` first where the dataset's manifests are
  encrypted. A writer whose manifest
  cache has the version uploads a full version itself, with a warning.
  Before v0.53.0 the sync reported no changes, or recorded those files as
  unchanged, and the latest version didn't restore them.
- **"cannot read the previous sync state".** The previous manifest exists but
  can't be read: a 403, a KMS denial, throttling, an archived or corrupt
  manifest, or a broken chain. Since v0.44.0, `sync` refuses rather than quietly
  re-uploading everything as a new chain
  ([#992](https://github.com/scttfrdmn/cargoship/issues/992)). Fix the access, or
  run with `--force` for a deliberate full sync. When the error says `N manifest(s)
  under … exist but could not be read`, `--force` doesn't get past it: every sync
  lists the manifests under the prefix and is refused while one can't be read, so
  the next sync fails the same way. Make each one readable: fix what refuses the
  read, or put back a readable copy of a damaged one, such as an earlier object
  version if the bucket keeps them. A manifest a newer cargoship wrote (`this
  archive needs a newer cargoship`) isn't damaged: run that cargoship, or a
  later one, and don't remove it. A damaged one that can't be repaired can be
  removed by hand. That gives up its version and every later version that
  builds on it, since none of them restores without it; the error names those
  versions. The next sync is then refused on their broken chain, and names
  `--force`, which clears it. `cargoship delete s3://…/uploads/<id>` removes
  the rest of an upload's objects, found by listing them, once nothing under
  the upload was written in the last 15 minutes, since a run with no manifest
  may still be storing them. It refuses one that a later version builds on:
  delete the versions given up first, in the order the error names them (the
  furthest down the chain first, so none builds on one before it), or pass `--allow-dependents`, which makes the uploads its
  refusal names unrestorable. While another manifest under the prefix can't
  be read, whether it, or a version whose chain runs through it, builds on the
  one removed is unknown, so the error names those as what the removal may
  also give up, and delete refuses on the same grounds. Pass
  `--allow-unreadable` only once you know none of them builds on the upload.
  A newer cargoship reads its own manifests, so when one of them sits beside a
  damaged one, run it first: it names every version the removal gives up, or,
  beside a second damaged one, more of them, and those it may also give up.
  If delete names other uploads that use the
  upload's objects (a compacted version or a copy that names them, or an
  interrupted upload), leave those objects in place rather than pass
  `--allow-dependents`. Since v0.52.0 the error says so, and names no
  `--force` ([#1849](https://github.com/scttfrdmn/cargoship/issues/1849)).
- **"source directory … holds no files"** (since v0.51.0,
  [#1450](https://github.com/scttfrdmn/cargoship/issues/1450)). An unmounted
  share, or a container bind mount whose source is missing, looks empty, and with
  `--track-deletes` the sync would have recorded every file deleted. Mount the
  source. If the directory really is empty, pass `--allow-empty-source` (a fleet
  watch path: `allow_empty_source: true`).
- **"refusing to record N of the M files … deleted (…, over the 50% cap)"** (since
  v0.51.0). With `--track-deletes`, a sync that would record more than half of the
  previous version's files deleted is refused, since a partly mounted source looks
  the same. Check the source. If the deletions are real, pass
  `--max-delete-percent 100` for that run (a fleet watch path:
  `max_delete_percent`).
- **The version it builds on changed while it ran** (since v0.51.0). A
  `cargoship delete` of that version, or a `dataset prune` that compacted it, ran
  at the same time. The sync records nothing, deletes what it stored, and names
  that version. Run `sync` again: it builds on the dataset as it is then.
  The sync checks that version once, just before it stores its own manifest,
  so this catches only a change made before that check. Nothing keeps a
  `delete` or a `dataset prune` from removing the version after it: the sync
  then exits `0`, and the version it stored doesn't restore. Since v0.58.0 the
  `delete` or prune lists the versions again once its deletes are done, and
  exits `1` naming that version when its manifest was stored before that
  listing ([#3139](https://github.com/scttfrdmn/cargoship/issues/3139)); see
  [a version stored while it ran](#delete-or-prune-a-version-stored-while-it-ran-may-not-restore)
  for what to do: run `sync --force` then, and keep the version it names.
  That detects it after the fact. A fence that keeps the two apart is planned
  for v0.59.0 ([#3112](https://github.com/scttfrdmn/cargoship/issues/3112)).
  Until then, don't run `delete` or `dataset prune` on a dataset while a sync
  or an upload builds on it.
- **"no ETag was reported for s3://…, the manifest of upload …"** (since
  v0.52.0, [#1978](https://github.com/scttfrdmn/cargoship/issues/1978)). The read
  of the version the sync builds on came back without an `ETag` header, so a
  rewrite of its manifest after the read can't be told, and the sync stored
  nothing. S3 sends one with every read; a proxy or an S3-compatible store in
  front of it that drops the header has to pass it on.
- **"the store reports no ETags: neither the listing of the objects of upload …
  nor a HEAD of s3://…, its manifest, gave one"** (since v0.52.0,
  [#1978](https://github.com/scttfrdmn/cargoship/issues/1978)). The store gave
  the manifest's ETag when the sync read it, but neither its listing nor a HEAD
  of it gives one, so a rewrite of the manifest after the read can't be told,
  and the sync stored nothing. Have the store, or the endpoint in front of it,
  report ETags.
- **"the store reports no ETags now: the listing of the objects of upload …
  gave none, nor did a HEAD of s3://…, its manifest"** (since v0.52.0,
  [#2111](https://github.com/scttfrdmn/cargoship/issues/2111)). The store
  listed the version the sync builds on with ETags when the sync started, and
  lists none by its manifest's write, nor does a HEAD of that version's
  manifest give one, so a rewrite of it since can't be told, and the version
  wasn't recorded. Have the store, or the endpoint in front of it, report
  ETags, and run `sync` again.
- **A failed sync deletes what it stored** (since v0.51.0), so its role needs
  `s3:DeleteObject` on the prefix. When a delete is refused, the objects stay
  under `uploads/<upload-id>/`; remove them with
  `cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id> --dry-run`, then without
  `--dry-run`, as in [cleanup incomplete](#cleanup-incomplete-a-failed-upload-left-objects-behind).
  A sync that was killed, and a `ghostship` cycle (its role can't delete), leave
  their objects the same way. Since v0.52.0 an agent names what its failed cycles
  left. Once a later cycle of the watch path completes, or once more than 3 have
  failed in a row, it removes the older cycles' local resume states, and their
  uploads are unfinished. `fleet status` counts them under `UNFINISHED`, and
  `--json` names them in `unfinished_uploads`. Delete each one as above, from
  the control machine. The agent stops naming one once nothing is left under it,
  or once it has a final manifest, as after a resume
  ([#1907](https://github.com/scttfrdmn/cargoship/issues/1907)). It keeps a
  state saved in the last 15 minutes, as by a resume, which saves the state as it
  starts. Stop the agent while you resume anyway: the save time is the host's
  clock, which can step. `fleet status` counts the states it holds under `HELD`. See
  [What a failed cycle leaves](/enterprise/ghost-ship#what-a-failed-cycle-leaves).

`sync` finds its previous version by the source's **absolute** path. Moving or
remounting the source directory looks like a first sync, and uploads everything.

### `migrate --delete-original` kept the original

`migrate` deletes the original archive only when every extracted file is in the
new upload at its size, and the archive held nothing the new format can't store
([#911](https://github.com/scttfrdmn/cargoship/issues/911)). Otherwise it keeps
the original, prints the reason, and exits `1`. Your data is in both places.
Check the reason before you delete the original by hand. It is on stderr, under
"Errors:" with `original archive kept:`; before v0.54.0
([#2320](https://github.com/scttfrdmn/cargoship/issues/2320)) it was on stdout,
under "Warnings:".

If the delete itself fails, as without `s3:DeleteObject` on the original,
`migrate` says `migration stored … as upload … under …, but the original
archive wasn't deleted: …` and exits `1`. The new upload is stored and
complete. Check it with `cargoship verify --deep`, then delete the original
yourself. Before v0.54.0 this exited `0`, with the original still there.

### An upload is refused by a budget or quota

`upload`, `sync`, `create upload`, `migrate`, `resume` and each `ghostship run`
cycle check budgets before they write anything, so a refused run stored nothing
and costs nothing. The error names the limit that would be passed:
`project budget exceeded`, `project volume quota exceeded`, `global budget
exceeded` or `global volume quota exceeded`, with the limit, the current figure,
what this run adds, and the overage. With contract pricing set, the spend
figures are net.

- **Waiting helps only a calendar window** (and uploads in flight, below). A monthly, quarterly or yearly cost
  budget starts again in the next window; a fixed or lifetime one doesn't, and
  the volume quota is cumulative and never resets. Deleting data past its
  minimum storage duration lowers a cost budget's projection, not the volume
  ([The budget gate](/guides/cost/budgets#the-budget-gate)).
- **Raise the limit** if the spend is approved: `cargoship budget set P --cost NEW`
  or `--volume NEW`, or `budget set --global …` for the org-wide ceiling. Only the
  flags you pass change.
- **Or go ahead once** with `--ignore-budget`. The run is still recorded, so it
  counts toward the next check.
- **Uploads in flight count too** (since v0.56.0 for a cost budget, v0.57.0
  for a volume quota). A refusal with the line `N uploads in flight that
  other gates let through, …` (or `reserved_volume is N uploads in flight
  …`) counts the other runs that share the budget store, on any machine,
  until their records count them. Retry once one of them ends: when the data
  recorded and those uploads reach the limit on their own, the refusal says
  every upload is refused until then.
- **A left reservation**, listed under that line, is a stopped run's, counted
  for 7 days. It starts `upload … was left at …`, `upload … was completed
  at …`, `upload …, a ghostship cycle that failed, …`, `upload …'s
  reservation, made by a run …` (one whose run stopped renewing it), or
  `reservation … was left at …`. What it says next names the way on, which
  depends on how its run ended. Follow that way, as the table below says. A
  delete always comes after the checks the message gives: that the upload is
  your stopped run's, and that its dry run says it didn't complete. See
  [Uploads in flight](/guides/cost/budgets#uploads-in-flight).

| The message says | The way on |
|---|---|
| ``resuming it (`cargoship resume ID` there) records it``, or `once that run is gone, resuming the upload …` | Resume the upload where it ran, which records it and replaces the reservation. Or delete what it stored, after the checks, and then `cargoship budget release ID`, once a second dry run says nothing else is stored, as the message says. |
| `its source is gone, so it can't be resumed`, `a check refused its version, so no resume may complete it`, or `… failed and may have stored data no record counts, … cleanup removed its resume state, so no resume can finish it` | No resume can finish it. Delete what it stored, after the checks, and then `budget release ID`, once a second dry run says nothing else is stored, as the message says. |
| `was completed at … by …, but its cost record failed` (or `its upload was completed at …`) | The upload is complete, so don't resume or delete it. Record it with the `cargoship budget reconcile PROJECT --location s3://BUCKET/PREFIX --adopt --apply` the message gives, after a run without `--apply`, a dry run that says what it would record. Then the `budget release ID` it gives removes the reservation. |
| `a ghostship cycle that failed` (or `it is a ghostship cycle's`) | The writer can't delete. While it holds the cycle's resume state (`HELD` in `fleet status`), `cargoship resume ID` on the writer, with the agent stopped, finishes it. Once the agent retires the state, check that `fleet status --json` names the upload in that writer's `unfinished_uploads`, and delete it with credentials that can, after the checks. If the message says `No resume can finish it`, only that delete is left. |
| `reservation … was left at …`, which names no upload | Once what its run stored is deleted or counted, `budget release ID` removes it. |

`cargoship budget status P` (or `--global`) shows where the project stands. See
[Budgets & volume quotas](/guides/cost/budgets).

### The budget store can't be loaded

When a budget store exists but can't be used, the budget-checked commands refuse
to start rather than treat it as "no budgets":

```
refusing to upload: budgets can't be enforced because the budget store could not be loaded: … (repair the store, or pass --ignore-budget to upload without the budget check)
```

That covers a store that can't be parsed (after a hand edit or a disk error), one
that can't be read, and an S3 store that can't be reached, with no local copy
cached. No cargoship command overwrites a store it can't parse.

1. **Read the error.** It names the file or the S3 location, and the cause.
2. **Fix access** for an S3 store (credentials, `s3:GetObject` and `s3:PutObject`
   on the store's prefix, network), or **repair the JSON** of a local file.
3. **If you can't repair it,** move the file aside to start over with no budgets,
   and set them again with `budget set`. The spend it recorded is then gone from
   every total. Move its accrual ledger (`budgets.accrual.json` beside it, since
   v0.52.0) aside with it, or the ledger keeps that spend. Move the budget
   gate's reservations (`budgets.reservations.json` beside it, since v0.56.0)
   aside too, or a reservation a stopped run left in them keeps counting
   against the same project names for up to 7 days; keep that copy, since it
   names the uploads whose stored data no record counts. See
   [the accrual ledger](/guides/cost/budgets#the-accrual-ledger) and
   [uploads in flight](/guides/cost/budgets#uploads-in-flight).
4. **To keep working meanwhile,** pass `--ignore-budget`. That runs with no budget
   check at all, so nothing stops a run that would pass a limit, and the run isn't
   recorded in a store that can't be loaded. Use it for a run you'd approve anyway.

### An upload is refused by `require_live_pricing`

With `cost_control.require_live_pricing: true` and a cost budget that applies, the
budget gate refuses a run it would price from CargoShip's built-in table, or
whose cost estimate fails, with exit `1`. The error names each price that would
have come from the table, and why:

```
Error: cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table (verified 2026-12-03) rather than the AWS Price List: STANDARD storage: the AWS Price List API refused the request (pricing:GetProducts isn't allowed) (…); allow pricing:GetProducts for these credentials, or pass --ignore-budget to skip the budget check
```

- **`pricing:GetProducts isn't allowed`:** add `pricing:GetProducts` to the
  credentials the command runs with. A fleet agent's write-only policy doesn't
  have it; add it there if the agent must price live.
- **`couldn't be reached`:** the machine can't reach the Price List endpoint in
  us-east-1 (no network, or a VPC with only an S3 endpoint). Allow that traffic.
- **`throttled or failed the request`:** the Price List throttled the request,
  or failed it (a 5xx). Run the command again later.
- **`credentials were expired or not recognized`:** AWS didn't take the
  credentials the request was signed with (an expired session token, an
  unknown access key, a bad, incomplete or missing signature, or a skewed
  clock). Refresh them, as in "Expired or rotated credentials mid-run" above,
  and run the command again.
- **`rejected the request`:** the Price List answered with an error, which the
  warning gives (a query it doesn't know, for instance). Fix what it names.
- **`has no S3 prices for` the region:** the Price List doesn't cover it; this
  setting can't be met there, so turn it off for that machine.
- **For one run,** `--ignore-budget` skips the check entirely.

See [live pricing](/guides/cost/estimate#live-pricing).

### Recorded spend is wrong

CargoShip has no command that reprices or deletes a spend record: `budget remove`
removes a project's limits and keeps its spend, and deleting an upload doesn't
lower it. The records give `budget status`'s totals, the `cost` reports and the
volume quota. Since v0.52.0 a cost budget is enforced on its
[window](/guides/cost/budgets#budget-windows) instead, from the accrual ledger,
and that you can correct: deleting data closes its entries, so it stops
counting from then (with the rest of any minimum storage duration);
`budget reconcile --apply` brings the ledger in line with what S3 stores; and
`budget entry reattribute`, with the entry's upload, class and location,
`--to` and `--at`, makes an entry's data another project's from that time
([Changing an accrual entry by hand](/guides/cost/budgets#changing-an-accrual-entry-by-hand)).
What you can correct in the records, and how:

- **DEEP_ARCHIVE spend recorded by v0.14.0–v0.48.0** may be 21 times too high.
  Find the records and choose a fix as
  [Upgrading](/start/upgrading#deep-archive-spend-recorded-before-v0-49-0)
  describes.
- **A test upload counted toward the global ceiling.** Once a budget store exists,
  every completed upload and sync is recorded, with or without `--project`, and
  counts toward `budget set --global`. Delete the test upload with
  `cargoship delete`, which closes its ledger entries, or raise the ceiling by
  the test's spend. To
  keep later tests out of it, run them with `CARGOSHIP_BUDGET_STORE` pointing at a
  scratch file that doesn't exist: with no store there, nothing is recorded.
- **Spend recorded under the wrong project** can't be moved in the records, so
  the project that holds it keeps its volume, and its totals. Move its cost in
  the ledger with `budget entry reattribute`, or raise that project's limits.
- **Spend recorded before you set contract pricing** stays at list price: each
  record keeps the prices it was recorded at.

Starting a new store (a new `cost_control.budget_store_location`) clears every
record, and every total with them.

### A fleet writer refuses a full version: fewer files than its cycles found

```
refusing to upload a full version of …: its scan found N files, M fewer than the K this writer's cycles found at …
```

A ghostship cycle uploads a full version when it can't build on its last
version: its expired manifest cache entry couldn't be re-validated, or the
version it cached was deleted. Since v0.52.0 that full version is checked
against the writer's [`.lastscan` anchor](/reference/glossary#lastscan-anchor),
the count of files its cycles found, and refused when it would leave out more
than the watch path's `max_delete_percent` (50% by default)
([#1923](https://github.com/scttfrdmn/cargoship/issues/1923)). A share that is
half mounted looks the same as files deleted.

1. **Check the source.** Is the watch path fully mounted into the container,
   read-only, at the path the config names?
2. **If the files really are gone,** reset the count once by deleting the record
   the error names. In the container that `ghostship init`'s `compose.yaml`
   runs, from the directory that holds `compose.yaml`:
   `docker compose exec ghostship rm '/home/cargoship/.cargoship/manifest-cache/<hash>.lastscan'`.
   The next cycle uploads the full version and records the count it finds. Or
   raise the watch path's `max_delete_percent` (`100` turns the check off), bump
   `version` and re-sign the config. When deleting the record wouldn't help, the
   refusal doesn't name it, and says to raise the cap for one cycle instead.

See [A full version is checked against the writer's last count](/enterprise/ghost-ship#a-full-version-is-checked-against-the-writer-s-last-count).

### A fleet agent refuses its config

An agent checks each pulled config before it adopts it. A refused config is never
run: the agent keeps running its last-good config, reports `config_error` in its
heartbeat (`fleet status` shows the writer `HEALTHY NO`, with the refusal as its last
error), and `--once` exits non-zero. Read the reason in
the agent's log or in `config_error`:

| The agent says | What to do |
|----------------|------------|
| `refusing … under --strict: N unknown key(s) …` | `ghostship run --strict` refuses keys nothing reads. Run `ghostship validate-config` on the config, fix the keys it names, bump `version`, re-sign. |
| `refusing … under --strict: N unimplemented watch-path key(s) …` | Remove `include_patterns`, `min_age` and `recursive` from each watch path, bump `version`, re-sign. If the agent's saved config has them too, it has nothing it can run under `--strict` until it adopts the fixed one. |
| `refusing config version N: this writer already adopted version M, so it is a rollback …` | A config older than the one the writer runs, such as a rollback or a replay. Publish the config you want at a `version` above `M`. |
| `refusing config version N (sha256 …): this writer already adopted a different config at version N …` | An edit without a version bump, including an unversioned config edited in place. Bump `version` and re-sign. |
| `refusing config: widens scope without allow_scope_expansion (…)` | Set `allow_scope_expansion: true` in the version that widens scope, if you meant it. |
| `watch path P is a symbolic link to D2, but this writer pinned it to D1 …` | Not a config refusal: the agent refuses to back up that path. Point the link back at `D1`, or publish a config version with `allow_scope_expansion: true`, which lets the writer pin it afresh. |
| `… without the last config this writer adopted it can't be checked …` | The saved baseline file is damaged or holds another writer's config. Once you trust what the control prefix holds, remove the file the error names; the next start adopts the pulled config, as a first start does. |

Check a change before you publish it with
`cargoship ghostship validate-config NEW.yaml --baseline DEPLOYED.yaml`, which
applies the same checks. See
[signed config](/enterprise/ghost-ship#signed-config-over-s3-pull-mode).

### A fleet cycle stopped: its watch path changed

```text
watch path /volume1/share/docs is now reached through the link /volume1/share, which it wasn't when this cycle checked it, so the cycle stopped before the scan (#2206): it would back up another directory under this watch path's name. ...
```

Or `… is another directory than the one this cycle checked: it, or a directory
above it, was replaced, …`, or `… can't be read now (…), though it could when
this cycle checked it, …`. Since v0.53.0 a cycle checks its watch directory
again just before its scan, just after it and just before its upload, and
stops if a link appeared on the path or the directory was replaced
([#2206](https://github.com/scttfrdmn/cargoship/issues/2206)). Since v0.54.0
the directory it records is the one it opens for its reads, just after its
link check, and it stops with `… was a symbolic link when this cycle opened
it, …` when the watch path was a link by then, or `… was no directory when
this cycle opened it, …` when it was a file, or on Windows a junction
([#2273](https://github.com/scttfrdmn/cargoship/issues/2273)). The cycle
stored nothing for that watch path. `fleet status` shows the writer
`HEALTHY NO`, with the message as its last error, and the next cycle checks
the path afresh.

1. **Find what changed the path.** A share remounted or reconnected during the
   cycle, or a tool that swaps a directory in place, does it. So does someone
   putting a link on the path to make the agent back up another tree.
2. **If nothing should have changed it,** check who can write to the
   directories above the watch path, and take that access away.
3. **If the change was meant,** and the path now goes through a link, the next
   cycle refuses it unless the watch path sets `follow_root_symlink: true`;
   see [A watch path that is a symbolic link](/enterprise/ghost-ship#a-watch-path-that-is-a-symbolic-link).
   Otherwise the next cycle backs it up as it is then.

### A fleet writer shows `NO (stale)`

`fleet status` shows a writer `HEALTHY NO (stale)` (`"stale": true` in
`--json`), and `fleet monitor` alerts on it, when it hasn't checked in for
longer than `--threshold` (default `2h`), or for twice the cycle its heartbeat
reports when that is longer. Since v0.53.0 `fleet status` says so whatever
the writer's last heartbeat says
([#2207](https://github.com/scttfrdmn/cargoship/issues/2207)). Before, a
writer whose agent had stopped weeks ago could show `HEALTHY yes`. What it
backed up still restores; what is missing is every backup since.

1. **Is the agent running?** On its host, from the directory that holds the
   `compose.yaml` that `ghostship init` wrote: `docker compose ps`, then
   `docker compose logs ghostship`. If it stopped, find out why in the log,
   then start it again with `docker compose up -d`.
2. **If it runs, read its log.** The agent writes its heartbeat at the end of
   each cycle, and logs `failed to write heartbeat` when that write fails:
   expired credentials, a changed role or bucket policy, or no route to S3.
3. **A cycle that is still running,** such as the first full version of a
   large share, writes no heartbeat until it ends. The log shows it running;
   the writer checks in again when it ends.

See [Monitoring](/enterprise/ghost-ship#monitoring).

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

### A fleet signing key is lost or must be rotated

The config-signing key (from `ghostship config-keygen`) is separate from the KMS
key, and losing it loses no data: agents keep backing up with the last config
they adopted. What you lose is the ability to change their configs.

- **`config-keygen` never overwrites** an existing key file, so it can't replace a
  fleet's key by accident. Generate the new pair into a new directory.
- **Rotating means re-baking every bundle.** Each agent verifies against the public
  key it was deployed with. So:
  1. Re-sign every config with the new private key, at the writer's current
     `version` or above, and publish it. Agents still on the old key refuse it and
     keep running their last-good config.
  2. Put the new `config-signing-public.pem` into every agent's bundle (and its
     `--public-key` mount), and redeploy. Each agent adopts the re-signed config
     on its next pull.

  Don't redeploy first: an agent with the new public key finds only configs it
  can't verify, and a saved config signed with the old key can't run (it still
  guards against a rollback or a widening), so it backs up nothing until the
  re-signed config arrives.
- **If the private key was exposed,** rotate as above: anyone holding it can sign a
  config your agents accept.

See [the signing key](/enterprise/ghost-ship#the-signing-key).

## See also

- [Fleet mode (ghostship)](/enterprise/ghost-ship) · [Fleet tutorial](/enterprise/fleet-tutorial)
- [Resuming interrupted uploads](/guides/resuming)
- [Verifying integrity](/guides/verifying)
- [Restoring files](/guides/restoring)
- [Exit codes](/reference/exit-codes)
- [Troubleshooting](/reference/troubleshooting) · [FAQ](/reference/faq)
