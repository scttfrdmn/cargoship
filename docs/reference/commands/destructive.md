# Destructive operations

::: danger These commands permanently remove data
Nothing below can be undone. Preview with `--dry-run` where the command has one,
and reserve the confirmation-skipping flags (`delete --yes`, `scuttle --force`,
`dataset prune --force`) for automation you trust, after a `--dry-run` in the
same script.
:::

## Every command that removes data

| Command | What it removes | Preview | Guards |
|---------|-----------------|---------|--------|
| `delete` | One upload: its chunks, direct-upload objects and manifest, anything else under its `uploads/<id>/` that no other upload names, and the multipart uploads left open there. | `--dry-run` | Prompt (`--yes` skips it). Refuses if a newer version or another upload depends on it, if a manifest under the prefix can't be read, if the uploads or the multipart uploads under it can't be listed, if one of those received a part in the last 15 minutes, if the upload was copied or moved from another prefix, or if it is the last version of its dataset to hold some files and the other versions' syncs don't track deletes (`--allow-dropping-files`). Since v0.55.0 it also refuses, in a dry run too, a version that the `.pre-compact.bak` of a compaction a prune hasn't checked builds on, naming the backup and its LastModified, as `dataset prune` keeps such a version: an undo of that compaction chains the compacted version to it again ([#2826](https://github.com/scttfrdmn/cargoship/issues/2826)). `--allow-dependents` deletes it anyway. It reads only the backups beside a version that records its compaction, so not those of a compaction a release before v0.55.0 stored, which records none: v0.54.0 read none. A backup S3 won't let it read (a 403 to its HEAD, which a skewed clock gets too), one in an archive storage class, or one that isn't a manifest is said on stderr, each on its own, and the delete goes on; any other failure to read one, a body cut off included, stops it, with nothing deleted. Since v0.55.0, in a dry run too, it judges the manifest as `restore` does, and refuses one a read refuses until `--trust-plaintext-manifest` or `--trust-manifest-key`, and one whose version chain can't be read until `--allow-unreadable` ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653)). It deletes only what it can show is the upload's, as a manifest planted under the prefix can name any object in the bucket. It never deletes another upload's objects, but with `--allow-nested-uploads` (below). One that another manifest under the prefix also names it lists as `Not deleted`; one in another upload's root that only this manifest names refuses the delete until `--allow-outside-objects`, which leaves it in place, lists it as `Not deleted`, and deletes the rest. It refuses an object the manifest names in no upload root, as a direct upload before v0.31.0 stored its files, until `--allow-outside-objects`, and one in a root that holds no manifest and was written to in the last 15 minutes, as a compacted version's pruned ancestors' roots can be, until nothing has been written there for 15 minutes. Pass a flag only once you have found out who wrote the manifest, by CloudTrail data events against your own record of the upload, and know it is genuine ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)), after a `--dry-run` with it. See [Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle). Since v0.56.0 it refuses, in a dry run too, while something it would delete or abort is in, or beside, an upload root nested in its own (`uploads/<id>/…/uploads/<other>/`) that holds what CargoShip writes in an upload's root: an object named like a manifest, a chunk under `shard-N/`, a file under `files/`, or a multipart upload ([#2877](https://github.com/scttfrdmn/cargoship/issues/2877), [#2964](https://github.com/scttfrdmn/cargoship/issues/2964)). Another upload may be stored there, and would go with it. The refusal names each root with the checks that tell what it holds: `cargoship list` (which reads only a final manifest, so it can't see an upload still running or interrupted), `aws s3 ls --recursive` (which shows when each object was written) and `aws s3api list-multipart-uploads`. Pass `--allow-nested-uploads` only once they show nothing there is wanted; it deletes as v0.55.0 did. Since v0.58.0 it first reads each object there named like a manifest, at the key it listed: it refuses, whatever the flags, over one a later release wrote, and, unless `--allow-unreadable` is given as well, over any other it doesn't read whole as a manifest marked with this release's format floor, one a release before v0.58.0 wrote included. The refusal names the way on from each ([#3166](https://github.com/scttfrdmn/cargoship/issues/3166)). It also refuses an interrupted upload, or one with no manifest, that a release before v0.51.0 may have begun under `/PREFIX`, while S3 refuses the read and the listing that would show a completed upload's manifest there, with no flag past it ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988)): grant what the refusal names, and run it again as a dry run, where `Will delete upload: <id>` means the upload is complete. See [Upgrading](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle). Since v0.58.0, once its deletes are done, whether each succeeded or not, it lists the manifests under the prefix again and exits `1` naming each version or interrupted upload stored, or stored again, since its last check that builds on a version whose manifest it removed or reads an object it removed, or with `couldn't confirm that no version needs what it removed` when it can't tell ([#3139](https://github.com/scttfrdmn/cargoship/issues/3139)). It can't see one stored after that listing, so until the fence of [#3112](https://github.com/scttfrdmn/cargoship/issues/3112), don't run it while a sync, an upload, a resume or a balance writes to the dataset. What to do: [recovery](/reference/recovery#delete-or-prune-a-version-stored-while-it-ran-may-not-restore). |
| `scuttle` | **Every object** under `--prefix`, or in the whole bucket without one, including data CargoShip didn't write. | `--dry-run` | Type the bucket name, then `SCUTTLE`, then `yes` (`--force` skips all three). A prefix matches whole path segments only, so `backup` doesn't match `backup-2024/`. The prefix is `--prefix` only: a positional argument (`scuttle --bucket B test-data/`) exits `2`, where it used to be ignored and the whole bucket targeted (#1645). So does an empty `--prefix` (`--prefix ""`, or `--prefix "$DATASET"` with the variable unset), which targeted the whole bucket before v0.54.0 (#2315): to scuttle the whole bucket, leave `--prefix` off. Since v0.55.0 a `--prefix` scuttle, its dry run too, refuses, deleting nothing, while it can't list a rooted root of an upload under the prefix (`/p/uploads/<id>/`, `/p//uploads/<id>/`) or the upload's root under the prefix cleaned, and while a rooted root holds an object that no upload's manifest there names: an upload's own manifest no longer vouches for what such a root holds ([#2656](https://github.com/scttfrdmn/cargoship/issues/2656), [#2713](https://github.com/scttfrdmn/cargoship/issues/2713)). Grant the `s3:ListBucket` the refusal names. Where a root holds objects no manifest names, find out whose they are before you remove any: list the root for a manifest of its own, and, on a bucket with CloudTrail data events, look up who stored each object (its `PutObject`). See [Upgrading](/start/upgrading#v0-55-0-prefixes-with-doubled-slashes-or-dot-segments). |
| `dataset prune` | The versions of a dataset older than the newest `--keep-last` N, and every object no kept version references. | `--dry-run` | Prompt (`--force` skips it). Refuses if a manifest can't be read, the data was copied or moved, or an interrupted upload builds on a version it removes, or would drop a file the kept versions' syncs, which don't track deletes, keep (`--allow-dropping-files`). A kept version whose parent goes is rewritten self-contained first, after backing it up to `.pre-compact.bak`, and only if its manifest and those of the versions it builds on are unchanged since prune read them; otherwise the compaction isn't stored, or is undone (it stands when that version was removed, and it and its backup are kept when the check fails; a manifest another command stores over it while prune removes the version's legacy copy is kept, with the backup; an undo onto a version removed meanwhile is replaced by the compaction again when every object it names is stored), nothing is deleted, and prune exits `1`, saying to run it again. The compaction is stored at the version's normalized key, beside its backup, and a copy of the manifest at the legacy `<prefix>//uploads/<id>/` key is removed. The backup is stored only where there is none, so a version with a backup beside it isn't compacted, and prune exits `1` (another prune is compacting it, or one left the backup). The backup records when the check finds the compaction good; until then another prune keeps the versions it builds on, warns on stderr, and exits `1`. Before it changes anything, in a dry run too, prune refuses, changing nothing, when an object the kept versions name, as each will be once compacted, isn't stored: one missing already (a delete by hand, a lifecycle rule, or a `delete` or `balance` that didn't finish or is still running), or a key a compaction would name that the versions don't read, or that one a prune before v0.54.0 stored names (#2438); a dry run that can't list them warns on stderr instead. Before any delete, prune lists the versions again, and deletes nothing when a kept version builds on one it removes, or when an object the kept versions name isn't stored any more (another command deleted it while prune ran). Each of the two checks lists each upload the kept versions name objects in (one LIST per 1,000 objects, and one more under the legacy `<prefix>//uploads/<id>/` of an upload with an object not found there); the first reuses the listing of the uploads it removes. It also deletes the chunks a `balance` of a version it removes wrote under its root that no manifest names (`shard-N/chunk-rebalance-M` only): those there when it plans, which a dry run and the prompt count, and, once its deletes are done, those a balance stored meanwhile, under each version whose manifest that listing no longer shows, even when another delete failed; under one whose manifest is still there, it names them and leaves them, for a prune run again (one LIST per 1,000 objects of each version it removes, each time). Encrypted-manifest datasets aren't supported, and neither is compacting a chain of direct and chunked versions; deleting whole versions of either mode is. Since v0.55.0, before it plans, in a dry run too, prune judges each version it keeps, and the versions each builds on, as a read does, and refuses one a read refuses until `--trust-plaintext-manifest` ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). It refuses to delete data under a KMS key that the versions it keeps don't show, as after `sync --force` under a new key, until `--trust-manifest-key` names the key they show, as the refusal says; `--kms-key-id` vouches for none of this ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)). Separately, it refuses to store a compaction under a key nothing vouches for: a key the chain's base doesn't show, as after `sync --kms-key-id` named a new key without `--force`, until `--kms-key-id`, `storage.kms_key_id`, the bucket's default encryption or `--trust-manifest-key` names it ([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)); and, for a compaction with none of its data under a KMS key, the key its manifest is stored under, until `--kms-key-id`, `storage.kms_key_id` or the bucket's default encryption names it ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)). It refuses to delete an object a manifest names in no upload root until `--allow-outside-objects`, and never deletes another upload's objects, but with `--allow-nested-uploads` (below) ([#2662](https://github.com/scttfrdmn/cargoship/issues/2662)). A prune that compacts HEADs the data the compaction names, to tell how to store it, so it needs `s3:GetObject` on the data, not only the manifests, and is refused where S3 refuses the HEAD. Vouch, or pass a flag, only for a version you know is genuine: the refusal names the kept version's upload ID, so check with `dataset versions` (or your sync's log) that your own sync wrote it, at that time, and otherwise find out who did, by CloudTrail data events ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)). See [Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle). Since v0.56.0 it refuses, in a dry run too, while an object it would delete is in, or beside, an upload root nested in the root of a version it removes that holds an object named like a manifest, a chunk under `shard-N/` or a file under `files/` ([#2935](https://github.com/scttfrdmn/cargoship/issues/2935)): another upload or dataset may be stored there, and a version planted or rewritten with `s3:PutObject` alone can name its objects. The refusal names each root with the checks that tell what it holds, as `delete`'s does. A dry run that can't list those roots says so; the prune then refuses. Pass `--allow-nested-uploads` only once the checks show nothing there is wanted; it prunes as v0.55.0 did. Since v0.58.0 it first reads each object there named like a manifest, at the key it listed, and refuses, whatever the flags, over one a later release wrote, or any other it doesn't read whole as a manifest marked with this release's format floor, one a release before v0.58.0 wrote included. The refusal names the way on from each ([#3166](https://github.com/scttfrdmn/cargoship/issues/3166)). See [Upgrading](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle). Since v0.58.0, once its deletes are done, whether each succeeded or not, it lists the manifests under the prefix again and exits `1` naming each version or interrupted upload stored, or stored again, since its last check that builds on a version whose manifest it removed or reads an object it removed, or with `couldn't confirm that no version needs what it removed` when it can't tell ([#3139](https://github.com/scttfrdmn/cargoship/issues/3139)). It can't see one stored after that listing, so until the fence of [#3112](https://github.com/scttfrdmn/cargoship/issues/3112), don't run it while a sync, an upload, a resume or a balance writes to the dataset. What to do: [recovery](/reference/recovery#delete-or-prune-a-version-stored-while-it-ran-may-not-restore). |
| `balance --execute` | Source chunks no file references any more, after the rebalanced manifest is stored: since v0.55.0 only the upload's own, as it moves only the upload's own files, never a chunk of another upload that a compacted manifest names ([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). Since v0.57.0 not one outside the upload's own roots, as one it read at its key before #1637 is, where another upload or a dataset's compacted version may store an object, as `delete` leaves one (#2781); nor one in, or beside, an upload root nested in the upload's own that holds what CargoShip writes in an upload's root, a manifest, a chunk or a file under `files/`, as `delete` and `dataset prune` leave one (#2877): it lists the upload's root just before the deletes, leaves each such chunk, and names it, with the commands that check it, and leaves them all, each named, when it can't list it ([#3010](https://github.com/scttfrdmn/cargoship/issues/3010)). The rebalanced manifest names none of them, so no later balance deletes them: check each as the warning says, and remove it by hand. A key or root there that holds a control character or isn't UTF-8 is shown escaped, with no command ([#3079](https://github.com/scttfrdmn/cargoship/issues/3079)). On a failure before it is stored, the new chunks it wrote, which nothing names; not those a stored manifest names, nor any when the manifest's write may still be stored (#1781); a manifest read back that names any of them is stored, and one stored again after removing a pre-v0.44.0 legacy copy is stored only if it is still the one read back. Each run's new chunks have keys of their own, so it never deletes another run's. It stores the manifest only if it is still the one the run read, so of two overlapping runs only one stores its manifest; the other deletes its own new chunks and exits 1, saying to run it again. For an upload a release before v0.44.0 stored under `<prefix>//uploads/`, a run whose manifest another run replaces, or deletes, while it removes that legacy copy leaves the chunks it vacated, lists them to delete once the manifest is settled, and exits 1. | `--dry-run` | Since v0.57.0, before it plans, it refuses a chunk the manifest names as the upload's own that may be another's (its dry run makes the same check before it plans, and plans all the same: it shows its plan, then says `--execute` would be refused, and why, exit `1`): one outside the upload's own `uploads/<id>/`, or one whose key balance reads it at is in the root of another upload whose manifest is there, or in, or beside, an upload root nested in the upload's own, or in an upload root outside it the chunk is read in, that holds what CargoShip writes in one (a manifest, a chunk, a file under `files/`, or, outside, a multipart upload, or an object at a key no CargoShip run writes), as an upload still storing there does before it saves its manifest; naming each, with how to tell whether the manifest is genuine and what each root holds. What such a root outside holds of what a run writes there, a chunk exactly as a run names one (`shard-N/chunk-M` or `shard-N/chunk-rebalance-M`, N and M without leading zeros, `.tar.zst` or `.tar`), or a multipart upload of a balance's chunk, may instead be this upload's own leftovers, from a balance that failed before #1781, or the chunks a balance since v0.57.0 vacated there and kept, which can't be told from another upload's under the same ID. The refusal names every one, with the command that checks it, and the keys there this upload reads, to keep ([#3079](https://github.com/scttfrdmn/cargoship/issues/3079)). It says to keep each chunk too, with no command that removes it: another upload, or a dataset's compacted version, may still name one a balance vacated there (#2781), so such an upload isn't balanced while they are there. For a multipart upload of a balance's chunk, it says how to tell it is a leftover, and to leave them all if any isn't, or you can't tell. Only then does it give the command that aborts each, by its exact key and upload ID, which removes no stored object. A file under `files/` or a manifest there, or a multipart upload of one or of an upload's chunk, which no balance writes, is another upload's, and refuses it outright, even where the manifest reads a chunk, as no CargoShip manifest does. So does a multipart upload open at a key the manifest reads a chunk at, and an object or a multipart upload at any other key, or whose key or upload ID holds a control character or isn't UTF-8, which the refusal shows escaped, with no command (#3079): the refusal names the first ten of those, and gives no command that removes them. A multipart upload elsewhere counts as an object at its key does. The key it reads a chunk at is its own when S3 lists it there; otherwise each other key it may read it at (its pre-#1012 twin, or its key before #1637). `--execute` checks again, before it writes anything, any other key S3 then gives a chunk at, listing afresh where it is. A manifest rewritten by anyone who may write under the prefix can name another dataset's chunk, which balance moved into the upload and deleted, exit 0 ([#3010](https://github.com/scttfrdmn/cargoship/issues/3010)). No flag gets past it, and no upload needs a balance. To tell, it lists those roots (`s3:ListBucket`, and `s3:ListBucketMultipartUploads` for a root outside the upload's), and refuses when it can't, naming the prefixes to allow. The check can't see three things ([security](/project/security#plaintext-manifests-over-kms-encrypted-data), [#3079](https://github.com/scttfrdmn/cargoship/issues/3079)). The first is a manifest planted under the upload's ID that names exactly the chunks an upload still storing in a root outside has written there, until that upload stores anything else there. The second is something stored where a chunk is read after the check lists that root. The third is an upload root nested in the upload's own that is beside a read key only once `path.Join` cleans it, if that root appears after the plan. None of them lets it delete another upload's chunk unseen, but the rebalanced manifest can then name another dataset's files. So before `--execute`, check that the manifest is genuine: `aws s3api head-object` on it shows when it was last written, and CloudTrail's `PutObject` events for its key show who wrote it, which should be your own upload, sync or balance. Make sure nothing else writes under the upload's root while it runs, or under the bucket root's `uploads/<id>/` for an upload under the prefix `uploads`. Run `--dry-run` first. Refuses encrypted uploads, copied or moved data, chunks that must be restored before they can be read, chunks in more than one storage class, and a file to move whose stored bytes don't match the checksum its manifest records: run `verify --deep` on that version. A compacted version (one with a `.pre-compact.bak` beside its manifest, or one prune printed `Compacted upload …` for) that a release from v0.31.0 to v0.51.1 balanced may hold another version's bytes, and its original bytes are only in its own chunk, which no file names: don't run `dataset prune` on that dataset, or `delete` the version, until it is repaired; see [#1940](https://github.com/scttfrdmn/cargoship/issues/1940). Since v0.54.0 it refuses such a version itself, before it writes anything, its dry run too, as `dataset prune` and `delete` do: one with a file `verify --deep` fails until `balance --repair --execute` repairs it or marks it checked, and one with a file whose order can't be told until `--accept-unresolved` ([#2450](https://github.com/scttfrdmn/cargoship/issues/2450)). Its dry run of copied or moved data says the run would be refused, exit 1, too; before, it planned it and exited 0. So does its dry run of an encrypted upload, since v0.55.0 ([#2843](https://github.com/scttfrdmn/cargoship/issues/2843)). It also refuses, with `--repair` too, an upload read from its encrypted manifest whose content records no manifest encryption, which CargoShip never writes ([#2463](https://github.com/scttfrdmn/cargoship/issues/2463)). Prompt when deleting chunks younger than their class's minimum storage duration (`--yes` skips it). Since v0.55.0 `--execute`, `--dry-run` and `--repair` judge the upload's version chain as a read does, before they plan or write anything, and refuse one a read refuses until `--trust-plaintext-manifest` or `--trust-manifest-key`, which need `--execute`, `--dry-run` or `--repair` (exit `2` without). No flag gets past a chain that can't be read. `--execute` also refuses a chunk under a KMS key that its new chunks, written under the bucket's default encryption, wouldn't be under, and reads that default to tell, which takes `s3:GetEncryptionConfiguration`; a dry run says `--execute` would refuse ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). Pass a trust flag only once you know the manifest is genuine ([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)). See [Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle). |
| `migrate --delete-original` | The original `tar.zst` archive. | `--dry-run` | Deletes it only if every file is in the new upload at its size; otherwise keeps it and exits `1`. A delete that fails exits `1` too (since v0.54.0; it exited `0`). |
| `ghostship scuttle` | A minted writer's IAM user, access keys and CargoShip policy. With `--purge-data s3://BUCKET/BASE`, also `<BASE>/writers/<id>/` and `<BASE>/fleet/<id>/`. | none | `--purge-data` needs `--yes` and the fleet base, which can't be the bucket root or have a `.` or `..` segment. Data a signed-config agent wrote at the bucket root is reported, not deleted. Since v0.55.0 it reads the writer's IAM user (`iam:GetUser`) before it deletes anything, and without that permission exits `1` with nothing deleted. It revokes nothing of a writer whose ID differs only in case, whose IAM names would be the same, as IAM names ignore case: without `--purge-data` it refuses, and with it it warns and purges only this writer's data and config ([#2711](https://github.com/scttfrdmn/cargoship/issues/2711); [Upgrading](/start/upgrading#v0-55-0-fleet)). With `--purge-data` it refuses, deleting no data, while it can't list a rooted root of an upload under the writer's data prefix, as `scuttle` does ([#2656](https://github.com/scttfrdmn/cargoship/issues/2656)). |
| `lifecycle --template` | Objects, later, through S3: `compliance-retention` **expires every object** under the prefix after 2555 days. | `--list-templates`; `--estimate-size` (estimates the savings, writes nothing) | Merges into the bucket's rules; rules with other IDs are kept. |
| `lifecycle --remove` | CargoShip's lifecycle rules (IDs starting `cargoship-`). | none | Other rules are kept. If the current rules can't be read, nothing is written. |
| `restore --overwrite`, `download --overwrite`, `browse --overwrite`, `restore jobs download --overwrite`, `restore jobs check --overwrite`, shell `get -f` | Local files at the destination, replaced by the archived copy. | `restore --dry-run` | Without the flag, a restore that would replace a file is refused before anything is written. Each file is replaced atomically. Since v0.52.0 a job `restore --overwrite` saves records the flag, so its `restore jobs download` replaces files in the job's own directory without it, and says so, unless it passes `--skip-existing`. A download with `--output` naming another directory doesn't apply the job's flag. `restore jobs check <id> --overwrite` records the flag with a pending job, for its download. |
| `resume clean` | Local resume state. Without `--completed`, every state older than 24 hours (or `--older-than`), including that of **interrupted** uploads, whose objects then stay in S3 with nothing pointing at them. With `--completed`, only finished uploads' states, whatever their age (`--completed` with `--older-than` is refused). With an upload ID, that upload's state alone. | none | |
| `restore jobs clean` | Local records of deferred restore jobs. | none | |

- **`delete` in detail.** It refuses to delete an upload that is still needed:
  one a newer version chains through, or whose objects another upload names. It
  counts an interrupted upload by its partial manifest, since `resume` would
  finish it on those objects (since v0.52.0). It checks again after the
  confirmation prompt. `--yes` skips only the prompt.
  - `--allow-dependents` overrides the dependents refusal, and makes those
    uploads unrestorable. Since v0.52.0 they keep none of the upload's files,
    so the delete can drop files (next item). Since v0.52.0 it also says that a
    `ghostship` writer that can't read its manifests, and builds on a manifest
    cache entry written before v0.52.0, doesn't see the delete unless its
    dataset reads files from the upload. On each such writer, remove that
    entry, with the command its heartbeat note names; its next cycle uploads a
    full version as a new dataset. Otherwise it doesn't see the delete until
    the entry expires
    ([#2012](https://github.com/scttfrdmn/cargoship/issues/2012)).
  - A version that is the last of its dataset to hold some files takes them out
    of the backup (since v0.52.0): files no other version holds without it,
    and no version recorded deleted, as when a later full version (`sync
    --force`) left out the files deleted locally. A version that chains
    through it holds none of them after the delete, and nor does an entry that
    names an object the delete removes. `delete` names the files, in a dry run
    too, and again after the prompt when a version written meanwhile drops
    more. When every other version of the dataset records that its sync
    doesn't track deletes, the dataset promises that a file deleted from the
    source stays in the backup, so `delete` refuses, before and again after the
    prompt, and exits `1`, as `dataset prune` refuses the same loss. The
    refusal names the files and, when the version is the dataset's oldest, the
    `dataset prune --keep-last` that removes it alone. `--allow-dropping-files`
    deletes it anyway. A version written before v0.52.0 records neither, so
    `delete` only names the files. Under `--allow-unreadable`, when the
    version's chain runs through a manifest that can't be read, `delete` says
    which files it drops can't be told. When another version's chain does,
    `delete` counts that version as holding none of the files, and names it.
  - `--allow-unreadable` overrides the refusal when a manifest under the prefix
    can't be read. Since v0.52.0 it also deletes an interrupted upload whose own
    partial manifest can't be read: every object under its `uploads/<id>/`,
    except one another upload names. Until then such an upload stops every
    `dataset prune` under the prefix, and the refusal names this command.
  - `--allow-relocated` deletes only the copy of an upload that was copied or
    moved from another prefix.
  - A failed listing has no override.
  - `--force`, before v0.44.0 a way past the guards and then a deprecated alias
    for `--yes`, is gone since v0.58.0: passing it is an unknown flag, exit `2`.
- **Objects the manifest doesn't name.** `delete` also removes every other object
  under the upload's own `uploads/<id>/`, such as a partial manifest whose delete
  failed or the chunks of an interrupted run. It counts them as `Not in manifest`.
  An object there that another upload's manifest names is that upload's data, so
  `delete` never removes it. It lists that object as `Kept`, with the upload that
  names it. Releases before v0.51.0 deleted only the keys the manifest names.
- <a id="copies-under-the-cleaned-prefix"></a>**Copies under the cleaned
  prefix.** Under a prefix with an interior `//`, or a `.` or `..` segment
  (`s3://b/x//y`), a v0.52.0 resume of a direct upload stopped by an earlier
  release can keep objects under the prefix with those collapsed
  (`x/y/uploads/<id>/files/`). `delete` and `dataset prune` remove the copies of
  the upload's files there, except a copy in an upload root below the upload's
  own, which may be another upload's, and, for a prune, a copy a version it
  keeps reads. They keep the rest: anything that is no copy of a file the
  manifest records. What they keep stays billed, and nothing names it once the
  upload's manifest is deleted. With a budget store, the upload's entry stays
  open on the copies they keep, and on what else a resume's sweep keeps and
  books there: an object in an upload root below the upload's own that holds no
  manifest, and one that is neither a file the manifest records nor a copy of
  one. Of what the manifest doesn't record there, an object in an upload root
  that holds a manifest, a copy included, is that upload's, and one with a `.`
  or `..` segment in its key is none a sweep keeps, so neither of those is
  counted ([#2165](https://github.com/scttfrdmn/cargoship/issues/2165)). The
  command names what the entry stays open on, and, when that is more than
  copies, what else the upload's root there, `x/y/uploads/<id>/`, holds that it
  doesn't count ([#2163](https://github.com/scttfrdmn/cargoship/issues/2163)).
  Remove them once you know they are no other upload's: `budget reconcile
  --apply` closes the entry once nothing is left in that root. A `scuttle` of
  `x//y` deletes nothing there, and the entry stays open on what the resume kept
  there the same way, so scuttle that root, as `scuttle` says, and reconcile.
  Since v0.55.0 `delete` counts that root whole instead, wherever the upload
  may have stored there: where the manifest it reads records files of it
  there, or copies a resume kept of them, or where its listing of that root,
  before it asks, finds objects there. That holds on every path: an upload's
  with a final manifest, an interrupted one's, and one with no manifest,
  whatever the manifest records there. Anyone who may
  write under the prefix can put a manifest in place of a direct upload's: a
  chunked one records no file there, and a direct one may record one of
  many. Before, `delete` looked there only for what that manifest records:
  it deleted the manifest and said `Deletion complete!`, while the rest
  stayed billed, and the budget store closed the upload's entry whole. Now
  it lists the root once it knows what it deletes, keeps what it doesn't
  take, and names it as `Not deleted:`, before it asks and in its summary,
  since no manifest names it once the upload's is deleted. It may be another
  upload's, so `delete` doesn't say to remove it. With a budget store, the
  record lists the root itself, before the deletion and after it, and the
  entry stays open on every object there: in `files/` and outside it, where
  v0.31.0 to v0.43.x stored the files, one stored while `delete` runs too,
  and whatever manifest the root, or an upload root below it, holds. No
  manifest there, however it reads, counts as proof that they are another
  upload's, so the exceptions above don't apply there, for `delete` or,
  since v0.55.0, `dataset prune` (below). Where the
  root genuinely holds another copy of the upload, the entry counts its
  objects too, and books high until they're gone. A `budget reconcile` that
  lists `x/y` may still close the entry by a manifest's name there
  ([#2801](https://github.com/scttfrdmn/cargoship/issues/2801)). Where the
  root holds an object named like a manifest of the upload stored at `x/y`,
  `delete` says that they may be that upload's. With a budget store, it names
  the `budget reconcile --location s3://b/x/y --apply` that judges them there
  and the `budget entry close` that closes the entry by hand. Until either
  runs, both the upload's entry and one opened for it at `x/y` may bill them
  (see [Budgets](/guides/cost/budgets)). When S3 denies `delete`'s listing
  of a root whose files or copies the manifest records, it says so (`Not
  looked at:`) and goes on, and so it does when that listing fails any
  other way, as on a 503, a throttle or a timeout, whatever the manifest
  records there. When S3 denies the record's own, the budget
  store doesn't record the deletion, and the upload's entries stay open
  until `budget reconcile --apply` can list that root
  ([#2688](https://github.com/scttfrdmn/cargoship/issues/2688)). For any
  other upload, a chunked one of today among them, `delete` says nothing of
  that root, and the budget store records the delete as v0.54.0 did, so a
  role whose `s3:ListBucket` covers only `x//y/*` has the close recorded.
  Where such a role is denied the listing and the manifest records nothing
  there, what the root holds isn't counted, and the entry closes whole.
  Allow `s3:ListBucket` on `x/y/uploads/` to have it counted. An object
  stored in a root that was empty when `delete` listed it isn't counted
  either ([#2816](https://github.com/scttfrdmn/cargoship/issues/2816)).
  Since v0.55.0 `dataset prune` counts the root there of each version it
  removes the same way, wherever the version may have stored there, and
  names what it leaves there as `Not deleted:`, before it asks and in a dry
  run ([#2783](https://github.com/scttfrdmn/cargoship/issues/2783),
  [#2832](https://github.com/scttfrdmn/cargoship/issues/2832)). Before, its
  budget store record counted only what the version's manifest binds there,
  so a chunked manifest over a direct version's, a direct one recording one
  of its files, or an object stored there once prune had planned closed the
  entry whole while the rest stays billed. An object there that a version
  prune keeps reads or another manifest names, or the copy a resume kept of
  one, isn't named as `Not deleted:`. It is counted on a `Still named:`
  line, by the uploads that name it, and counts on the pruned version's
  entry. Before, that entry counted only those the version's manifest
  recorded. Where an
  upload root below the version's there holds another upload's manifest,
  what that root holds now counts on the pruned version's entry too, which
  errs high. Once you know it is the other upload's, close the entry by hand
  with `budget entry close`, as a `budget reconcile` keeps it open while the
  root holds any object (see [Budgets](/guides/cost/budgets)).
- **Open multipart uploads are aborted** (since v0.52.0). A run that stopped
  while storing a chunk leaves its multipart upload open under `uploads/<id>/`,
  and S3 bills its parts until it is aborted. `delete` aborts every one there
  that has received no part for 15 minutes, for a complete, interrupted or
  manifest-less upload alike, and counts them (`Incomplete:` in the plan,
  `Aborted:` in the summary). One that received a part more recently is a run
  still storing a chunk, so `delete` refuses. Releases before v0.52.0 left them
  open and reported success.
- **Incomplete deletes are reported.** If S3 refuses any key (Object Lock, a
  bucket policy, a missing permission), `delete` and `scuttle` say the deletion
  is **incomplete**, list the keys, and exit `1`. `delete` aborts an upload's
  open multipart uploads first, and stops with nothing deleted (exit `1`) when S3
  refuses an abort. It then removes the data objects before the manifest, and
  keeps the manifest when any of them failed, so running the same `delete` again
  retries the rest.
- **Nothing deleted exits `1`** (since v0.51.0). A declined `delete`, `scuttle`
  or `dataset prune` prompt deletes nothing and exits `1`, as a declined
  `upload --auto-tier` prompt does. So does a `delete --dry-run` that reports
  the delete would be refused, so a script's dry run catches what the real
  delete would refuse. Each used to exit `0`.
- **`ghostship scuttle --purge-data` and `<BASE>/fleet/<id>/`.** There it deletes
  only `config.yaml` and `config.yaml.sig`, the two objects the fleet keeps under a
  writer's control prefix. It names anything else it finds there and leaves it, such
  as a fleet nested at the base `<BASE>/fleet/<id>`, which `ghostship` refuses since
  [#1610](https://github.com/scttfrdmn/cargoship/issues/1610). Earlier releases
  deleted all of `<BASE>/fleet/<id>/`. When any object under the writer's data
  prefix, `<BASE>/writers/<id>/`, is under a `writers/` or `fleet/` directory there,
  at any depth, the purge is refused before anything is changed, the IAM identity
  included. It exits `1` and names up to 10 of them
  ([#1699](https://github.com/scttfrdmn/cargoship/issues/1699)). They may be a
  fleet nested at a base under that prefix (refused since
  [#1424](https://github.com/scttfrdmn/cargoship/issues/1424)), which earlier
  releases deleted.
- <a id="scuttle-and-rooted-roots"></a>**`scuttle` and rooted roots.** A release before v0.44.0 kept the slash after the bucket. It stored an upload to
  `s3://b//p` under `/p/uploads/<id>/`, its sync of `s3://b//p/` under
  `/p//uploads/<id>/`, and a direct upload's files for `s3://b//x//y` under
  `/x/y/uploads/<id>/`. A v0.44.0 – v0.51.x resume of one stored its manifest under
  the prefix (`p/uploads/<id>/`) and left data in that root, which isn't under the
  prefix. While such a root holds objects, scuttle refuses, in a dry run too, and
  deletes nothing. It names the root, the objects there and what to run first
  ([#2143](https://github.com/scttfrdmn/cargoship/issues/2143),
  [#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). That is
  `cargoship delete s3://b/p/uploads/<id>`, which deletes them too and records that in
  the budget store, when the upload's manifest is its own (not one copied or moved from
  another upload ID) and records `/p`, and the root is one S3 listed and the delete
  deletes: `/p/uploads/<id>/` for `/p`, `/p//uploads/<id>/` for `/p/`, and
  `/x//y/uploads/<id>/` and `/x/y/uploads/<id>/` for `/x//y`. Otherwise, for a root S3
  listed, it is the scuttle of the root, which records nothing until the scuttle of the
  prefix closes the upload's entry. An upload is judged
  by the manifest restore reads, an encrypted one decrypted with your own KMS access, or
  by an interrupted upload's partial manifest, and one copied or moved from another
  upload ID by the prefix and keys it records. When that can't be read, scuttle refuses
  while such a root holds objects or its listing fails, and names the grant that would
  tell: `s3:ListBucket` on `/p/uploads/`, or `kms:Decrypt` on the manifest's key when KMS
  refused the decrypt. Since v0.55.0 a root whose listing S3 denies refuses the scuttle
  whatever the upload's manifest records, and so does an upload's root under the prefix
  with its `//` or `.` or `..` collapsed (`x/y/uploads/<id>/` for `x//y`). For such a
  root, the way forward is the grant, after which the scuttle of the prefix lists the root
  and judges each object there; since v0.55.0 it no longer names the scuttle of the root,
  which, run after the grant, deleted every object there unjudged
  ([#2780](https://github.com/scttfrdmn/cargoship/issues/2780)). A listed root
  that holds objects refuses it too when the upload's manifest, plaintext or encrypted,
  records `p`. Since v0.55.0 that is any object, not only chunks and `files/`: a direct
  upload from v0.31.0 to v0.43.x stored its files at `uploads/<id>/<path>`, not under
  `files/`, so an object such as `/p/uploads/<id>/a.txt` may be one of the upload's
  ([#2696](https://github.com/scttfrdmn/cargoship/issues/2696)). Before, such an object
  was taken for another tool's, and the scuttle deleted the upload's manifest and closed
  its entry while the file stayed billed. When what is held there includes a manifest
  that can't be read as one that records the upload's own ID (an encrypted one that
  doesn't decrypt as the upload's, or one that records another upload ID, such as another
  upload's partial manifest or a prune's backup of its manifest), or an object that is neither a chunk nor under `files/`, or
  when the listing of the root fails, on its first page or a later one, the refusal names
  no command that deletes anything there: an object there may be another upload's or
  another tool's, and a scuttle of the root deletes every object in it. Find out whose
  each object is, move each that isn't the upload's out of the root to a prefix where no
  upload is stored, remove the upload's own, and scuttle again. A manifest there that
  records the upload's own ID, such as the partial manifest an interrupted upload before
  v0.44.0 stored there, is the upload's. Since v0.55.0 an encrypted one there is
  decrypted with your own KMS access, bound to the upload's ID, and is the upload's when
  it decrypts ([#2780](https://github.com/scttfrdmn/cargoship/issues/2780)); where KMS
  denies the decrypt, the refusal names `kms:Decrypt` on its key, after which the scuttle
  tells. It doesn't refuse
  when every object there is named by another upload's final manifest
  (`manifest.json` or `manifest.json.gz`) in the root that can be read and records
  the rooted prefix whose root it is: `/p` in `/p/uploads/<id>/`, or `/x/y` in
  `/x/y/uploads/<id>/` under `x//y`. Such a manifest names its objects as a copy
  stored there is read, its keys moved to the root's upload ID. Since v0.55.0 an
  object it doesn't name still refuses the scuttle, and the refusal names that
  manifest and those objects
  ([#2713](https://github.com/scttfrdmn/cargoship/issues/2713)): before, such a
  manifest cleared the whole root, so one that named nothing let the scuttle close
  the upload's entry and delete its manifest, which left its objects billed with
  nothing naming them. An upload names its objects predictably (`shard-0/chunk-0.tar.zst`),
  so a name alone shows nothing either. The manifest has to record each object at the
  size the listing shows: a chunk at the size its entry records (for a copy of an upload
  before format 2.1, or a chunk with no checksum or frame index, that is the size it
  records, which nothing shows its writer wrote), or a direct upload's file at its size,
  and at the ETag the listing shows if the manifest records one. The scuttle judges by the listing alone and reads no object, so a dry run
  costs no transfer, and an object in GLACIER or one you may not read is judged as any
  other. Someone who may only store objects under `p` can't give that evidence. Anyone
  who may also list the objects, HEAD or GET them (either answers an object's size), or
  who knows their sizes some other way, can give it, leaving the ETag out, and so clear
  the root. So since v0.55.0 a root such a manifest clears is no trust decision
  ([#2755](https://github.com/scttfrdmn/cargoship/issues/2755)). The scuttle doesn't
  refuse and doesn't delete the objects there. It deletes the upload's manifest under `p`,
  as it means to, and lists the objects it left in the root as `Not deleted`, with no
  command that deletes them. With a budget store, its record counts them on the upload's
  entries, which stay open on them until they are gone. That books high if they are the
  other upload's, never low. Before, the record closed the entries, which left the
  upload's objects billed with nothing naming them. Check whose they are before you
  remove any: the other upload's manifest may be genuine. For a
  root such a manifest doesn't clear, the refusal names each object it holds and why: the manifest doesn't name it,
  records another size or ETag, or records no size of a chunk. It gives no command
  that deletes anything there. A scuttle of the root would delete the other upload's
  manifest and copy too, and an object can be that copy's even when its ETag differs from
  the one the manifest records, since a copy or SSE-KMS gives the same bytes a new ETag.
  Instead, the refusal tells you to check whose the objects are. If the manifest isn't a genuine
  upload's, delete it and scuttle again. If it is, move that upload's copy (its manifest
  and every object it names) out of the root first, to a prefix where no upload is
  stored, and scuttle again. List that prefix first to check that it's empty: the
  refusal names no prefix to move it to, since the upload ID a manifest records is
  anyone's to write, and the root of the upload it names may hold that upload. The
  refusal quotes each ID, and a manifest whose ID no upload can have (empty, `.`, or
  with `/`, `\` or `..` in it) isn't a genuine upload's: it shows none of the objects
  its own, and the refusal says to delete it. A manifest there that records the upload's
  own ID shows the objects its own, and a partial manifest or a prune's backup there
  shows nothing.
  Anyone who may store objects under `p` can store a manifest again that records `p`
  ([#2656](https://github.com/scttfrdmn/cargoship/issues/2656)).

::: warning Versioned and Object Lock buckets
CargoShip deletes the current version of each key only. On a bucket with S3
Versioning, `delete`, `scuttle` and `dataset prune` add delete markers: the
earlier versions remain, and are billed, until a lifecycle rule or you remove
them. Object Lock keeps locked versions regardless.
:::

See [Clean up](/start/cleanup) for the recommended workflow.

::: tip Generated reference
Flag tables below are generated from the CLI and kept in sync by a drift check.
:::

The flags of `dataset prune` and `balance` are on the
[inspection page](/reference/commands/inspect), and those of `ghostship scuttle` on
the [uploading page](/reference/commands/upload#fleet-ghostship).

[[toc]]

<!-- @include: ../../gen/cli/cargoship_delete.md -->

<!-- @include: ../../gen/cli/cargoship_scuttle.md -->
