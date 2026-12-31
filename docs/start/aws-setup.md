---
prev:
  text: Install
  link: /start/install
next:
  text: Your first upload
  link: /start/first-upload
---

# AWS setup & credentials

CargoShip talks to S3 in **your** AWS account using the standard AWS credential
chain — the same one the AWS CLI and SDKs use. If `aws s3 ls` works in your
shell, CargoShip will authenticate the same way.

## Credentials

CargoShip resolves credentials in the usual order:

1. Environment variables — `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`,
   `AWS_SESSION_TOKEN`.
2. A named profile — `AWS_PROFILE`, else `aws.profile` in your
   [CargoShip config file](/guides/config/files).
3. Shared config/credentials files — `~/.aws/credentials`, `~/.aws/config`.
4. IAM roles — EC2 instance profiles, ECS task roles, or SSO.

A few commands (`analyze`, `balance`, `access-check`, `dashboard`, the `fleet`
commands, `ghostship init` and `ghostship scuttle`) also take `--profile NAME`.
Use `AWS_PROFILE` to pick a profile on every other command. CPU profiling is the
global `--cpu-profile`, which takes no value. Before v0.56.0 it was the global
`--profile`, which still turns it on, with a warning that it is
deprecated, on every command but those nine
([#2722](https://github.com/scttfrdmn/cargoship/issues/2722)). There it
takes no word: since v0.57.0, `cargoship download s3://b/p --profile prod`
is refused, exit `2`, where before it downloaded into `./prod` with the default
credentials ([#3023](https://github.com/scttfrdmn/cargoship/issues/3023)).

The quickest way to get set up locally:

```bash
aws configure
# prompts for Access Key ID, Secret Access Key, default region, output format
```

## Region

You usually don't need to set one, and you don't need to pass `--region` on every
command. Every command picks its region in this order:

1. the `--region` flag (`-r` on most commands; `analyze`, `balance`,
   `create upload`, `dashboard`, `estimate`, `fleet`, `lifecycle`, `metrics` and
   the `dvc` commands take only `--region`);
2. `AWS_REGION`, then `AWS_DEFAULT_REGION`, then the region of your AWS profile
   (`aws configure` sets that one);
3. `aws.region` in your [CargoShip config file](/guides/config/files), if it sets
   one (the environment beats the file);
4. the bucket's own region, which CargoShip asks S3 for;
5. `us-east-1`.

If the region from steps 1 to 3 isn't the bucket's, S3 says where the bucket is and
CargoShip retries there, with a note on stderr like
`Note: bucket my-bucket is in eu-west-1, not us-west-2; using eu-west-1.` Set
`AWS_REGION` (or pass `--region`) to the bucket's region to skip that extra request:

```bash
export AWS_REGION=us-west-2
```

Commands that name no bucket (`estimate`, `metrics`, `cost`) use steps 1, 2, 3 and 5.

::: info Before v0.46.0
Each command had its own `--region` default (us-west-2 for some, us-east-1 for
others), and that default hid `AWS_REGION` and your profile's region. If an old
script passes `--region` everywhere to work around that, it still works, but it's
no longer needed.
:::


## Minimal IAM policy

To upload, inspect, and restore, the identity needs read/write on the target
bucket. A minimal policy:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "CargoShipBucketLevel",
      "Effect": "Allow",
      "Action": [
        "s3:ListBucket",
        "s3:GetBucketLocation",
        "s3:GetEncryptionConfiguration",
        "s3:ListBucketMultipartUploads"
      ],
      "Resource": "arn:aws:s3:::my-bucket"
    },
    {
      "Sid": "CargoShipObjectLevel",
      "Effect": "Allow",
      "Action": [
        "s3:PutObject",
        "s3:GetObject",
        "s3:DeleteObject",
        "s3:AbortMultipartUpload",
        "s3:ListMultipartUploadParts"
      ],
      "Resource": "arn:aws:s3:::my-bucket/*"
    }
  ]
}
```

Large files upload via S3 multipart, which is why the multipart actions are
included (`s3:PutObject` authorizes create/upload-part; `AbortMultipartUpload`
lets CargoShip clean up interrupted uploads). `s3:GetEncryptionConfiguration`
reads the bucket's default encryption: `create upload --resume` on a host
without the upload's resume state checks the objects the upload stored against
it, and without it refuses only softly a resume that would store the rest
outside their KMS key (see [Security model](/project/security)). Since
v0.55.0 `balance --execute` reads it too, when a chunk it moves files out of
is under a KMS key, to tell whether its new chunks would be under that key,
and refuses without it
([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). When that
default names its key by an alias, or names none (the AWS managed `aws/s3`
key, which S3 reports a chunk under by the key's ARN), `balance --execute`
also resolves it with `kms:DescribeKey` to compare, once a run, and refuses
without that too, naming it. A `balance --execute` that
`--trust-plaintext-manifest` lets the manifest through reads the default too,
to tell whether its new chunks would be stored as that manifest is, and
refuses without it. `balance --dry-run` makes the same reads, and without
either permission says the new chunks' storage class is unknown, and why,
rather than failing. `dataset prune` reads it too, for a compaction whose
manifest is under a KMS key none of its data is under, and without it
refuses that compaction unless `--kms-key-id` or `storage.kms_key_id` names
the key.

Add these only if you use the matching features:

- **Glacier/Deep Archive restores** — `s3:RestoreObject`.
- **KMS encryption** — `kms:GenerateDataKey`, `kms:Decrypt` and `kms:DescribeKey`
  on your key. `kms:DescribeKey` resolves an alias for the check above, so grant
  it on the AWS managed `aws/s3` key too if the bucket's default encryption is
  SSE-KMS with no key named, as the check, and `balance --execute`, resolve
  that key the same way. So, since v0.55.0, does a `dataset prune` that relies
  on the bucket's default key to vouch for the key it stores a compaction
  under ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)).
  Since v0.54.0 every read and writer also resolves with it an alias that a
  version's manifest records (`--kms-key-id alias/…`), below an encrypted
  version ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)). A
  role that may not resolve the alias notes it, and judges the version by the
  key its data is under, so it doesn't see the alias re-pointed since. Below a
  version sealed over plaintext ones, data S3 dates after such a manifest,
  when the manifest isn't stored under that data's key, then leaves the seal
  key refused until `--trust-manifest-key` names it
  ([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). Any other
  failure of the request, such as a throttle, leaves the version sealed over
  it unchecked (exit `1`) until a retry, or a fix of what the error names.
- **Lifecycle policies** — `s3:PutLifecycleConfiguration`,
  `s3:GetLifecycleConfiguration`.
- **Chunk tags for lifecycle tiering** — `s3:PutObjectTagging` if you upload with
  `--tag-chunks` (ghostship: `tag_chunks: true`), since S3 denies a tagged upload
  without it. Add `s3:GetObjectTagging` too for `lifecycle tag-existing`. A
  default upload sends no tags and needs neither.
- **Live pricing** (`estimate`, the budget gate, the `cost` commands, `analyze`,
  and the data-transfer estimate of `restore` and `browse`) —
  `pricing:GetProducts`. Without it they price from CargoShip's built-in table
  and say so on stderr; `restore` and `browse` wait at most 10 seconds for it.
  See [How CargoShip prices](/guides/cost/pricing).
- **CloudWatch alerts** — `cloudwatch:PutMetricData`.
- **An S3 budget store** — read and write on its objects, the accrual ledger's
  included; see [An S3 budget store](#an-s3-budget-store) below.

::: tip Least privilege
Scope `Resource` to the exact bucket and prefix you archive into rather than
`*`. You can grant `s3:DeleteObject` only if you plan to use
[`delete`/`scuttle`](/reference/commands/destructive), and omit it for
upload-only roles. Without it, though, a failed upload or (since v0.51.0) a
failed `sync` can't delete the objects it had stored: it reports
`cleanup incomplete` with the keys it left, and you remove them later with
`cargoship delete` and a role that can. A resume that re-uploads a changed chunk
can't delete the chunk it replaced either, and warns with its key instead.

Keep `s3:GetObject` on the data, not only on the manifests, for a role that
runs `dataset prune`. Since v0.55.0 a prune that compacts HEADs the data the
compaction names, to store the compaction as that data is stored, and is
refused, with nothing changed, where S3 refuses that HEAD
([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). Without it, a
prune of a KMS dataset that removes a version below a full version also needs
`--trust-manifest-key` with the dataset's key on each run
([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)).

Keep `s3:ListBucket` on the prefix. Besides listing uploads, a new upload uses it
to check that no upload already has its ID before it writes; without it that
check is skipped. Since v0.53.0 two more commands use it:

- **Every resume** lists the upload's `uploads/<upload-id>/` to check that what
  it skips is still stored
  ([#2201](https://github.com/scttfrdmn/cargoship/issues/2201),
  [#2270](https://github.com/scttfrdmn/cargoship/issues/2270)). Without the
  listing it checks each object with a `HeadObject`, which needs
  `s3:GetObject` on it, and fails the resume when that is refused too.
- **A `scuttle` of a prefix inside an upload's root**, and
  `ghostship scuttle --purge-data`, list the whole root,
  `<prefix>/uploads/<upload-id>/`, after the deletion
  ([#2216](https://github.com/scttfrdmn/cargoship/issues/2216)). Grant
  `s3:ListBucket` on the root, not only on the prefix you scuttle. Without it
  the scuttle warns, and the upload's accrual entry stays open at its old size
  until `budget reconcile --apply`.

Since v0.58.0 a failed upload's cleanup uses it too. Before it deletes
anything, the cleanup checks with a `HeadObject` whether a final manifest of
the upload is stored, since another run of the same upload may have completed
it while this one ran
([#3137](https://github.com/scttfrdmn/cargoship/issues/3137)). S3 answers a
`HeadObject` with 403 to a role without `s3:GetObject`, and one of a missing
key to a role without `s3:ListBucket`, and a cleanup that can't tell deletes
nothing. It keeps what the run stored, with its partial manifest and local
resume state. A resume makes the same check before it writes anything, so it
is refused too until the role has `s3:GetObject` and `s3:ListBucket` on the
bucket; then the `cargoship resume <upload-id>` the message names continues
the upload. The refusal of an incremental resume's
version, as when the version it builds on was deleted while it ran, keeps the
same rule before it deletes what the resume stored, and, when it can't tell,
names the delete's dry run, which reads the same keys.

Since v0.54.0 more commands look outside `PREFIX/` itself, where older
releases stored some uploads
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141),
[#2545](https://github.com/scttfrdmn/cargoship/issues/2545),
[#2568](https://github.com/scttfrdmn/cargoship/issues/2568)):

- **`delete`, `scuttle --prefix`, `ghostship scuttle --purge-data` and
  `budget reconcile`** list `/PREFIX/uploads/` and `/PREFIX//uploads/`, the
  key prefixes with a leading slash, where a release before v0.44.0 stored an
  upload to `s3://BUCKET//PREFIX`. Under a prefix such as `x//y`, the scuttles
  and `budget reconcile` list `/x/y/uploads/` too. A role whose
  `s3:ListBucket` covers only `PREFIX/*` is then refused, and nothing is
  deleted: by `delete`, in a dataset with a version a release before v0.51.0
  wrote, or one [held rooted](/reference/glossary#held-rooted), with no flag
  past it; and by a scuttle, for an upload under the prefix whose manifest it
  can't read, or that records `/PREFIX`. **Since v0.55.0, a role scoped to
  `PREFIX/*` needs this grant to delete a version `dataset prune`
  compacted:** its objects in its pruned ancestors' `uploads/<id>/` may be
  those of an upload held rooted there, and `delete` refuses them until it
  can list the rooted roots. The grant is the only way past that refusal; no
  flag deletes them without it
  ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653)). Since
  v0.55.0 a scuttle refuses every upload under the prefix while S3 denies
  listing its roots there, whatever its manifest records, and names the grant
  ([#2656](https://github.com/scttfrdmn/cargoship/issues/2656)): anyone who
  may store objects under the prefix can store a manifest again. `budget
  reconcile` holds such an upload's entry open on every run instead, with a
  warning that names the grant. **Since v0.56.0, `delete` also refuses an
  interrupted upload, or one with no manifest, that a release before v0.51.0
  may have begun,** when S3 refuses its listing under `/PREFIX/uploads/<id>/`
  (for an interrupted one, its read of a final manifest there too), as it
  refuses a role whose `s3:GetObject` covers only `PREFIX/*` and whose
  `s3:ListBucket` covers only the prefix `PREFIX/`. Such a release may have
  begun it when its ID isn't in the shape each release since makes (16 hex
  digits after its date), or when a version under `PREFIX/uploads/`, or the
  upload's own partial manifest, records `/PREFIX` or a manifest format
  before 2.3. Otherwise the plan notes where it couldn't look (`Rooted
  roots:`), and the delete goes on. A listing there that fails for any other
  reason refuses it. The grants below are the only way past; no flag
  overrides it
  ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988);
  [Delete, prune, balance and scuttle](/start/upgrading#v0-56-0-delete-prune-balance-and-scuttle)).
- **`delete` of an interrupted direct upload to a prefix such as `x//y`**,
  made by a release from v0.31.0 to v0.51.1, lists and deletes its files
  under the prefix cleaned, `x/y/uploads/<upload-id>/`, where that release
  stored them.

For such a role, add:

- `s3:ListBucket` on the bucket for the prefixes `/PREFIX/uploads/` and
  `/PREFIX//uploads/` (an `s3:prefix` condition of `/PREFIX/uploads/*` and
  `/PREFIX//uploads/*`);
- `s3:GetObject`, `s3:DeleteObject`, `s3:ListMultipartUploadParts` and
  `s3:AbortMultipartUpload` on `arn:aws:s3:::BUCKET//PREFIX/uploads/*` and
  `arn:aws:s3:::BUCKET//PREFIX//uploads/*`, which a grant on
  `arn:aws:s3:::BUCKET/PREFIX/*` doesn't cover;
- under a prefix such as `x//y`, also `s3:ListBucket` for `x/y/uploads/` and
  `/x/y/uploads/`, and `s3:DeleteObject`, `s3:ListMultipartUploadParts` and
  `s3:AbortMultipartUpload` on `arn:aws:s3:::BUCKET/x/y/uploads/*` and
  `arn:aws:s3:::BUCKET//x/y/uploads/*`.

The rows in [Prefixes with doubled slashes or dot
segments](/start/upgrading#v0-54-0-prefixes-with-doubled-slashes-or-dot-segments)
say what each command does without them.
:::

### An S3 budget store

A [budget store](/guides/cost/budgets#where-budgets-are-stored) on S3
(`cost_control.budget_store_location: s3://BUCKET/PREFIX`, or
`CARGOSHIP_BUDGET_STORE`) is read and written with the same credentials as the
command's other requests, on every machine that shares it. The policy above
covers a store in `my-bucket`. For a store in another bucket, or a policy scoped
to a prefix, add these statements, here for `s3://my-admin-bucket/budgets`:

```json
{
  "Sid": "CargoShipBudgetStoreList",
  "Effect": "Allow",
  "Action": "s3:ListBucket",
  "Resource": "arn:aws:s3:::my-admin-bucket"
},
{
  "Sid": "CargoShipBudgetStoreObjects",
  "Effect": "Allow",
  "Action": ["s3:GetObject", "s3:PutObject"],
  "Resource": [
    "arn:aws:s3:::my-admin-bucket/budgets/global.json",
    "arn:aws:s3:::my-admin-bucket/budgets/projects/*",
    "arn:aws:s3:::my-admin-bucket/budgets/accrual/*"
  ]
}
```

- **`accrual/*` is the accrual ledger**, new in v0.52.0. Without it, every upload
  under a cost budget is refused, and every command that loads the store warns,
  naming the object. A policy written for v0.51 grants only `global.json` and
  `projects/*`. Since v0.56.0 it also holds the budget gate's reservations,
  `accrual/v1/reservations.json`, which every gated upload and `budget release`
  write, a capped fleet writer's included, with a `GetObject` and a conditional
  `PutObject`, never a `DeleteObject`. A grant scoped tighter than `accrual/*`
  must keep that file ([Uploads in flight](/guides/cost/budgets#uploads-in-flight)).
- **`budget remove`** also needs `s3:DeleteObject` on `projects/*`: it deletes
  the project's object.
- **`budget reconcile`** lists your data's prefixes too; see
  [Reconcile permissions](/guides/cost/budgets#reconcile-permissions).

## Verify access

```bash
aws s3 ls s3://my-bucket/                        # can you see the bucket?
cargoship config --validate-detailed             # do your AWS credentials work?
cargoship access-check s3://my-bucket/archives   # is the bucket publicly exposed?
```

`config --validate-detailed` tests your credentials. `access-check` is a read-only
report on the bucket's public-access settings, policy, ACLs and default KMS key; it
changes nothing. It exits 1, with no report, for a bucket that doesn't exist or
credentials S3 refuses.


## Next

- [Your first upload](/start/first-upload)
- [Config files & precedence](/guides/config/files) — persist your region, profile, storage class and KMS key.
