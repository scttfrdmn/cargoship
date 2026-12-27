---
prev:
  text: Keep it current
  link: /start/keep-it-current
---

# Clean up

If your first upload was just a test, here's how to remove it — safely.

## Preview first

`delete` supports `--dry-run`, which lists every object it would remove without
touching anything:

```bash
cargoship delete s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 --dry-run
```

## Delete one upload

```bash
cargoship delete s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718
```

The flag form names the same upload:
`cargoship delete --bucket my-bucket --prefix archives --upload-id 20260721-a1b2c3d4e5f60718`.

This removes the chunks (or, for a small upload, the per-file objects) and the
manifest of that one upload ID, after a confirmation prompt. It also removes
everything else under that upload's own `uploads/<id>/` that its manifest doesn't
name, such as a leftover partial manifest or the chunks of an interrupted run.
The one exception is an object another upload's manifest names: that object is
the other upload's data, so `delete` keeps it and lists it as `Kept`.

Since v0.56.0 it also keeps another upload stored inside the upload's root, at
a prefix such as `archives/uploads/<id>/inner`, whose own root is
`archives/uploads/<id>/inner/uploads/<other-id>/`
([#2877](https://github.com/scttfrdmn/cargoship/issues/2877)). It keeps every
object in such a root that holds an object named like a manifest
(`manifest.json.gz`, say), every object in any such root that the deleted
upload's manifest doesn't name (or names, when it isn't a direct upload), and
whatever that inner upload's manifest names, whatever upload ID it records.
It leaves a stale multipart upload in such a root open by the same rule, and
prints the `aws s3api abort-multipart-upload` command for each, since S3 bills
its parts until it is aborted. It lists them as `Not deleted` and `Not
aborted`, with each root. If that inner manifest can't be read, because S3,
KMS or the network refuses it, a newer cargoship wrote it, or it doesn't
parse, it refuses (exit `1`, in a `--dry-run` too) unless
`--allow-unreadable`. A plain `manifest.json` alone in its root that doesn't
parse as a manifest, such as a web app's in a directory named `uploads`,
refuses nothing, and is kept with the files beside it. Check those, and
remove them by hand. Just before it deletes, `delete` lists the upload's roots
again, so an inner upload whose manifest was stored while it waited for you is
kept too. Releases before v0.56.0 deleted such an inner upload whole and
exited `0`.

`delete` is scoped to one upload: it won't touch other uploads in the same bucket. It refuses, before and
again after the prompt, when something still needs the upload: a newer version of a
`sync` dataset that chains through it, another upload that reuses its objects, or a
manifest under the prefix it can't read (so it can't rule out a dependent). Since
v0.52.0 an interrupted upload counts too, by its partial manifest: `resume` would
finish it on the objects the delete removes, so resume it, or delete it, first. The
error names the upload that blocks it. `--allow-dependents` and `--allow-unreadable`
override those two checks, and leave whatever depended on the upload unrestorable.

Since v0.52.0 `delete` also says when the upload is the last version of its
dataset to hold some files, as when a later `sync --force` left out the files
deleted locally: the delete takes them out of the backup. It names them, in a
`--dry-run` too. A version that chains through the upload, which
`--allow-dependents` leaves unrestorable, holds none of them. When every other
version records that its sync doesn't track deletes, which promises that a file
deleted from the source stays in the backup, `delete` refuses, before and again
after the prompt, and exits `1`. Restore the files from the upload first if they
matter; `--allow-dropping-files` deletes it anyway. `--allow-dependents` doesn't
override this refusal: when the dataset's syncs don't track deletes, a delete
with `--allow-dependents` also needs `--allow-dropping-files`, since the
dependents it leaves unrestorable keep none of the files.

Since v0.51.0 an interrupted upload, which has only a partial manifest, is
deleted the same way, unless its partial manifest, or since v0.52.0 anything
else under it, was written in the last 5 minutes, when the upload may still be
running. So is a run that left objects and
no manifest at all, unless something under it was written in the last 15
minutes. See
[Deleting an interrupted upload](/guides/resuming#deleting-an-interrupted-upload).

Since v0.52.0 `delete` also aborts the multipart uploads a stopped run left open
under the upload's `uploads/<id>/`, whose parts S3 bills until then, and counts
them as `Aborted`. It refuses while one of them received a part in the last 15
minutes. The aborts come before any object is deleted, so if S3 refuses one,
`delete` stops with nothing deleted and exits `1`. That takes
`s3:ListBucketMultipartUploads`, `s3:ListMultipartUploadParts` and
`s3:AbortMultipartUpload`, which the [minimal IAM policy](/start/aws-setup#minimal-iam-policy)
grants. Since v0.54.0 `delete` also lists where older releases stored some
uploads, `/PREFIX/uploads/` and `/PREFIX//uploads/`, so it can refuse a role
scoped to `PREFIX/*`, deleting nothing. The "Least privilege" tip under the
[minimal IAM policy](/start/aws-setup#minimal-iam-policy) lists the grants to
add.

Under a prefix with an interior `//`, or a `.` or `..` segment (`s3://b/x//y`), a
resume can keep objects under the [cleaned prefix](/reference/glossary#cleaned-prefix),
and `delete`, `dataset prune` and `scuttle` leave some of them stored and billed:
see [Copies under the cleaned prefix](/reference/commands/destructive#copies-under-the-cleaned-prefix).

An upload under a fleet writer's prefix, `writers/<id>/`, may be the version that
writer's next cycle builds on. When the writer's heartbeat there checked in within the
last 2 hours (`fleet monitor`'s default threshold), or within twice its cycle when its
heartbeat reports a longer one (since v0.52.0), and names the upload as the newest
version of one of its sources, `delete` warns, in a dry run too, and names the writer
and the source. The warning doesn't stop the delete: stop the writer first. A writer
that keeps running sees the upload is gone at its next cycle and doesn't build on it;
one that can't read its manifests uploads the source again in full
([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)). Heartbeats from agents
before v0.51.0 don't name the upload, so they give no warning.

::: warning Versioned buckets keep the data
On a bucket with S3 Versioning (or Object Lock), `delete` and `scuttle` only add
delete markers. The old versions stay, and are billed, until a lifecycle rule or
you remove them. `scuttle` doesn't abort multipart uploads; see
[Orphaned multipart uploads](/reference/recovery#orphaned-s3-multipart-uploads) for
finding and aborting those.
:::

::: danger scuttle deletes everything under the prefix
[`cargoship scuttle`](/reference/commands/destructive) deletes **every object**
under `--prefix`, or in the whole bucket when you give no prefix, including data
CargoShip didn't write. It isn't limited to one upload, or to CargoShip's objects.
An empty `--prefix` (`--prefix ""`, or a script's `--prefix "$DATASET"` with the
variable unset) exits `2` and deletes nothing: to scuttle the whole bucket, leave
`--prefix` off.
It asks you to type the bucket name, then `SCUTTLE`, then `yes`, and `--force` skips all three. Always
run it with `--dry-run` first and read the list.

It deletes nothing outside the prefix. A direct upload before v0.52.0 to a prefix
with an interior `//`, or a `.` or `..` segment (`s3://b/x//y`), stored its files
under the prefix with those collapsed (`x/y/uploads/<id>/files/`). Scuttle leaves
them, and says so before it asks, naming each upload's root there and the scuttle
of that root that deletes it
([#2135](https://github.com/scttfrdmn/cargoship/issues/2135)). Run that scuttle
first: the upload's manifest under the prefix is what names those files, and once
scuttle deletes it, nothing does. The same goes for what a v0.52.0 resume of such
an upload kept there, the copies of its files and the objects its sweep keeps: with
a budget store, the upload's entry stays open on them
([#2165](https://github.com/scttfrdmn/cargoship/issues/2165)). Since v0.55.0 every
object left in that root counts on the upload's entry, in `files/` or not, whatever
manifest is there or the upload's manifest records, since an object's name is no
proof of whose it is ([#2799](https://github.com/scttfrdmn/cargoship/issues/2799)).
Before, a root that held an object named like a manifest of the upload stored at
`x/y` was taken for that upload's and left out, and the files the v0.31.0 – v0.43.x
layout stored directly in the root, outside `files/`, counted as nothing left, so the
scuttle closed the entry whole while they stayed billed. Such a root is named now
with no command that deletes it, as its objects may be the other upload's, and the
entry stays open on them until they are gone, which errs high where they are another
upload's. If they are a copy of the upload, `cargoship budget reconcile --location
s3://b/x/y --apply` finds it there, keeps the entry open, and names the run with
`--adopt` that closes it and opens one for the copy, as S3 bills a move. Where an open
entry of the upload at `s3://b/x/y` counts the copy already, as one `--adopt` opened
there does, both entries bill it until that reconcile closes the swept upload's entry
as `gone`, or until you close it by hand with `cargoship budget entry close`.

A release before v0.44.0 kept the slash after the bucket. It stored an upload to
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
:::

Other commands also remove data. `dataset prune`, `balance --execute` and
`migrate --delete-original` support `--dry-run`. These don't, so check their target
before you run them:

- `ghostship scuttle --purge-data s3://BUCKET/BASE` deletes a fleet writer's
  config and the data under the fleet base. Data an agent wrote from a signed
  config, at `writers/<id>/` in the bucket root, is only reported, not deleted:
  every fleet with that writer name shares it. Delete it with
  `cargoship scuttle --bucket BUCKET --prefix writers/<id>` once you've checked no
  other fleet uses the name. Like scuttle, the purge refuses while an upload under
  the writer's data prefix has data in a root outside it, as above
  ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)).
- `lifecycle --template compliance-retention` adds an expiration rule that deletes
  everything under the prefix after 7 years, and `lifecycle --remove` deletes
  CargoShip's lifecycle rules.
- `resume clean` deletes local resume state, including that of interrupted uploads
  you might still want to resume.
- `restore --overwrite` replaces local files.

::: info What deleting does to a budget
With a budget store, `delete`, `dataset prune`, `scuttle` and
`ghostship scuttle --purge-data` close the deleted data's entries in the
[accrual ledger](/guides/cost/budgets#deleting-data-closes-its-entries) and
print a `Budget store:` line. Deleted data stops accruing in a cost budget's
[window](/guides/cost/budgets#budget-windows). Data deleted before its storage
class's minimum storage duration (30 days for STANDARD_IA and ONEZONE_IA, 90
for GLACIER_IR and GLACIER, 180 for DEEP_ARCHIVE) books the rest of that
minimum as an early deletion, as S3 bills it. So deleting young GLACIER or
DEEP_ARCHIVE data can make the window's total go *up*.

Deleting doesn't lower the volume quota, or the recorded spend that the
`cost` reports and `budget status`'s totals give: they count every upload
recorded. Once a budget store exists (after your first `budget set`), every
upload counts toward the global ceiling, with or without `--project`, test
uploads included. See
[Recorded spend is wrong](/reference/recovery#recorded-spend-is-wrong).
:::

## Automation

For scripted teardown, `delete --yes` skips the confirmation prompt. It overrides
none of the checks above, so it still refuses to strand another upload. Only use it
when you're certain of the target: prefer running a `--dry-run` in the same script
and reviewing its output before the real run. `delete` exits non-zero if any object
couldn't be deleted. A `--dry-run` that reports the delete would be refused exits
`1` too, and so does a declined prompt, since nothing was deleted (since v0.51.0;
both used to exit `0`).

## You're done with the basics

You've uploaded, verified, restored, and cleaned up. From here:

- Pick a [use-case tutorial](/tutorials/) for your kind of data.
- Read [Uploading data](/guides/uploading) for the full set of upload options.
- Set up [budgets and cost tracking](/guides/cost/budgets) before archiving at scale.
