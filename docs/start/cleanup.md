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

Since v0.56.0 it refuses (exit `1`, in a `--dry-run` too) and deletes nothing
when another upload may be stored inside the upload's root, at a prefix such as
`archives/uploads/<id>/inner`, whose own root is
`archives/uploads/<id>/inner/uploads/<other-id>/`
([#2877](https://github.com/scttfrdmn/cargoship/issues/2877)). It refuses when
something it would delete, or a multipart upload it would abort, is in such a
root, or beside it under that prefix (unless that prefix is the upload's own
root), and the root holds what CargoShip writes in an upload's root: an object
named like a manifest (`manifest.json.gz`, a partial manifest or a backup), a
chunk under `shard-N/`, a file under `files/`, or a multipart upload. A direct
upload stores its files under `files/` before it saves its first manifest, and
a `sync --writer-id` run saves none until it is done, so such a file is the only
mark of one still running
([#2964](https://github.com/scttfrdmn/cargoship/issues/2964)). It doesn't
matter what names that file, as a planted manifest can name each one, unless
the root is in the upload's own `files/`, where a tree of its own may hold
`uploads/<x>/files/` and its manifest names what is there. The root and the
prefix beside it are matched with their `//`, `.` or `..` collapsed too, since a
direct upload before v0.52.0 to a prefix such as `x//y` stored its files under
`x/y`. The refusal names each root, the first ten, with the commands that check
what it holds ([#2982](https://github.com/scttfrdmn/cargoship/issues/2982)).
`cargoship list` reads only a final manifest, so it fails, as with `NoSuchKey`,
on an upload that is still running or was interrupted: one with only its files
under `files/`, or only a partial manifest. A root it can't read may still hold
such an upload. `aws s3 ls --recursive s3://<bucket>/<root>` lists the objects the
root holds and when each was written, but not a multipart upload that hasn't
completed, as a running upload's chunk or large file is until it is stored, so a
root that holds only that looks empty to it:
`aws s3api list-multipart-uploads --bucket <bucket> --prefix <root>` lists those.
CloudTrail's `PutObject` and `CreateMultipartUpload` events say who wrote them.
If anything there is recent, an object or a multipart upload, an upload may still
be storing there: wait, and check again before you pass `--allow-nested-uploads`. A direct upload of a
tree that holds such a file itself, as a web site's `uploads/x/manifest.json`,
is refused too, and the refusal says how to check who wrote it
(`aws s3api head-object`, or CloudTrail). So is an interrupted direct upload of
a tree that holds `uploads/<x>/files/`, if it stored a file there after its last
partial manifest: nothing tells that file from another upload's that saved no
manifest yet, and the refusal says it may be the upload's own, and how to check.
Once you are sure,
`--allow-nested-uploads` deletes as releases before v0.56.0 did, which took such
an inner upload whole and exited `0`, and names each root. It reads each
manifest there first, and doesn't delete past one a later release wrote, nor,
without `--allow-unreadable`, one it can't read, nor past a root it can't
list ([#3166](https://github.com/scttfrdmn/cargoship/issues/3166)). The inner upload's
budget entries close with it only in a budget store here that records them at
that location; run `cargoship budget reconcile` with any other store that tracks
it.

`delete` is scoped to one upload: it won't touch other uploads in the same bucket, unless you pass
`--allow-nested-uploads`, which deletes an upload stored inside the deleted one's root (above). It refuses, before and
again after the prompt, when something still needs the upload: a newer version of a
`sync` dataset that chains through it, another upload that reuses its objects, or a
manifest under the prefix it can't read (so it can't rule out a dependent). Since
v0.52.0 an interrupted upload counts too, by its partial manifest: `resume` would
finish it on the objects the delete removes, so resume it, or delete it, first. The
error names the upload that blocks it. `--allow-dependents` and `--allow-unreadable`
override those two checks, and leave whatever depended on the upload unrestorable.

Since v0.55.0 `delete` deletes only what it can show is the upload's, since
anyone who may write under the prefix can store a manifest that names any object
in the bucket ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653)). In a
`--dry-run` too, it refuses, exit `1`, with nothing deleted:

- a manifest that `restore` would refuse, such as a plaintext manifest stored
  outside its data's KMS key, until `--trust-plaintext-manifest` or
  `--trust-manifest-key`;
- a manifest that names objects outside the upload's own `uploads/<id>/` and in
  no upload root, as a direct upload before v0.31.0 stored its files, until
  `--allow-outside-objects`. With this flag or without it, it never deletes
  another upload's objects (only `--allow-nested-uploads` does, for an upload
  stored inside this one's root, above): one in another upload's root that
  only this manifest names refuses the delete too, until
  `--allow-outside-objects`, which leaves it in place and deletes the rest.

The error names each object. Before you pass a flag, find out who wrote the
manifest: check CloudTrail's data events against your own record of the upload
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
Then run the delete with `--dry-run` and the flag, read what it would take, and
run it again without `--dry-run`. See
[Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle).

Since v0.52.0 `delete` also says when the upload is the last version of its
dataset to hold some files, as when a later `sync --force` left out the files
deleted locally: the delete takes them out of the backup. It names them, in a
`--dry-run` too. A version that chains through the upload, which
`--allow-dependents` leaves unrestorable, holds none of them. When every other
version records that its writer doesn't track deletes (an upload, or a sync
without `--track-deletes`), which promises that a file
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
Under a cost budget or volume quota, the interrupted run's budget reservation
stays after the delete, counted for 7 days: once a second `--dry-run` of the
same URL says `nothing else is stored under its uploads/<id>/`, after a first
that listed the upload's objects, `cargoship budget release <id>` removes it
([Uploads in flight](/guides/cost/budgets#uploads-in-flight)).

Since v0.52.0 `delete` also aborts the multipart uploads a stopped run left open
under the upload's `uploads/<id>/`, whose parts S3 bills until then, and counts
them as `Aborted`. It refuses while one of them received a part in the last 15
minutes. The aborts come before any object is deleted, so if S3 refuses one,
`delete` stops with nothing deleted and exits `1`. That takes
`s3:ListBucketMultipartUploads`, `s3:ListMultipartUploadParts` and
`s3:AbortMultipartUpload`, which the [minimal IAM policy](/start/aws-setup#minimal-iam-policy)
grants. Since v0.58.0 `delete` reads and deletes nothing under
`/PREFIX/uploads/`, `/PREFIX//uploads/` or `PREFIX//uploads/`, where a
release before v0.58.0 stored some uploads, but lists one key in each, and
refuses, exit `1` with nothing deleted, while one holds an object or S3
denies that listing; `--allow-unreadable` leaves a tree S3 denies unchecked,
and says so ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167),
[Layouts no release reads since
v0.58.0](/reference/format/archive-layout#layouts-no-release-reads-since-v0-58-0)).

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

A release before v0.44.0 stored some uploads in a
[rooted root](/reference/glossary#rooted-root), outside the prefix:
`/p/uploads/<id>/` for `s3://b//p`. Since v0.58.0 scuttle deletes nothing
there, and while such a root, or `p//uploads/`, holds an object, or S3 denies
the listing of one key there, a scuttle of `p` refuses, exit `1`, with
nothing deleted ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)).
The format floor refuses what such a release wrote, so none of it restores
with this release: restore it with that release's signed binary and upload
it again, then remove it with that release's `cargoship delete`.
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
