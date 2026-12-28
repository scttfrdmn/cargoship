# Lifecycle & storage classes

`cargoship lifecycle` manages S3 lifecycle policies so objects transition to
cheaper storage classes automatically over time. Rather than hand-writing JSON,
you apply one of CargoShip's predefined policy templates tuned for common
archival patterns, or import and export your own. The full flag list lives in the
[command reference](/reference/commands/cost).

```bash
cargoship lifecycle --bucket BUCKET --prefix PREFIX --template TEMPLATE_ID
```

## Predefined templates

List the built-in templates and what each one does:

```bash
cargoship lifecycle --list-templates
```

CargoShip ships four templates. Each one applies to the prefix you upload to,
which you pass with `--prefix`:

| Template | Chunk transitions | Expiration | Stated savings |
|----------|-------------------|------------|----------------|
| `archive-optimization` | Standard-IA at 30d → Glacier at 90d → Deep Archive at 365d | none | ~60% |
| `intelligent-tiering` | Intelligent-Tiering immediately (day 0) | none | ~25% |
| `compliance-retention` | Standard-IA at 30d → Glacier at 90d → Deep Archive at 365d | **deletes every object under the prefix at 2,555d (7 years)** | ~65% |
| `fast-access` | Standard-IA at 90d → Glacier at 365d | none | ~30% |

The savings figures are fixed numbers from each template's definition, as
`--list-templates` prints them, not measurements; what you save depends on how
long the data stays and how often it is read. For a figure computed for your data
size, use `--estimate-size` (below). The two can differ widely: for 100 GB,
`intelligent-tiering`'s computed saving is about 0% (slightly below, by its
monitoring fee), against its stated ~25%, because the estimate prices
Intelligent-Tiering at its frequent-access tier, which costs what Standard does.
That is the most it costs: objects S3 moves to its colder tiers cost less.

- **archive-optimization**: aggressive cost reduction for long-term archival
  data you rarely read.
- **intelligent-tiering**: hands-off. S3 moves objects between access tiers
  automatically based on usage.
- **compliance-retention**: the archive-optimization ladder plus a hard 7-year
  expiration for regulatory retention.
- **fast-access**: keeps data in warmer classes longer for datasets that still
  need quick retrieval.

All four also abort incomplete multipart uploads under the prefix (after 1–7
days depending on the template), so orphaned parts don't keep accruing charges.

### What moves, and what stays

Only archive **chunks** are transitioned. A transition rule matches objects
under the prefix that carry the object tag `cargoship-object=chunk`.

**Manifests** (`uploads/<id>/manifest.json.gz`, plus the encrypted and partial
variants) never carry that tag, so they stay in the storage class they were
uploaded in. `sync`, `list`, `info`, `verify` and `restore` all read the
manifest first. If it were in Glacier or Deep Archive, each of those commands
would need a thaw before it could start.

S3 lifecycle filters can match a prefix, tags, or an object-size range, but not
a file-name suffix. Manifests live under the same prefix as their chunks, so a
prefix-only rule can't tell them apart. A size threshold doesn't work either: a
manifest for millions of files can be larger than a small dataset's last chunk.
Tagging the chunks is the only filter that is exact.

::: warning Templates tier only tagged data, and tagging is opt-in
A template moves nothing that doesn't carry `cargoship-object=chunk`, and
uploads aren't tagged by default. To have a template tier your data:

- **New uploads:** pass `--tag-chunks` to `upload`, `sync` or `ghostship run`.
  In a ghostship fleet config, set `tag_chunks: true` instead. `balance
  --execute --tag-chunks` tags the chunks a rebalance writes.
- **Data already uploaded:** run `cargoship lifecycle tag-existing` once (see
  below). This covers archives from before v0.44.0, and any upload made without
  `--tag-chunks`.

Untagged chunks stay in the storage class they were uploaded in.
:::

With `--tag-chunks`, every data object the upload writes gets the tag: packed
chunks and direct-mode objects. Manifest writes never set it. A tagged upload
needs `s3:PutObjectTagging` as well as `s3:PutObject` (see
[AWS setup](/start/aws-setup#minimal-iam-policy)). Without the permission, every
chunk upload fails with `AccessDenied`. That's why tagging is opt-in: a default
upload sends no tag, so an identity with only `s3:PutObject` keeps working after
an upgrade. `cargoship resume` keeps the setting of the upload it resumes.

```bash
cargoship upload ./data s3://my-bucket/backup --tag-chunks
cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization
```

### Tagging data that's already uploaded

::: tip Upgrading from before v0.44.0
Run `tag-existing` once for each prefix you archived to before you started
using `--tag-chunks`:

```bash
cargoship lifecycle tag-existing s3://my-bucket/backup --dry-run   # see what it would tag
cargoship lifecycle tag-existing s3://my-bucket/backup
```

Since v0.55.0, a prefix that holds a direct upload from before v0.31.0 keeps
that upload's files untagged, and the run exits `1`, until you pass
`--allow-outside-objects`. Check who wrote the manifests first, as
[below](#kept-untagged).
:::

`tag-existing` reads every upload's manifest under the prefix, decrypting it
with KMS when it's encrypted. It tags only the chunk and direct-mode objects
those manifests reference, resolved against the prefix you pass, so it works on
an archive that has been copied or moved. It never tags a manifest, and it keeps
any tags an object already has. An object that already carries the tag is
judged again on every run, as the others are (below): one it can show is the
naming upload's is counted as `already tagged`, and one it keeps is listed
under `kept:` (`kept_objects` in `--json`), tag or not. A resume's copy that was
judged and that no flag tags is listed under `kept copies:`
(`kept_cleaned_copies`) instead ([below](#kept-copies)); one a read failed to
judge stays in `kept_objects`, and fails the run. Running it again is safe. If you keep uploading without
`--tag-chunks`, run it again after those uploads to tag their chunks too.

```
s3://my-bucket/backup: 12 upload(s), 4810 data object(s) referenced
  tagged:          4796
  already tagged:  0
  failed:          0
  kept:            14, of the objects above, not tagged: each may not be the naming upload's, and a version that names another upload's objects may have been planted by anyone who may write under the prefix: find out who wrote the manifests that name one before you tag it, or anything else, by hand
    s3://my-bucket/backup/photos/2019/a.jpg, named by upload 20190301-0a1b2c3d4e5f6071: it is in no upload's root, outside the roots of the uploads that name it
    …
```

<a id="kept-untagged"></a>**Kept untagged.** Since v0.55.0 `tag-existing`
tags only objects it can show are the naming upload's
([#2770](https://github.com/scttfrdmn/cargoship/issues/2770)). Anyone who may
write under the prefix can store a manifest that names any object in the
bucket, and a tagged object is transitioned or expired by every rule that
selects the tag. So it keeps untagged, and lists under `kept:` with the
reason, each object outside the roots of the uploads that name it that it
can't show is theirs:

- An object in another upload's root, in the root of an upload whose manifest
  can't be read, or in another dataset's tree. No flag tags it.
- An object in no upload's root, as a direct upload before v0.31.0 stored its
  files at `<prefix>/<path>`, or in a root that holds no manifest, as an
  upload still storing, or a compacted version's pruned ancestors, has.
  `--allow-outside-objects` tags it, and the report lists it under `outside
  roots:`.

A kept object isn't transitioned, so it stays billed at its storage class. The
run exits `1` while it keeps an object that `--allow-outside-objects` would
tag and that isn't tagged yet. Before you pass the flag, find out who wrote
the manifests that name the kept objects, by CloudTrail data events against
your own record of the uploads
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)),
and check that nothing, a fleet writer (`ghostship run`) included, is storing
to the prefix: with the flag you vouch for both. In `--json`, `kept_objects`
lists the kept objects, and `kept_other_uploads` counts those no flag tags, so
a script can alert on `kept_other_uploads > 0`. See
[Upgrading](/start/upgrading#v0-55-0-lifecycle-tagging).

It exits non-zero if a manifest can't be read or an object can't be tagged,
after tagging everything else, and lists each failure. So it does when a read
it needs to judge an object fails with an error other than a denial or a
not-found, such as a throttle (`503 SlowDown`) or a 5xx: the object is kept
untagged and named with the error (`"unjudged": true` in `--json`'s
`kept_objects`), whatever the flags, and the next run judges it again (#2864). `--json` prints the same
report as JSON. The identity needs `s3:ListBucket`, `s3:GetObject`,
`s3:GetObjectTagging` and `s3:PutObjectTagging` (plus `kms:Decrypt` for
encrypted manifests); `--dry-run` needs no write access.

<a id="kept-copies"></a>A direct upload before v0.52.0 to a prefix with an interior `//`, or a `.` or
`..` segment, such as `s3://my-bucket/x//y`, stored its files under the prefix
with those collapsed, `x/y/uploads/<id>/files/`. A resume by v0.52.0 stores
each file again under `x//y/`, and keeps the stopped run's copy (see
[Resuming](/guides/resuming)). Since v0.52.0 `tag-existing` tags those copies
too (#2126). The report counts them on a `cleaned copies:` line, apart from
the files: `objects`, `tagged`, `already_tagged`, `failed` and `failures` in
`--json` count the files, as before, and `cleaned_copies`,
`cleaned_copies_tagged`, `cleaned_copies_already_tagged`,
`cleaned_copies_failed` and `cleaned_copy_failures` the copies. A copy it
can't tag fails the run, as a file does. It leaves untagged a
copy in an upload root that holds an upload's manifest, or in one below its
upload's own, since it may be another upload's, and lists each under `kept
copies:` (`kept_cleaned_copies`). A root it can't list is reported under
`unlisted copies:` (`cleaned_copy_errors`), with its copies left untagged. It
exits non-zero then, unless S3 denied the listing, as it does for a role whose
`s3:ListBucket` has an `s3:prefix` condition on the prefix as typed: allow it
on `x/y/` too to tag them.

A lifecycle rule filters on the prefix as typed, so a template applied to
`x//y` doesn't reach the copies under `x/y/`, tagged or not: no transition
moves them, and `compliance-retention` doesn't expire them. `cargoship delete`
and `cargoship dataset prune` remove them with the upload or version.

An interrupted upload has only a partial manifest, so `tag-existing` skips it.
Its chunks are tagged once it has been resumed and completed: run
`tag-existing` again then.

### Expiration (compliance-retention)

`compliance-retention` **deletes** every object under the prefix, chunks and
manifests alike, 2,555 days (about 7 years) after each object was written. An
upload's manifests expire together with its chunks, so no upload is left
half-deleted. Because the template deletes data, it needs a non-empty
`--prefix` and won't apply to a whole bucket.

::: danger Don't put a `sync` dataset under compliance-retention
A newer version of a `sync` dataset reuses the unchanged objects of older
versions. Expiring objects by age deletes those shared objects too, so a version
written last week becomes unrestorable once the first version's objects turn 7
years old. Use `compliance-retention` only for independent uploads, and reclaim
space in a dataset with [`dataset prune`](/guides/sync#tracking-deletions).
:::

## Applying a policy

```bash
# Uploads to s3://my-bucket/backup
cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization
```

`--prefix` is required with `--template`. Pass `--prefix ""` to cover the whole
bucket (not allowed for `compliance-retention`).

```
📋 Applying lifecycle policy: Archive Optimization
   Aggressive cost optimization for long-term archival data
   Scope: s3://my-bucket/backup/ (transitions apply to objects tagged cargoship-object=chunk; manifests stay put)
✅ Lifecycle policy applied successfully!

ℹ️  The template tiers only objects tagged cargoship-object=chunk. Uploads aren't tagged by default:
   - upload or sync with --tag-chunks (ghostship config: tag_chunks: true); it needs s3:PutObjectTagging
   - for data already uploaded, run: cargoship lifecycle tag-existing s3://my-bucket/backup/
   Untagged objects stay in the class they were uploaded in. Manifests are never tagged.
```

## Estimating savings first

Add `--estimate-size` (data size in GB) to the command that would apply a
template to see what it would save. With `--estimate-size`, nothing is applied
and nothing is written to the bucket:

```bash
cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization \
  --estimate-size 100
```

```
💰 Savings estimate: Archive Optimization, 100.0 GB under s3://my-bucket/backup/
   Region: us-east-1
   Prices: live, from the AWS Price List
   Now, in STANDARD: $2.30/month
   After the last transition, in DEEP_ARCHIVE: at most $0.10/month, on 1024 objects, assumed one per 100 MiB
   At most, as the objects' sizes aren't known: each pays DEEP_ARCHIVE's minimum or overhead, and one under 128 KB stays in STANDARD under the bucket's transition minimum all_storage_classes_128K (S3's default) or moves to GLACIER or DEEP_ARCHIVE under varies_by_storage_class; it holds under either.
   One per 100 MiB is low for smaller objects, as a direct upload's files or a small incremental version's chunks are, and more objects can cost more in DEEP_ARCHIVE.
   For the count, pass --estimate-objects the prefix's object count from S3's listing or Storage Lens, which counts every version's chunks; the Objects line of `cargoship estimate` on the source counts one full upload.
   Monthly savings: at least $2.20 (95.6%)
   Annual savings: at least $26.38
   Not counted: retrieval, transition requests and minimum storage durations.

Nothing was applied. To apply the template, run the same command without --estimate-size.
```

When the numbers suit you, run the same command without `--estimate-size` to
apply the template. `--estimate-size` needs `--template` and a size above 0,
and can't be combined with `--remove`, `--export`, `--import` or
`--list-templates`. Any of those is a usage error (exit code 2).

The estimate compares a month of the data in STANDARD with a month in the
template's last class, priced for the bucket's region. Prices are live from the
AWS Price List where your credentials allow, else from CargoShip's built-in
table, which says so on stderr. They are net of your
[contract pricing](/guides/cost/pricing): with `cost_control.pricing` set, each
monthly cost shows its list price and savings beside it, and a `Discounts
applied` line names them. The estimate leaves out retrieval, transition requests
and minimum storage durations. For `intelligent-tiering`, it prices the whole
size at the Frequent Access tier, the most the class costs, since objects S3
moves to its colder tiers cost less and its archive tiers aren't modelled.

The size is stored as the objects `--estimate-objects N` gives, else as one per
100 MiB, as the [budget gate](/guides/cost/budgets) assumes for a chunked
upload. `--estimate-objects` needs `--estimate-size` and a count of 0 or more;
otherwise it is a usage error (exit code 2).

Since v0.54.0 the last class's month is the most S3 can bill those objects
there, and the savings the least they can be, as the output says with `at
most` and `at least`
([#2469](https://github.com/scttfrdmn/cargoship/issues/2469)). The objects'
sizes aren't known, and what each costs depends on its size. Each object moved
to GLACIER or DEEP_ARCHIVE pays 40 KB of overhead, 8 KB of it at STANDARD's
price, and each moved to STANDARD_IA or ONEZONE_IA is billed at least 128 KB.
Whether an object under 128 KB moves at all is the bucket's
[transition minimum](https://docs.aws.amazon.com/AmazonS3/latest/userguide/lifecycle-transition-general-considerations.html),
`TransitionDefaultMinimumObjectSize`: `all_storage_classes_128K`, S3's
default, keeps it in STANDARD, at STANDARD's price, and
`varies_by_storage_class` moves it to GLACIER or DEEP_ARCHIVE. The estimate
holds under either. Before, the class was priced by the GB alone, which was low
for small objects: 10 GB stored as a million objects was estimated to save 96%
in DEEP_ARCHIVE, and can cost more there than in STANDARD.

It counts the `intelligent-tiering` template's monitoring fee too, $0.0025 per
1,000 objects of 128 KB or more a month
([#2444](https://github.com/scttfrdmn/cargoship/issues/2444)), on no more of the
objects than the size holds at 128 KB each. The output gives it on its own line,
`Of that, the INTELLIGENT_TIERING monitoring fee: …`. Before, it was left out,
so the estimate was low by the fee.

One object per 100 MiB is low for a prefix of smaller objects. A
[direct upload](/intro/how-it-works#small-uploads-direct-mode) stores each file
as an object, and a small incremental version packs chunks well under 100 MiB.
More objects can cost more: for 100 GB of 1 MiB objects, the monitoring fee is
100 times the assumed one. So when it assumes the count, the estimate says so,
and for `intelligent-tiering` also gives the most the fee can be, with every
object at 128 KB: $2.05 a month for 100 GB. For the real count, pass
`--estimate-objects` the prefix's object count from S3's listing or Storage
Lens. That counts every version's chunks; the `Objects` line of
[`cargoship estimate`](/guides/cost/estimate) on the source counts one full
upload.

KB, MiB and GB here are binary units, as AWS bills them: 1,024 bytes, 2^20
bytes and 2^30 bytes.

## Exporting, importing & removing

Back up or version-control the bucket's rules, restore them from a file, or
remove CargoShip's rules:

```bash
# Export the bucket's lifecycle rules to a file
cargoship lifecycle --bucket my-bucket --export policy.json

# Apply the rules in a file
cargoship lifecycle --bucket my-bucket --import policy.json

# Remove CargoShip's lifecycle rules
cargoship lifecycle --bucket my-bucket --remove
```

`--export` writes every rule on the bucket, CargoShip's and everyone else's, with
every field S3 returns. The format is the one
`aws s3api get-bucket-lifecycle-configuration` prints (`{"Rules": [...]}`), so
dated transitions, size filters and noncurrent-version actions are kept. A
bucket with no lifecycle rules exports an empty list, which `--import` refuses.

`--import` takes an export, or a CargoShip template file (`{"id": ..., "rules":
[...]}`). It merges into the bucket's rules instead of replacing them:

- A rule with the same ID as one in the file is replaced.
- If the file holds any CargoShip rules (IDs starting `cargoship-`), they
  replace the bucket's CargoShip rules, as applying a template does. A file
  with none, such as the abort rule `ghostship init` writes, leaves them alone.
- Every other rule on the bucket stays.

So restoring an export brings back the rules it holds without deleting rules
other teams added since.

`--region` selects the region (default: `AWS_REGION` or the profile, else the
bucket's region).

Give one operation: `--list-templates`, `--template`, `--export`, `--import`
or `--remove` (none shows the bucket's current rules). Since v0.51.0 two are
refused (exit 2) before anything is read or changed. The first one used to win
and the rest were ignored, so `--template bogus --prefix p --remove` removed
every CargoShip rule.

`--prefix` goes with `--template` only. `--remove`, `--export`, `--import` and
showing the rules each act on the whole bucket, and `--list-templates` reads no
bucket, so since v0.53.0 a `--prefix` with any of them, or a `--bucket` or
`--region` with `--list-templates`, is refused (exit 2). Before, it was
accepted and ignored: `--remove --prefix x` removed every CargoShip rule in the
bucket, the template applied to another prefix included.

::: warning --remove clears CargoShip's rules
`--remove` deletes every lifecycle rule whose ID starts with `cargoship-`, so
CargoShip's transitions and expirations stop firing. Rules with other IDs stay
in place. Applying a template likewise replaces CargoShip's existing rules and
keeps everyone else's, so a bucket carries one CargoShip template, for one
prefix, at a time.
:::

## Lifecycle vs. upload-time storage class

Lifecycle policies are the "set it and forget it" complement to choosing storage
at upload time:

- **`upload --storage-class`** picks the class objects land in immediately.
- **[Tier-aware storage](/guides/features/tiering)** assigns classes per chunk by
  file age at upload time.
- **`lifecycle`** transitions chunks between classes automatically as they age,
  whatever class they were uploaded in, as long as they carry the
  `cargoship-object=chunk` tag (upload with `--tag-chunks`, or run
  `lifecycle tag-existing`).


Common classes: `STANDARD`, `INTELLIGENT_TIERING`, `STANDARD_IA`, `GLACIER` /
`GLACIER_IR`, `DEEP_ARCHIVE`.

## Best practices

::: tip
- **Estimate before you apply**: run the command with `--estimate-size` first
  (it writes nothing), and check the savings against the retrieval trade-off
  you're accepting. Then run it without `--estimate-size` to apply.
- **Match the template to access frequency** — `fast-access` for hot data,
  `archive-optimization` for cold, `compliance-retention` when you must delete on
  a schedule.
- **Export policies into version control** so lifecycle rules are reviewable and
  reproducible.
- **Remember retrieval cost** — colder classes cut storage cost but make
  [restores](/guides/restoring#glacier) slower and pricier.
:::

## See also

- [Tier-aware storage](/guides/features/tiering) — assign classes per chunk by file age.
- [Analyzing existing S3 spend](/guides/cost/analyze).
- [Concepts: storage class & tier](/intro/concepts#storage-class-tier).
- Reference: [Cost, budget & alerts](/reference/commands/cost).
