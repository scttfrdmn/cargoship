# Security model

CargoShip encrypts data at rest using AWS Key Management Service (KMS). It offers
two independent, composable layers — encrypt the data objects, encrypt the
manifest, or both for at-rest protection of your data and its metadata. This page
covers the model and setup; for the day-to-day flags see
[Encryption](/guides/features/encryption).

::: info Not end-to-end encryption
Data chunks use **SSE-KMS**, so S3 sees plaintext at write time and encrypts it
server-side — this is at-rest encryption, not end-to-end. The manifest layer
(`--encrypt-manifest`) *is* client-side (S3 never sees the plaintext manifest).
:::

## Two encryption layers

### Data encryption (SSE-KMS)

With `--kms-key-id` (or `storage.kms_key_id` in the config file), every object an
upload writes is encrypted server-side with SSE-KMS under that key: chunks,
direct-upload objects, and the manifest objects themselves. It has no client-side
performance overhead (AWS handles it), and is logged to CloudTrail. `upload`,
`sync` and fleet agents (`s3_config.kms_key_id`) all take a key. Without one,
objects get the bucket's default encryption.

::: warning Data uploaded with older releases
- **Before v0.43.0** only the optional transporter applied `--kms-key-id`. Direct
  uploads, `--transporter none` and resumed uploads stored data with the bucket's
  default encryption, while the manifest recorded KMS
  ([#946](https://github.com/scttfrdmn/cargoship/issues/946)).
- **Before v0.44.0** the manifest objects took the bucket default
  ([#1016](https://github.com/scttfrdmn/cargoship/issues/1016)).
- **Before v0.46.0** `sync` and fleet agents couldn't use a key at all
  ([#990](https://github.com/scttfrdmn/cargoship/issues/990)).

Objects keep the encryption they were stored with. Check one with
`aws s3api head-object` (`ServerSideEncryption`, `SSEKMSKeyId`), and copy objects
in place with `--sse aws:kms --sse-kms-key-id KEY` to re-encrypt them.
:::

### Manifest encryption (envelope encryption)

The manifest holds file metadata: absolute source paths (often including user
names), sizes, timestamps, the host name and the source directory. With
`--encrypt-manifest`, CargoShip encrypts it client-side with AES-256-GCM before
upload, using a data key wrapped by your KMS CMK — so the manifest is never stored
unencrypted, and a change to the stored envelope makes it fail to open. That
shows less than it seems about who wrote it: see
[Encrypted manifests and the key they are sealed under](#encrypted-manifests-and-the-key-they-are-sealed-under).
It also packs every file into chunks,
so no object key names a file (#1037), and since v0.43.0 the partial manifest of an
interrupted upload is encrypted too (#913). That partial manifest says what the
interrupted run stored, which its resume skips and names in the final manifest. So
since [#2364](https://github.com/scttfrdmn/cargoship/issues/2364) a resume trusts it
only when it is sealed under the upload's own key. For an alias, that is the key the
alias points at now. A resume with the KMS settings also refuses a plaintext partial
manifest in place of the encrypted one, stored since the v0.43.0 release, or one S3
gives no date for. A plaintext one beside the encrypted one isn't read:
`create upload --resume`, which takes no `--encrypt-manifest`, and a resume without
the KMS settings refuse the upload as an `--encrypt-manifest` one. If you re-point
the alias while an upload is interrupted, point it back while the upload resumes, or
start the upload again.

```bash
cargoship upload ./data s3://bucket/prefix \
  --kms-key-id alias/cargoship-encryption \
  --encrypt-manifest
```

Downloads and inspection (`download`, `list`, `info`) detect and decrypt encrypted
manifests automatically, given the right KMS permissions.

`create upload --resume` on a host without the upload's local resume state reads
less. With the encrypted partial manifest deleted, nothing it reads records the
upload's key, so it can't tell an `--encrypt-manifest` upload from a plain one; the
same is so of a run killed after its first chunk and before its first
partial-manifest save. And a plaintext partial manifest, which anyone who may write
to the bucket can store, records whatever key it says. So since v0.54.0, without
the local state, it reads how the objects the upload stored are encrypted: up to 8
of them, its oldest chunks, then its oldest direct objects, at least 4 of each
where it stored as many. It refuses (exit `2`) to store the rest when any of them
is under a KMS key the run won't store the rest under: the key it takes, also one
a partial manifest records, or, with no key, the bucket's default encryption. That
refusal holds whatever `--kms-key-id` says. An alias is matched through
`kms:DescribeKey`, or a data key generated under it, and the refusal names the key
it points at now. An alias ARN in another account or region than the objects' key
names another key, which takes no KMS request to tell. A genuine upload whose
alias was pointed at another key, or whose bucket's default key changed, while it
was interrupted is refused so too: resume it with `cargoship resume` on the host
that started it. Only an upload started without `--encrypt-manifest` may instead
point the alias or set the default back and resume here, since `create upload`
writes the manifest in plaintext.

When some can't be checked, and none shows another key, the resume is refused with
exit `1`, unless `--kms-key-id` names the key the rest is stored under (`""` for
none): it then goes on, and warns that they weren't checked. That is so when the
role may not list the upload (`s3:ListBucket`), HEAD an object (`s3:GetObject`),
read the bucket's default encryption (`s3:GetEncryptionConfiguration`, when the run
stores without a key) or resolve an alias (`kms:DescribeKey`, as for the AWS
managed key `aws/s3`), and for an object stored under SSE-C, whose HEAD S3 refuses
without its key. One object that can't be read doesn't stop the others being read.
When an object was read under a KMS key, the refusal and the warning name it and
the key, and say that `--kms-key-id ""` is right only if that key is the one the
bucket's default encryption stores objects under.

- **What it can't detect.** It knows only what the objects it reads show. Given the
  upload's key (`--kms-key-id`, `storage.kms_key_id`, a bucket default of that key,
  or a planted partial manifest that records it), it resumes such an upload, and
  writes its manifest in plaintext, since `create upload` writes none encrypted.
  The exit-`1` refusal says to pass `--kms-key-id` only for an upload started
  without `--encrypt-manifest`, as nothing here tells whether it was. A
  `--kms-key-id` passed where the objects can't be checked is taken as given. So
  without `s3:GetEncryptionConfiguration`, a resume without a key over objects
  under a KMS key gets only the exit-`1` refusal, which `--kms-key-id ""` gets past,
  storing the rest outside that key, in every bucket: the
  [minimal policy](/start/aws-setup#minimal-iam-policy) and the
  [deployment guide's](/enterprise/deployment#iam-permissions) grant it since
  v0.54.0. It reads at most 8 objects, the oldest of each kind. An object stored
  since, or stored again, is newer than the upload's own, so it is read after
  those of its kind and can't hide them; one planted under another key behind as
  many older ones isn't read, which doesn't change how the rest is stored. An
  upload all of whose objects were stored again outside KMS, or none of whose
  objects is left, passes. It lists the upload's root as typed, so a direct run's
  objects under the cleaned prefix
  ([#2095](https://github.com/scttfrdmn/cargoship/issues/2095)) aren't read;
  `--encrypt-manifest` uploads, the ones this guards, are chunked. `cargoship
  resume` on the host that started the upload, which reads its local state, has
  none of these gaps.

## Encrypted manifests and the key they are sealed under

::: tip In short
- **What is judged.** Since v0.54.0 a read judges the KMS key an encrypted
  manifest is [sealed under](/reference/glossary#seal-key) against the
  dataset's: the key of the version it builds on, and of the data at or below
  it, down to the next encrypted version. `sync`, `upload --incremental`, their
  resumes and `ghostship run` build only on versions sealed under their own key
  or a [trusted](/reference/glossary#trusted-key) one.
- **After a change of key.** It is refused until both keys are trusted. Pass
  `--trust-manifest-key OLD_KEY_ARN --trust-manifest-key NEW_KEY_ARN` to reads
  and `--trust-manifest-key OLD_KEY_ARN` to `sync`, and, since v0.55.0, to
  the `cargoship resume <upload-id>` of an interrupted one
  ([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)), or list the old key in a
  signed fleet config's `trust_manifest_keys`. Or write one full version under
  the new key: `sync --force --kms-key-id NEW --encrypt-manifest`. A key you
  don't know means someone else stored the version.
- **Still not caught.** Anyone who may use one of the dataset's keys can seal a
  manifest the check accepts, and a plaintext manifest that names no data can
  replace a version with no key at all (see **What it can't detect**, below).
  Below a sealed version, a version's manifest stored again under someone
  else's key, with one of its sampled data objects under that key and each of
  the others under it too, deleted, or refused with a 403, isn't caught
  either. Only denying `s3:PutObject` on the prefix to roles you don't trust
  prevents these. Versioning with S3 Object Lock keeps each overwrite for an
  audit to find and recover from
  ([#2569](https://github.com/scttfrdmn/cargoship/issues/2569),
  [#2586](https://github.com/scttfrdmn/cargoship/issues/2586)).
:::

An encrypted manifest is sealed: AES-256-GCM under a data key that KMS wraps,
bound to its upload ID. Opening one shows two things: it hasn't changed since it
was sealed, and whoever sealed it could use the KMS key it is sealed under. It
doesn't show that the key is your dataset's. Anyone who may write to the bucket,
and encrypt under some KMS key you may decrypt with, can seal a manifest of their
own, say one that leaves files out, and store it in place of yours. Before v0.54.0
a reader trusted any encrypted manifest it could open
([#2300](https://github.com/scttfrdmn/cargoship/issues/2300)).

Since v0.54.0 a reader records the key that opened each manifest. That is the key
ARN KMS reports when it unwraps the data key. The key the envelope names, which its
writer chose, counts only when KMS reports none and the envelope names one key,
which KMS then checked. A manifest whose key neither shows is refused, and
`--trust-manifest-key` can't name its key. AWS KMS always reports the key. The
reader then judges the key against the dataset's:

- **Over an encrypted version.** A version that builds on one whose manifest is
  encrypted must be sealed under that version's key. Checking this takes no
  request.
- **Over a plaintext version, or over none.** The version must be sealed under the
  key its own data is stored under (SSE-KMS, read with a `HEAD`). Its own data
  stored outside KMS, with SSE-S3 or no encryption, is refused too. It must also
  be sealed under the key of every evidence at or below the version it builds
  on, down to the first encrypted version there: each plaintext version's data
  under a KMS key, and that encrypted version's key. Data outside KMS there is no
  evidence, since a dataset written without a KMS key may be encrypted from some
  version on. A key there that isn't the seal key is refused unless both keys are
  trusted, as for any change of key. Every evidence counts, not only the first
  ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). Otherwise
  someone who may write to the bucket and seal under a key you may decrypt with
  could store a plaintext version over the dataset's versions, with its data
  under their key, and a version sealed under their key over it, say one that
  tombstones files. A read that judged only the first evidence would accept that
  chain, since that evidence is objects under their key, which they stored.
  A version there that stores no data of its own, as a deletion-only version
  `dataset prune` compacted, is judged by the pruned versions' objects it names
  ([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)). Their manifests
  are gone, so before, nothing judged a version over it. A version names no data
  of one written after it, so an object counts as pruned when no version at or
  below the compacted one is of its upload: a manifest planted over it at a
  pruned version's upload ID doesn't make the objects that plant's. The
  compacted version isn't trusted for the pruned objects as it is for its own
  data: each one read is checked against how its manifest is stored. A version
  there that names no data at all and records a KMS key, as a deletion-only sync
  writes one, counts as data under the seal key when its manifest is stored under
  that key, as it does in a plaintext line
  ([#2194](https://github.com/scttfrdmn/cargoship/issues/2194)), and no encrypted
  version is below it ([#2501](https://github.com/scttfrdmn/cargoship/issues/2501)).
  Stored under another key, or outside KMS, it shows nothing of the seal key, and
  the walk goes on below it. Like data under the seal key, it doesn't hide the
  evidence below it: anyone who may use a key can store such a manifest under it,
  as they can store data. So a dataset rotated to
  a new key by a sync that only deleted files, and then encrypted under that key,
  is a change of key: it reads with both keys trusted, or once a full version
  (`sync --force`) is written under the new key. A HEAD of that manifest that
  fails, as a throttle does, shows nothing either way, and the walk goes on below
  it. When nothing below shows a key, and the version is refused for a manifest
  below trusted for its data outside KMS, the refusal names the failed HEAD and
  says to run the command again first.
  A version there whose data isn't seen, as its objects the reader looks for are
  missing or S3 refuses a `HEAD` of them, shows no key, and anyone who may
  delete objects in the bucket can make a version so. Since
  [#2569](https://github.com/scttfrdmn/cargoship/issues/2569) it leaves the
  version sealed over it unchecked for every read, whatever is trusted, as a
  failed `HEAD` there does (#2541, below). Were it passed over, a walk with
  every version below it unseen would pass on the seal key alone, so a version
  planted under the planter's key over the dataset's own, its objects deleted,
  would be read for its own data with no flag and no note. The ways out are to store the missing
  objects again under the KMS key their version's manifest records (when it
  records none, under the dataset's, and its manifests too unless they are
  stored under it already), or to write a full version (`sync --force`). That is the cost for a genuine dataset too: one that lost a
  version's sampled objects can't be read through a version sealed over it
  until one of those is done. A writer sealing over such a version, or
  building on one sealed over it, refuses it the same way when it finds those
  objects missing, whatever is trusted, as every read of what it would write
  would. A writer that S3 refuses the `HEAD`s (403) can't tell whether they
  are there, and S3 refuses a write-only fleet writer, which may read no data
  ([#613](https://github.com/scttfrdmn/cargoship/issues/613)), each one: it
  judges such a version by the key its manifest records, and notes
  that it couldn't check the data. A read that may read the data checks it,
  and refuses a version sealed over it if the data isn't there. The sealed version's own data,
  when it isn't seen, is judged as each object of it is read. For a
  version that names pruned versions' objects as its own
  ([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)), one of those
  read under another KMS key than the seal key is a change of key, refused
  unless both keys are trusted. Since
  [#2579](https://github.com/scttfrdmn/cargoship/issues/2579) that holds whether
  or not its samples were seen, and for each object it names under another
  upload's root, so trusting the seal key alone doesn't read such an object. A
  chain with no version sealed over a plaintext one still reads when a
  version's objects are lost (#1634): a read of a lost object fails.
  A version there whose data is under one KMS key, while its manifest records
  another for it, is a change of key between the two, which reads only with
  both keys trusted, and a writer under the data's key refuses it unless the
  recorded key is trusted too
  ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575)). Judging the
  data's key alone isn't enough: someone who may store objects in the bucket
  could store a version's data again under their key, and its manifest, as it
  was, under that key too, which the version's own check accepts. A version
  sealed under their key over it would then pass every read with no flag, its
  data matching the seal key. The two keys disagree, which is the evidence. A
  manifest that records an alias, as `--kms-key-id alias/my-key` writes, is
  judged by the key the alias names now: the read or the writer asks KMS
  (`kms:DescribeKey`, once for each alias it meets). So an alias re-pointed
  since that data was stored is a change of key too, and needs both keys
  trusted, as a writer's re-point does (above). One that may not resolve the
  alias, because `kms:DescribeKey` is denied, the alias isn't found, or it has
  no KMS client, notes the alias and judges the version by the key its data
  is under, except
  below a version sealed over it, where data S3 dates after that manifest
  shows no key (#2562, below). Any other
  failure leaves the version sealed over it unchecked instead, and a writer
  refuses it, until the alias is resolved: a failure KMS or the network may
  not repeat (a throttle, a 5xx, a timeout) by running the command again, and
  any other (an expired token, a TLS or certificate failure, an invalid ARN,
  an answer that names no key) once what it names is fixed, or, when no one
  can resolve the alias it records, by a full version. A cancelled request
  leaves it unchecked too. A writer given
  the alias itself, as its `--kms-key-id` or a fleet config's `kms_key_id`,
  takes a version that records it as recording its own key, with no request:
  a write-only fleet writer may make no `kms:DescribeKey`. Data stored since
  v0.52.0 outside KMS,
  with SSE-S3 or no encryption, while its version's manifest records a KMS key
  for it, a key ARN, a key ID or an alias, resolved or not, leaves a version
  sealed over it unchecked for every read, whatever is trusted, and a writer
  refuses it: no CargoShip writer since v0.52.0 stores that, and data outside
  KMS shows nothing of the key it was stored under, so trusting a key, the
  account's `aws/s3` key or any other, doesn't vouch for it, and neither
  does `--trust-plaintext-manifest`. The ways out are
  to store that data again under the key its manifest records (`aws s3 cp`
  with `--sse aws:kms --sse-kms-key-id KEY`, onto itself), or to write a full
  version (`sync --force`). Older data outside KMS may be a resume's, so it
  doesn't leave the version sealed over it unchecked: before v0.51.0 a `resume`
  could add `--kms-key-id` to an
  upload started without it (#1527, below), and until v0.52.0 a `create upload
  --resume` without the upload's `--kms-key-id` stored the rest of its chunks
  with SSE-S3 ([#1624](https://github.com/scttfrdmn/cargoship/issues/1624)).
  So is a manifest that records no key, and data stored, with its version's
  manifest, before v0.44.0, as above. So are the objects a version `dataset
  prune` compacted names of its pruned ancestors, when it names none of its
  own, as after a deletion-only sync: this judges a version's own data, and a
  dataset that moved from no key to one keeps its older objects outside KMS,
  while the compacted version records the newest key
  ([#2598](https://github.com/scttfrdmn/cargoship/pull/2598)). The cut-off is
  v0.52.0's release, not when you upgraded: a release before it run after
  then is judged as data stored since.
  **What this can't detect:**
  - A version whose manifest records no key, its manifest stored again under
    someone else's key, one of its sampled objects under that key, and each
    of the others stored again, deleted, refused with a 403, or outside KMS.
    The same holds for a compacted version judged by its pruned ancestors'
    objects whose manifest records that key: each of the others under it,
    deleted, refused with a 403, or outside KMS. The samples are the first three objects its manifest names (all of them
    when it names fewer), so whoever may read the manifest knows which they
    are. A dataset may move into KMS partway down its chain, so no key
    disagrees with the one that object shows. That is as much work as storing
    over every sample, and as for any plaintext manifest stored again, only
    the bucket's controls close it
    ([#2569](https://github.com/scttfrdmn/cargoship/issues/2569)): versioning
    with S3 Object Lock, and no `s3:PutObject` on the prefix for roles you
    don't trust. While another sample is under the dataset's key, one stored
    over isn't enough: below a version sealed over plaintext ones, the read
    compares each sampled object, and one under another KMS key than the one
    it judges the version by is a change of key, which needs every key
    involved trusted
    ([#2586](https://github.com/scttfrdmn/cargoship/issues/2586), below).
  - A version whose manifest records an alias, read or written by a role that
    may not resolve it. It notes the alias and judges the version by the key
    its data is under, so for that role a change of key stays open, except
    for data S3 dates after the
    manifest below a sealed version (#2562, below). Give it
    `kms:DescribeKey` on the alias.
    The check of data outside KMS (above) applies to it either way.
  - Someone who stores the data again under their key, and the version's
    manifest again with the record edited to their key (or the data outside
    KMS, and the record edited to no key), leaves nothing that disagrees. A
    plaintext manifest has no integrity of its own, and storing it again
    needs only `s3:PutObject`, so nothing in the chain shows that history was
    rewritten.

  Each takes `s3:PutObject` in the bucket and a KMS key its author may use, as
  any plant does. Versioning, with S3 Object Lock so no one can delete the
  versions it keeps, preserves each overwrite for an audit to find and to
  recover from. Only no `s3:PutObject` on the dataset's prefix for roles you
  don't trust prevents it.
- **Each data object read** through an encrypted manifest must be stored under the
  key that manifest is sealed under. An object under another key is refused, and
  so is one outside KMS, with SSE-S3 or no encryption: anyone who may write to the
  bucket can store one that way. No CargoShip writer since v0.51.0 stores an
  encrypted version's data any other way. Two older writers did, and their uploads
  are refused too, unless the warning below covers them:
  - A release before v0.43.0 stored a direct upload's data under the bucket's
    default encryption ([#946](https://github.com/scttfrdmn/cargoship/issues/946)).
  - Before v0.51.0 a `resume` could add `--kms-key-id` and `--encrypt-manifest` to
    an upload started without them, so what it uploaded first stayed outside KMS
    ([#1527](https://github.com/scttfrdmn/cargoship/issues/1527)).

  For such an upload, store its objects again under the key (`aws s3 cp` with
  `--sse aws:kms --sse-kms-key-id KEY`, onto themselves), or pass
  `--trust-manifest-key KEY` with the dataset's own key. A version that names
  objects under another upload's root is judged the same way, and gets no
  warning: only `dataset prune` writes such a version, and it refuses a dataset
  with encrypted manifests. When it builds on another version, such an object
  under another KMS key is a change of key, and reads only with both keys
  trusted (#2579, above). An object a release up to v0.30.0 stored at the
  prefix root is the data of the versions that name it, not of the upload read
  ([#591](https://github.com/scttfrdmn/cargoship/issues/591)): a direct upload
  then stored a file it uploaded again over that object, so each version that
  names it may have written it. It is the evidence a version over the newest of
  them is judged by, as an older version's own data under its root is. A copy of a dataset
  must keep its objects under its key: S3 stores a copied object under the
  destination's default encryption unless the copy names a key.
- **Data stored before v0.44.0** under another key, or outside KMS, gets a warning
  instead, when its version's manifest was stored before v0.44.0 too. Before
  v0.43.0, direct uploads, `--transporter none` and resumed uploads stored their
  data under the bucket's default encryption
  ([#946](https://github.com/scttfrdmn/cargoship/issues/946)); the cut-off is the
  release after that fix. What is dated is the data object and the manifest of
  the version whose data it is, not the manifest being judged, so a
  `sync --encrypt-manifest` today over a version written then still reads. An
  encrypted manifest's warnings for such data under one key are one warning,
  which names the first version's data and counts the other versions, naming up
  to five ([#2396](https://github.com/scttfrdmn/cargoship/issues/2396)). The
  warning covers only a version's own data, and the pruned versions' objects a
  version `dataset prune` compacted is judged by
  ([#2495](https://github.com/scttfrdmn/cargoship/issues/2495)), never other
  objects under another upload's root that a manifest names. For a pruned
  object, whose version's manifest is gone, the compacted version's manifest is
  the one dated. `dataset prune`'s compaction stores a version's
  manifest again, dated when it ran, so that version's data from before the
  cut-off is refused, not warned of. The refusal says so when the version's
  manifest is newer than its data and names data outside its own upload's root,
  as a compacted version's does. Compaction explains only the data's age, not
  the key the encrypted manifest is sealed under. If you compacted it and that
  key is the dataset's, pass both keys the refusal names to
  `--trust-manifest-key`, or store the data again under the dataset's key. For
  an object at the prefix root, each version that
  names it counts as its own, and that version's manifest is the one dated. S3 dates an object when it stores it, with one exception: an
  object a multipart upload stores is dated when the upload was started. So
  someone who started a multipart upload at an old version's key before the
  cut-off, or who completes one left unfinished then, can store an object dated
  that early. Its content isn't the version's, which `verify --deep` finds by
  each file's checksum. A lifecycle rule that aborts incomplete
  multipart uploads closes the second way. This doesn't apply to the rule for a
  version over an encrypted version.
- **A `HEAD` that fails.** When a `HEAD` of the data a version is judged against
  fails for any reason other than the object being gone or S3 refusing it (a
  throttle or a 5xx, say), the read is refused, as it is for a plaintext manifest,
  since nothing then shows the key is the dataset's. Retrying reads it. Plain
  `verify` warns instead.

A key ARN and its bare key ID count as the same key, and so do the replicas of a
multi-region key (`mrk-…`) in one account. An alias never matches a key, because
KMS always reports a key ARN. The refusal names both keys and both versions, and
says how to trust them: a change of key is trusted only when both keys are
([#2415](https://github.com/scttfrdmn/cargoship/issues/2415)). `info` and
`verify` print the key that opened the manifest:
`Manifest form: encrypted (KMS envelope, authenticated as sealed under arn:aws:kms:…)`.

- **Key rotation.** AWS KMS automatic rotation (`aws kms enable-key-rotation`)
  keeps the key and its ARN, so it changes nothing here. Moving to a new key does
  change things. That means a `sync --kms-key-id NEW --encrypt-manifest` over
  versions sealed under the old key, including a sync whose alias now points at a
  new key. The version it writes looks to a reader just like a planted one, since
  its writer needed only the bucket and the new key. A deletion-only version
  ([#2194](https://github.com/scttfrdmn/cargoship/issues/2194)) is exactly what
  someone planting a manifest writes. Readers refuse it, naming both keys, until
  you pass `--trust-manifest-key OLD_KEY_ARN --trust-manifest-key NEW_KEY_ARN` to
  say both keys are the dataset's. Trusting one of them isn't enough
  ([#2415](https://github.com/scttfrdmn/cargoship/issues/2415)). A read that
  charged the change to the new key alone would, once you trust your own key,
  accept a version under it built on one sealed under any other key: someone
  could store that older version in place, leaving files out. A key in the refusal
  that you don't know means the dataset was tampered with. The flag is repeatable,
  or takes a comma list, of key ARNs or key IDs, not aliases. The versions
  after it, sealed under the new key too, need nothing more of their own, but every
  read of the dataset above the rotation needs both keys. The next version's data
  under the new key doesn't vouch for it, because a planter can store data under
  their key too. To rotate without the flag, write a full version under the new key
  with `sync --force --kms-key-id NEW --encrypt-manifest`. It builds on no version
  under the old key. `--trust-plaintext-manifest` doesn't trust a key.

  A move through a plaintext version is judged the same way
  ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). That is `sync
  --kms-key-id OLD`, then `sync --kms-key-id NEW`, then `sync --kms-key-id NEW
  --encrypt-manifest`. Nothing in the bucket tells it apart from someone else's
  plant (Over a plaintext version, above), since the objects are the same kind.
  That includes a move whose `sync --kms-key-id NEW` only deleted files
  ([#2501](https://github.com/scttfrdmn/cargoship/issues/2501)): its version
  names no data, and its manifest under the new key is no more evidence than
  data under it.
  So since v0.54.0's release it needs what the move straight to an encrypted
  version needs:
  - reads of the first encrypted version, and of every version above it, need
    both keys trusted;
  - a writer under the new key needs `--trust-manifest-key OLD_KEY_ARN` on each
    run, while a plaintext version whose data is under the old key is in the
    chain it builds on.

  v0.53.0, which judged no seal key, needed neither flag. After more than one move with
  plaintext manifests, every key of the moves must be trusted. A full version
  under the newest key ends both.

  A writer under the new key needs the old key trusted
  ([#2363](https://github.com/scttfrdmn/cargoship/issues/2363)). It builds only on
  versions sealed under its own key or a key `--trust-manifest-key` names (see
  Writers, below). So after the move, pass `sync --trust-manifest-key OLD_KEY_ARN`
  on each run while a version sealed under the old key is in the chain the sync
  builds on. A writer's own key counts as trusted, so the old key is the one it
  needs. A full version under the new key (`sync --force`, above) ends that, for
  readers and writers both. Trusting the new key gets a writer nothing.

  An alias given as `--kms-key-id` is resolved to the key it points at now, with
  one `kms:GenerateDataKey`. A writer that seals under the alias is allowed that.
  It is resolved each time a chain is judged: up to twice a run, for `upload
  --incremental` and for `cargoship resume`. Re-pointing the alias is a move to a
  new key. The versions sealed under the key it pointed at before need that key's
  ARN trusted, as above. A manifest records the alias, not those keys, and anyone
  who seals one under another key can record the alias too. After a second move,
  a writer needs both older keys trusted, the middle one and the first, on each
  run, until a full version under the newest key.
- **Which commands refuse** (exit `1`): `restore` (also with `--dataset-id`, of the
  version it selects, and so a `dvc pull`, whose remote can't pass the flag),
  `restore jobs download`, `download`, `browse`, the archive
  shell's `get`, `cat` and `head`, `verify --deep`, and the `dvc` commands
  (`stages`, `status`, `export`). The `dvc` commands read the manifests but no
  data. They judge an encrypted version over an encrypted one, and, with a `HEAD`
  of its manifest, a plaintext version over an encrypted one against the key that
  one is sealed under. A `HEAD` that fails is refused, and no
  `--trust-manifest-key` clears it: retry, or run with credentials that may read
  the manifest. **Which
  warn:** plain `verify`, `list`, `info`, `dataset list`, `dataset versions` and
  `dataset diff`. Their exit code doesn't change. Each takes `--trust-manifest-key`.
  Plain `verify` judges each version sealed over a plaintext one by its data, as
  a read does. The `dvc` commands, `list`, `info` and the `dataset` commands read
  no data, so they judge no such version by its data, nor by the keys of the data
  below it. A planted version sealed over plaintext versions passes them under
  another key ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). A
  `dvc pull` and every other read of the data refuse it.
- **Writers** ([#2363](https://github.com/scttfrdmn/cargoship/issues/2363)): `sync`,
  `upload --incremental`, a resume of an incremental upload, and a `ghostship run`
  cycle build only on encrypted versions sealed under the key they are given
  (`--kms-key-id`, or the fleet config's `s3_config.kms_key_id`) or a key
  `--trust-manifest-key` names (a fleet config's `trust_manifest_keys`). They
  refuse any other chain before they upload anything, with one exception. The
  check takes no request. `sync` and `upload --incremental` take
  `--trust-manifest-key`, and so does `ghostship run` with `SOURCE_DIR S3_URL`. A
  fleet config lists them in `trust_manifest_keys`, in the same signed bytes as
  its `kms_key_id` ([#2416](https://github.com/scttfrdmn/cargoship/issues/2416)).
  With a config, `ghostship run` refuses `--trust-manifest-key` (exit `2`), as it
  refuses the other flags that would weaken a guard the config sets: a flag on
  the agent's host doesn't widen what the config trusts. The
  exception is `upload --incremental` and a resume of one. They skip an older
  version of the chain that their role can't read
  ([#1652](https://github.com/scttfrdmn/cargoship/issues/1652)), as with S3 access
  denied, or a KMS key the role can't use, which includes one someone else sealed
  under. They print a ⚠️ note naming it and exit `0`. That has the effect of
  deleting that version, and a read of the chain refuses it.
  - This refuses every key change between two encrypted versions that a read
    refuses. It also refuses the one the writer would create: a version sealed under
    its key over a HEAD sealed under another. Trusting the writer's own key gets
    nothing past either. The key to trust is the other one, and only if it is
    yours. A key you don't know means someone else sealed that version: the
    dataset was tampered with.
  - Data stored under a version's key is no evidence of it, since anyone who may
    seal a manifest under a key may store data under it too. So a writer also
    refuses chains a read accepts. One is a first encrypted version, over plaintext
    versions, sealed under a key that is neither the writer's nor trusted, whatever
    data it names. After a move to a new key, legitimate chains are refused too:
    pass the old key, as above.
  - A version sealed over a plaintext one is judged as a read judges it: by the
    key of each data under a KMS key at or below the plaintext version, down to
    the first encrypted version
    ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). v0.53.0's
    writers judged no key. A
    writer refuses each such key unless it is its own or trusted, and it judges the
    version it would seal over a plaintext HEAD the same way. A deletion-only
    version there whose manifest is stored under the writer's key doesn't stop
    that: the keys below it are judged too
    ([#2501](https://github.com/scttfrdmn/cargoship/issues/2501)). A plaintext
    version there whose data the writer finds missing is refused whatever is
    trusted ([#2569](https://github.com/scttfrdmn/cargoship/issues/2569)), as
    every read refuses a version sealed over it: store its missing objects
    again, or write a full version. One whose `HEAD`s S3 refuses the writer
    (403), as it refuses a write-only fleet writer each one, is judged by the
    key its manifest records, with a note: the writer can't tell whether its
    data is there, and a read that may read it checks it. Anyone who may write to the bucket can store a plaintext manifest, and the
    data it names under a key they may use (the account's `aws/s3` key among
    them), in place of a version.
    So `sync --kms-key-id K2 --encrypt-manifest` over a plaintext dataset under K1
    is refused, and passes with `--trust-manifest-key K1` on each run while the
    plaintext versions are in the chain it builds on. Reads of what it writes need
    both keys trusted (`--trust-manifest-key K1 --trust-manifest-key K2`), as for
    any change of key, where the writer names only the old one: its own key
    counts as trusted. When K1 is the account's `aws/s3` key, as under a
    bucket default of `aws:kms` with no key named, don't trust it on each run, since
    that accepts a plaintext version anyone who may write to the bucket stores under
    it. Write a full version under K2 instead (`sync --force`, or an `upload`
    without `--incremental`). Under the same key,
    turning on `--encrypt-manifest` needs nothing, an alias included. Data outside
    KMS shows no key, and neither does data stored under another key, with its
    version, before v0.44.0. Data that S3 reports stored with SSE-KMS under no
    key ID, as a store that omits the key ID reports the AWS managed key's, is
    refused, as a read refuses it, and no key trusted gets past it.
  - A writer doesn't judge an encrypted version's own data over a plaintext
    version, as a read's first sample of it does. Someone who may write to the
    bucket can store one of its chunks again under the account's `aws/s3` key.
    Reads then refuse the dataset, while writers go on building on it and exit
    `0`. Any read finds it, and no CargoShip writer stores that.
  - The manifest judged is the one the writer read, as a read finds it. A version
    read from an encrypted manifest that records no manifest encryption is refused
    first. CargoShip seals only a manifest that records it, and no flag gets past
    this.
  - A writer given no key judges each key change between two encrypted versions as
    a read does. It can't build on an encrypted version anyway: that is refused as
    weaker encryption.
  - A role that may decrypt the manifests but that S3 won't let `HEAD` the data
    needs nothing more, since the check reads no data. A minted write-only fleet
    writer never gets here: it may decrypt only through S3, so it can't read its
    manifests, and its manifest cache stands in.
  - A `ghostship run` cycle that refuses fails, and the refusal is its heartbeat's
    `last_error`. It logs what it accepted on a trusted key, and its heartbeat
    carries that as the source's `note`, naming the list that trusted it. After
    the fleet's key moves, by a config with a new `kms_key_id` or by re-pointing
    the alias it names, each cycle is refused unless the config lists the old key
    in `trust_manifest_keys`. Keep it listed until a full version under the new key exists:
    each cycle checks the chain again. The entries are key ARNs or key IDs. A
    config with an alias or anything else there is invalid, and an agent keeps
    its last-good config instead. The
    [runbook](/enterprise/ghost-ship#moving-a-fleet-to-a-new-kms-key) has the
    steps.
- **What it can't detect.** Anyone who may use the dataset's key can seal a manifest
  that the check accepts. A reader accepts a planted version that builds on no
  other version, and names only data of its own stored under the key it is sealed
  under: nothing else is read to compare it with. It also accepts one over versions
  whose data shows no key (data outside KMS whose manifest records no key, or was
  stored before v0.52.0, or that a compacted version names of its pruned
  ancestors, or data that a warning above covers), or whose manifests
  record an alias it can't resolve
  ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575), above).
  That is the same gap a plaintext manifest has, below. A writer refuses both,
  unless the planted version's key is its own or one it is told to trust. A
  change of key is trusted only when both keys are
  ([#2415](https://github.com/scttfrdmn/cargoship/issues/2415)), so trust a key
  only when you know why the dataset's key changed.
- **A version replaced by a plaintext one that names no data.** This takes no
  KMS key at all, and no reader or writer refuses it. Someone who may write to the
  bucket deletes a version's encrypted manifest and stores a plaintext one at the
  same upload ID. That manifest builds on no version, names no data, and records
  no encryption. Nothing at or below it shows a key, so a read of a version above
  it accepts it. The files that only the versions below held are left out: a
  restore of the newest version exits `0` without them. The next sync builds on
  it, exit `0`, and uploads those files again. Nothing records which version a
  version builds on, or how that one was stored, where its writer alone could
  write it. [#1505](https://github.com/scttfrdmn/cargoship/issues/1505) tracks
  such a record. Until it lands, versioning with Object Lock on the bucket keeps
  the replaced manifest
  ([immutability](/enterprise/ghost-ship#immutability-backstop-versioning-object-lock)).
- **Closing the gap.** Give readers `kms:Decrypt` on the dataset's keys only. A
  manifest sealed under any other key then fails to open. Key policies that let
  only your writers encrypt under the dataset's keys keep anyone else from sealing
  one that opens. Neither closes the gap of a version replaced by a plaintext one,
  above, which needs no key. They also close
  [#2515](https://github.com/scttfrdmn/cargoship/issues/2515)'s plant, a version
  sealed under another key over a plaintext version planted under it, for the
  commands that read no data too: its envelope fails to open. The bucket policy
  [below](#plaintext-manifests-over-kms-encrypted-data) closes its plaintext-only
  form as well.

## Plaintext manifests over KMS-encrypted data

A plaintext manifest, one written without `--encrypt-manifest`, isn't signed:
nothing in it shows who wrote it. But since v0.44.0 CargoShip stores every
manifest of an upload whose data is under a KMS key (`--kms-key-id`) under that
same key, and storing an object under a key takes the right to use it. So since
v0.51.0 a reader checks how the manifest object is stored before it trusts it
([#1560](https://github.com/scttfrdmn/cargoship/issues/1560),
[#1581](https://github.com/scttfrdmn/cargoship/issues/1581)).

- **What it refuses.** Data stored under a KMS key, read through a plaintext
  manifest that isn't stored under that key and was written since the v0.44.0
  release. That's what someone who can write to the bucket but can't use the key
  leaves behind when they replace an encrypted manifest with a plaintext one, say
  one that leaves files out. A manifest written before the v0.44.0 release gets a
  warning instead, since CargoShip stored them that way then.
- **What `dataset prune` does with one.** Since v0.55.0, before it plans
  anything, in a dry run too, prune judges each version it keeps, and the
  versions each builds on, as `sync` judges the chain it builds on. It refuses
  one a read refuses: exit `1`, nothing changed
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). Before, a
  plaintext version planted at a dataset's head with `s3:PutObject` alone,
  recording files deleted, was kept and compacted. Prune stored the compaction
  under the dataset's key, with the operator's credentials, and deleted those
  files' data for good. Readers then trusted the compaction, so `verify --deep`
  passed. The compaction reads the chain again before it stores anything, and
  judges it again unless each manifest is the object judged, by its ETag: only
  then does it read again the objects the judgment of the chain reads. Either
  way, just before it stores, it reads again how these are stored: the objects
  the compaction names whose key it reads (up to three in each upload root, and
  each version's at the prefix root), and the one that shows how to store it,
  so data stored over after the plan is judged as it is then. It
  is stored under the KMS key of the data a read of it judges it
  by, or, when none of its data is under one, as its manifest is stored, with
  that object's algorithm (`aws:kms:dsse` too) and Bucket Key setting. Where
  none of the data it names is found under a KMS key, none found and none
  named too (as for a version that tombstones every file), and that
  manifest is under a key that is none of the operator's, prune refuses
  before it stores anything, in a dry run too, and names the key. The
  operator's keys are those `--kms-key-id` names (repeatable, or
  comma-separated), the config file's `storage.kms_key_id`, which the flag
  adds to, and the bucket's default encryption's. Only whoever stored that manifest vouches for that key,
  and the compaction, the one manifest of the versions prune deletes, and its
  backup could be read only while that key's owner let you
  ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)). So it
  refuses, too, to store the `.pre-compact.bak` backup of the version's
  manifest, stored as that manifest is, under a key none of the compaction's
  data is under, unless the operator vouches for it. After a change of key,
  as when `sync --kms-key-id NEW` runs while `storage.kms_key_id` still names
  the old key, prune so refuses a version with no data of its own, as a
  deletion-only sync writes, stored under the new key over data under the
  old: vouch for the new key with `--kms-key-id NEW`, or set
  `storage.kms_key_id` to it. Prune reads
  the bucket's default encryption then (`s3:GetEncryptionConfiguration`), and
  resolves an alias with `kms:DescribeKey`, or, where that fails, by a
  data key generated under it (`kms:GenerateDataKey`, which a store under the
  key takes anyway), as sync does. The AWS managed key `alias/aws/s3`, a
  bucket's default with no key named, resolves by `kms:DescribeKey` alone. A
  read of the default that fails other than by S3's refusal, as a throttle
  past the SDK's retries, is the run's error, exit `1`, and refuses no key,
  and so is a resolve of an alias that fails other than by KMS's answer
  about the key (not found, access denied, a key state or key store that
  refuses it, or a request KMS rejects as invalid), as a throttle, a 5xx, an
  expired login or a TLS error does, where no other key vouches.
  A run with
  `--trust-plaintext-manifest` refuses the same way for the manifest it
  stores the compaction as, and for the version's own, which the backup is
  stored as, and for the latter where the key of the data can't be shown
  (data stored over, or a HEAD S3 refused) too, and for either where nothing
  shows that key, as for a chain whose newest version is sealed. That data is the compaction's own, under its upload's root,
  which vouches for the older versions' data under another key. That key is
  taken only where the base of the chain, the version it is built from, shows
  its data under it too, or the operator vouches for it, as above, or
  `--trust-manifest-key` names it. A version planted over the dataset by
  anyone who may store an object under the prefix, with its own data and its
  manifest under a key of theirs the operator may use, had the compaction and
  its backup stored under that key with the operator's credentials, readable
  only while its owner let you
  ([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)). Only the base
  predates what may be planted over it: a key an intermediate version alone
  shows may be a planter's too, who can plant two. Prune refuses otherwise,
  exit `1`, before it changes anything, in a dry run too, naming the key, the
  version and its chain's base. After `sync --kms-key-id NEW` without
  `--force`, or a move of the dataset into KMS, the next prune that compacts
  needs `--kms-key-id NEW` or `--trust-manifest-key NEW` once: the compaction
  is then its chain's base. A compaction
  with no data of its own under a KMS key, as one of a deletion-only version,
  vouches for none, and a read judges each object by the key it is stored under. So
  prune refuses one over data under more than one key, as after a change of
  key, before it stores anything, in a dry run too: write a full version
  (`sync --force`) first. The key the manifest's content records isn't used:
  whoever wrote the manifest chose it. Nor is it when a compaction is undone,
  or stored again over its undo
  ([#2655](https://github.com/scttfrdmn/cargoship/issues/2655)). The undo
  stores the version's manifest as it was stored when prune read it, and so
  do its `.pre-compact.bak` backup and the copy that records the compaction
  checked: stored under the data's key, the backup of a manifest a read
  refuses would read as genuine once put back. The compaction stored again
  is stored as it was first. A prune that can't tell
  how to store a compaction, as when the data that shows its key was stored
  over since its manifest, refuses before it stores anything, in a dry run
  too. Each object a compaction is judged by is judged by S3's date of it,
  as a version's own data is: one stored over since its version's manifest
  shows no key.
  `--trust-plaintext-manifest` prunes such a chain anyway. A flag's effect is
  per run, and never launders: the compaction it then stores is stored as the
  manifest of the version the flag let through was, an older version's too
  under a genuine head, never under a key of its data, so readers still refuse
  it without the flag; over data under more than one key too, which prune
  refuses without the flag. Where that manifest is under the key, or one of
  the keys, of the compaction's data, or one that can't be shown (data stored
  over, or a HEAD S3 refused), the compaction is stored with SSE-S3; where S3
  reports no
  encryption for it, or a HEAD fails otherwise, prune refuses. Pass the
  flag only once you know the manifest is genuine.
- **A full version planted at the head.** A version planted with
  `s3:PutObject` alone that builds on no version, names no files or files
  stored outside KMS, and records no key is the gap above: a read can't tell
  it from a genuine one, so the judgment passes it. It took a `--keep-last`
  slot, and `prune --keep-last 1 --force` deleted the data of every version
  below it and exited `0`. Since v0.55.0, before it changes anything, in a
  dry run too, prune refuses (exit `1`) to delete the data of a version it
  removes that no version it keeps builds on, where that data is under a KMS
  key that a chain it keeps doesn't show: none of the data of any of its
  versions is found under that key
  ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)). Each key is
  the one S3 reports the data stored under, never the one a manifest records.
  After a genuine key rotation (`sync --force --kms-key-id` naming a new key),
  `--trust-manifest-key` with the new key's ARN or ID lets the prune go on,
  and `--trust-manifest-key none` does after a move of the data out of KMS. The
  flag is that run's word alone: it stores nothing differently, and the next
  run judges the kept versions again. A version a kept version builds on is
  judged in that chain, as above, so a key change by `sync --kms-key-id`
  without `--force` prunes as before, and data a version it keeps names, which
  it keeps, refuses nothing. Data that only another dataset's manifest under
  the prefix names, which prune keeps too, is judged as if deleted: prune asks
  that manifest again only once it has compacted, by when one stored over
  meanwhile may name nothing. So when a dataset shares data with another, as
  after an earlier prune split one in two
  ([#1022](https://github.com/scttfrdmn/cargoship/issues/1022)), and the kept
  versions show another key, the prune needs `--trust-manifest-key`. Where S3
  refuses a HEAD of a removed
  version's data (no `s3:GetObject` on it), or the data was stored over since
  its manifest, the key its manifest records is taken. Where that is so of a
  kept version's data, the key its manifest records is only its writer's
  word, so prune refuses unless `--trust-manifest-key` names it, or `none` for
  one that records none, in a chain that shows no key and had no other HEAD
  fail: `none` vouches for no chain whose data is found under a key. So a
  role without `s3:GetObject` on a KMS dataset's data needs
  `--trust-manifest-key` with the dataset's key on each prune that removes a
  version below a full version. A key a manifest records by an alias, as
  `sync --kms-key-id` records one as typed, is compared by the key the alias
  points at now, which prune asks of `kms:DescribeKey`, once a run, only where
  it takes a manifest's record, as above. That permission is optional: without it, the alias matches
  only itself, and `--trust-manifest-key` naming the alias exactly as recorded
  (`alias/<name>` or its alias ARN) vouches for the alias as the manifest records it, not for the key it points
  at today. Prune HEADs the data it deletes of each removed version that no
  kept version builds on, whatever its manifest records, which a planter can
  write: a HEAD or two in each upload root that data is in, as a compacted
  version names its pruned ancestors' data in theirs, up to 16 at once, which
  takes `s3:GetObject` on that data. One that fails, for any reason, takes the key that version's
  manifest records, and neither refuses the prune nor ends it on its own;
  prune warns on stderr with how many versions it took so. **Without
  `s3:GetObject` on the data, the check reads only the manifests' records,
  which anyone who may store an object under the prefix can rewrite:** a
  removed version's record rewritten to name no key gives it nothing to
  refuse over. Grant `s3:GetObject` on the data for it to see the data's
  keys. A HEAD of a kept version's data that fails otherwise is the run's error. The
  check assumes the data objects it HEADs aren't stored over: someone who may
  store over a version's data destroys that data without prune
  ([#1505](https://github.com/scttfrdmn/cargoship/issues/1505)). So storing
  over a removed version's data, outside KMS, or so that a HEAD reads it
  stored over and the key a manifest stored again records is taken, is
  outside what it guards, which is prune deleting genuine data on a planted
  head's behalf.
  **A dataset whose data isn't under a KMS key stays the
  [#1505](https://github.com/scttfrdmn/cargoship/issues/1505) gap:** a
  planted full version there shows no key any more than a genuine one does,
  and prune keeps it and deletes the data below it, as before. Only versioning
  with Object Lock on the bucket keeps that data
  ([immutability](/enterprise/ghost-ship#immutability-backstop-versioning-object-lock)).
- **What `dataset prune` deletes.** A version's manifest names the objects
  prune deletes with it, and a manifest planted under the prefix with
  `s3:PutObject` alone can name any object of the bucket. Before v0.55.0, a
  plant stored over an older version had `prune --keep-last 1 --force` delete
  the objects it named, another upload's manifest too, and exit `0`
  ([#2662](https://github.com/scttfrdmn/cargoship/issues/2662)). Since
  v0.55.0 prune judges each object it would delete that is outside the
  `uploads/<id>/` of every version it removes, that no other manifest under
  the prefix names, and that S3 stores, at the key a manifest names or at
  another key prune deletes such an object at: its copy under the
  prefix with its `//` collapsed. So it does at the key a release before
  #1637 read a chunk at, for a chunk in those roots, when that key is outside
  them and the chunk isn't at its own key: a version planted at a bucket root
  that claims an old format and the bucket `uploads/<its id>` named any object
  of the bucket that way
  ([#2734](https://github.com/scttfrdmn/cargoship/issues/2734)). Before it
  changes anything, in a dry run too, it refuses (exit `1`) over each such
  object in no upload's root. Another upload's object, its manifest object or
  one in the root of an upload whose manifest, final or partial, is stored
  there, at any depth under the prefix, as another dataset's at
  `<prefix>/<sub>/uploads/<id>/` is, it never deletes and refuses no prune
  over: it lists it as Not deleted and prunes the rest. A direct upload before v0.31.0 stored each file at
  `<prefix>/<path>`, and a `balance --execute` of a release from v0.42.0 to
  v0.51.1 stored the chunks it made at the key such a release read them at,
  under the prefix `uploads` or in a bucket named `uploads`: once you have
  checked that the manifests are genuine, `--allow-outside-objects` deletes
  those in no upload's root with the versions and names each, as `delete`'s
  flag of that name does
  ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653)). Before
  v0.55.0 prune deleted such a balance's chunks without the flag, which let a
  version planted under a prefix that ends in `/uploads` name
  `<prefix>/<id>/shard-N/chunk-rebalance-M.tar.zst`, in the root of upload
  `<id>` of the dataset one level up, and have prune delete it when that root
  holds no manifest, as a compacted version's doesn't
  ([#2769](https://github.com/scttfrdmn/cargoship/issues/2769)). Since
  v0.55.0 no flag deletes an object in an upload root, `<base>/uploads/<id>/`
  in any spelling (`q/uploads/`, and as a key with an empty segment spells
  it, `q//uploads/`, `/q/uploads/` and `/q//uploads/`, where a release
  before v0.58.0 could store the dataset) and at any depth: it may be the data of a
  dataset at `<base>`, as a version a prune compacted still reads its
  ancestors' chunks in their roots once their manifests are gone, which
  nothing short of a GET of each of its manifests tells apart. Prune leaves
  such an object in place, flag or not, refuses no prune over it, and lists
  it as Not deleted with its key and the root it is in. It gives no command
  that deletes it: a version that names another upload's objects may have
  been planted by anyone who may write under the prefix, to have a live
  dataset's chunk listed, so check who wrote the versions that name one
  before you remove it by hand. The prune still exits `0`, and says so on
  stderr too, as a warning that names the first such object, for a
  scheduled `prune --force` that checks only its exit code
  ([#2795](https://github.com/scttfrdmn/cargoship/issues/2795)).
  It lists only the object's own root, to tell whether a manifest is stored
  there, and no tree, so no LIST of another prefix, which a policy scoped to
  this one may refuse, stops it. The cost: any key with `uploads/<segment>/`
  in it, whatever the segment, is in an upload root, so prune deletes no such
  object outside the prefix's own `uploads/` trees, and lists it. That is a
  direct upload's file before v0.31.0 under a source directory named
  `uploads` (`<prefix>/web/uploads/logo/x.png`), and, under the prefix
  `uploads`, whose keys are all in the bucket root's `uploads/<x>/`, a direct
  upload's files in any directory and such a balance's chunks, a genuine
  balance's too. It never
  deletes another upload's object, in the root of an upload whose manifest is
  stored there, or that manifest: it leaves them in place and prunes the
  rest. An object another manifest names is kept, as before. One in the root
  of an upload that holds no manifest is taken for a version an earlier prune
  removed, whose objects the version it compacted names, and is deleted;
  prune asks that again just before it deletes. Such a root could also be a
  run's that hasn't saved its first manifest, which nothing tells apart. Each
  object is judged at every key prune deletes it at, not only the one its
  manifest names: one S3 stores at a key in another upload root, as a
  balanced chunk's key from before #1637 under a prefix that ends in
  `/uploads` is in a root of the dataset one level up, is kept as one in that
  root is. Before v0.56.0 prune judged none of the objects inside the
  `uploads/<id>/` of the versions it removes, so a version that names a key in
  the root of an upload stored inside one of them, at
  `<prefix>/uploads/<id>/inner/uploads/<other>/`, had prune delete it
  ([#2935](https://github.com/scttfrdmn/cargoship/issues/2935)). Since v0.56.0
  it refuses (exit `1`), in a dry run too, and changes nothing, when an object
  it would delete is in, or beside, such a root that holds a manifest-named
  object, a chunk, or a file under `files/` (what a direct upload that
  hasn't saved its first manifest holds,
  [#2964](https://github.com/scttfrdmn/cargoship/issues/2964)), and names
  each root. What names that file doesn't matter, as a planted version can
  name each one, unless the root is in the own `files/` of a direct version
  prune removes, where a tree of its own may hold `uploads/<x>/files/`. The root and the prefix beside it are matched with their `//`,
  `.` or `..` collapsed too, where a direct upload before v0.52.0 to a
  prefix such as `x//y` stored its files. The refusal gives the commands
  that check each root it names
  ([#2982](https://github.com/scttfrdmn/cargoship/issues/2982)):
  `cargoship list` reads only a final manifest, so a root it can't read may
  still hold an upload that is still running, or was interrupted, and
  `aws s3 ls --recursive` lists the objects there and when each was
  written, but no multipart upload that hasn't completed, which
  `aws s3api list-multipart-uploads` lists. Wait if anything is recent.
  `--allow-nested-uploads` prunes as v0.55.0 did.

  Since v0.58.0 prune judges and deletes each object at its one key alone
  ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)): a manifest
  that records a prefix that isn't canonical, or a key in another form (a
  copy or file under the prefix with its `//` collapsed, a chunk at its key
  before #1637, a direct file at `<prefix>/<path>` from before v0.31.0), is
  refused as the format floor refuses what a release before v0.58.0 wrote,
  so what this item says of those keys no longer arises.
- **A plaintext version over an encrypted one.** Since
  [#2232](https://github.com/scttfrdmn/cargoship/issues/2232) a plaintext
  version that builds on a version whose manifest is encrypted is judged against
  that version's data, the dataset's key, not against its own data. No CargoShip
  writer stores such a version: `sync` refuses to since v0.46.0, and
  `upload --incremental` and `resume` since v0.52.0. So one stored under another
  KMS key is refused, whatever key that is, and so is one that names an
  encrypted version's objects. One stored under the dataset's key is accepted.

  It is also judged against the key that version's envelope is sealed under
  ([#2415](https://github.com/scttfrdmn/cargoship/issues/2415)). That version's
  data, and the key its manifest records, are whatever its writer chose. The
  envelope's key is the one KMS authenticates. A plaintext version stored under
  another key than the envelope's is a change of key, whenever it was written.
  Readers refuse it, naming both keys, until `--trust-manifest-key` names both,
  as for a change between encrypted versions
  ([above](#encrypted-manifests-and-the-key-they-are-sealed-under)). That is what
  an `upload --incremental` without `--encrypt-manifest`, by a release before
  v0.52.0, stored after a key change. v0.53.0 gave that version a warning only,
  and checked its data alone. So someone who may seal under another key could
  store the encrypted version below it again, naming no data: v0.53.0's reads
  passed with no flag, and a restore left that version's files out. One
  written before v0.52.0 under the envelope's key, but not the data's, still
  gets a warning. One written before v0.52.0 that records no data key, as an
  `upload --incremental` without `--kms-key-id` stored it and its data under the
  bucket's default key, is refused like any change of key when that default is a
  KMS key. The refusal says so, and what trusting the bucket's default means when
  it is the account's `aws/s3` key
  ([recovery](/reference/recovery#an-encrypted-manifest-sealed-under-another-key)).
  One written before v0.44.0 that records its data key is judged by that key, not
  by how its manifest is stored: those releases stored its manifest under the
  bucket's default encryption, a KMS key or SSE-S3, whatever its data's key. So a
  dataset under one key throughout passes, with the v0.44.0 warning, and a move
  from K to K2 then needs K and K2 trusted. An encrypted version below it stored
  again under another key is refused, in a bucket whose default is SSE-S3 too. S3
  dates the manifest, and its date can't be set back, so a version stored since
  is judged by how its manifest is stored. One of that age that records its data
  key as an alias (`--kms-key-id alias/…`) names no one key to compare with the
  envelope's, so the encrypted version below it is refused until its own key is
  trusted. Check that key's ARN is one the alias named while the dataset was
  written: first by S3's dates (`aws s3api head-object` on one of the plaintext
  version's own data objects shows, as `SSEKMSKeyId`, the key the object is stored
  under, which is the key the alias named then only if that version's upload
  stored it: its `LastModified`, which can't be set back, must be no later than
  the date the refusal gives, when that version's manifest was stored. One dated
  later was stored again since and shows nothing, and one stored again under the
  key the refusal names is a sign of tampering, unless you copied it in place
  yourself, as the [recovery](/reference/recovery#data-uploaded-before-v0-43-0-or-v0-44-0-isn-t-stored-as-you-asked)
  steps for #946 and #1000 do), or by the alias's history (`aws kms describe-key
  --key-id alias/… --region REGION`, and CloudTrail's `UpdateAlias`,
  `DeleteAlias` and `CreateAlias` events, which its Event history keeps for 90
  days). Then pass it to `--trust-manifest-key`. If it
  is no key the alias named, someone else stored the encrypted version again
  ([recovery](/reference/recovery#an-encrypted-manifest-sealed-under-another-key)).
- **What `lifecycle tag-existing` tags.** Every lifecycle rule that selects
  the chunk tag transitions or expires what carries it, and tag-existing tags
  what the manifests under the prefix name. Before v0.55.0 it tagged every
  key a manifest names, and a chunk's pre-#1637 key when the chunk isn't at
  its own, so a manifest planted under the prefix with `s3:PutObject` alone
  had the operator's tag-existing tag any object under the prefix, or, from a
  bucket root, any object of the bucket, and exit `0`
  ([#2770](https://github.com/scttfrdmn/cargoship/issues/2770)). Since
  v0.55.0, before it tags anything, in a dry run too, it judges each object
  it would tag outside the roots of the uploads whose manifests name it
  (their `uploads/<id>/`, in either form; an object in another upload's
  root that its manifest doesn't name is outside them), by every key S3
  stores it at: the
  key a manifest names, and each other key restore reads it at; a direct
  file's copy a resume kept is judged as an object of its own, not with the
  file. The worst of them decides, and no `uploads/`
  tree is listed to decide it, but each judged object costs a tag read (a
  `GET`) per other key of it outside the naming upload's roots. A key is
  taken as not stored only when S3 answers NotFound, or that its current
  version is a delete marker (`405 MethodNotAllowed` with
  `x-amz-delete-marker: true`, as a balance that deleted a prior key in a
  versioned bucket leaves it): one whose tags S3
  denies reading, as a policy that denies `s3:GetObjectTagging` on another
  dataset's `uploads/` does, keeps the object, as it may be stored there.
  S3 denies a read of a key that doesn't exist too, where the caller's
  `s3:ListBucket` doesn't reach. So `--allow-outside-objects` tags such an
  object, reading the denied key as not stored: with it you vouch that the
  object isn't stored there. A key S3 is found to store it at is judged as
  any other. So is one in a root S3 denies listing, where whether another
  upload's manifest is stored can't be told: it is kept, and the flag tags
  it, reading the root as holding none. Since v0.58.0 tag-existing reads
  no `/p/uploads/<id>/` spelling of a key, where no release since writes:
  it lists one key in each of `p//uploads/`, `/p/uploads/` and
  `/p//uploads/` first, and refuses, tagging nothing, while one holds an
  object or S3 denies that listing, as it denies a role scoped to
  `s3:prefix` `p/*`, flag or not
  ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)). Every
  spelling of the root is listed first (under the prefix with its `//`,
  `.` or `..` collapsed or not), and one that holds a manifest keeps the
  object whatever S3 denied
  of the others, flag or not: a denial of one spelling's LIST read
  as a denial before the spelling that held another dataset's manifest was
  listed, and the flag tagged that dataset's chunk. Any other failure to read or list keeps it, flag or
  not, and fails the run, naming the error: such a failure, a throttle
  (`503 SlowDown`) or a 5xx, kept the object and exited `0`, so a scheduled
  run that checks only its exit code took a throttled run for done, where
  v0.54.0 exited `1` (#2864). Tagging is idempotent, unlike a prune's
  deletes, so each object is judged on its own: one that isn't provably the
  naming upload's is kept untagged and named, with why, in the report and in
  `--json`'s `kept_objects`, and the rest are tagged. The run exits `1` only
  when `--allow-outside-objects` would tag a kept object that doesn't
  already carry the tag, as prune refuses only where its flag changes what
  it deletes, or when a read failed to judge a kept object, as above
  (`"unjudged": true` in `kept_objects`); the error names the first such
  object, quoted. One no flag
  tags fails nothing, as no flag changes what is done with it, and neither
  does one already tagged, by hand once checked or with the flag: either
  exited `1` every run, with nothing to clear it. Nor does a resume's copy
  in the naming upload's root under the prefix collapsed that S3 denies
  listing, as it does a role whose `s3:ListBucket` reaches the prefix as
  typed alone, which before v0.55.0 had such a copy said and left
  untagged, and exited `0`. A direct file there still fails the run, as it
  did before v0.55.0. The flag tags either, reading the root as holding no
  manifest, and vouches for a denial at any key of an object, whether or
  not it decided the object's verdict. When none of the kept objects fails the run, they are summed up on stderr
  as a warning, as a failing run's error sums them up, and `--json`'s
  `kept_other_uploads` counts those no flag tags, `0` included, for a
  scheduled run that checks only its exit code (#2795). A resume's copy under the
  prefix with its `//`, `.` or `..` collapsed that no flag tags, as in a
  root that holds a manifest, is named in `kept_cleaned_copies`, as before
  v0.55.0. A version that names another upload's objects may have been
  planted by anyone who may write under the prefix, which the report says:
  find out who wrote the manifests that name a kept object before you tag
  it by hand.
  - **Tagged.** An object in the naming upload's roots, or in an earlier
    version's that names it, but not in another spelling of their roots,
    as `/p/uploads/<id>/`, which no release since v0.58.0 writes: there it
    is kept while a manifest is stored there, and tagged only with the flag
    while none is (below). Nor in their root
    under the prefix with its `//`, `.` or `..` collapsed, `x/y/uploads/<id>/`
    under `x//y`, where a direct upload before v0.52.0 stored its files, and
    a resume kept copies of them: a direct upload to `x/y` stores its files
    there too. It is judged as a root of the prefix's own: kept while
    another upload's manifest is stored in any spelling of it, and tagged
    only with the flag while none is.
  - **Tagged only with `--allow-outside-objects`.** An object none of whose
    keys is in any upload's root, in any spelling, as a direct upload before
    v0.31.0 stored each file at `<prefix>/<path>`, and a `balance --execute`
    of a release from v0.42.0 to v0.51.1 in a bucket named `uploads` stored
    the chunks it made; and one in such a root under the prefix that holds no
    manifest: an upload still storing has saved none yet, and a version
    `dataset prune` compacted names its pruned ancestors' objects there. A
    compaction is recorded in the manifest, or in the backup beside it, which
    a planter writes as it writes the keys, so a recorded one tags nothing
    without the flag: a plant claiming one had an upload's chunks tagged
    while it was still storing. And one in another spelling of the naming
    upload's roots, as `/p/uploads/<id>/`, that holds no manifest. And one in the naming
    upload's root under the prefix collapsed that holds no manifest: a
    direct upload to `x/y` still storing has saved none yet, and a version
    planted under `x//y` at its ID names its files; the files a direct
    upload before v0.52.0 stored there, and the copies a resume kept of
    them, now need the flag. And one with another key whose tags S3
    denies reading, or in a root S3 denies listing (above). Check first that the manifests are genuine: with the flag you also
    vouch that nothing is storing to the prefix, or to it collapsed, so
    don't pass it while a fleet writer stores there.
  - **Never tagged.** An object in the root of an upload under the prefix
    whose manifest can't be read, or that holds another upload's manifest,
    final or partial; and one in the root of an upload in another dataset's
    `uploads/` tree, nested in the prefix, beside it, its parent's, or
    rooted (`/p/uploads/`, `/p//uploads/`), in any spelling of its key (rooted, and under the prefix with its `//`, `.` or
    `..` collapsed or not), whatever that tree's other roots hold. That
    includes the genuine layouts
    ([#2769](https://github.com/scttfrdmn/cargoship/issues/2769)) of a chunk
    a balance before #1637 stored under the prefix `uploads`, at
    `uploads/<id>/…`, and of a file a direct upload before v0.31.0 stored at
    an upload-shaped path: a planted manifest places such a key by the prefix
    and bucket it records, and what is there can't be told apart from
    another upload's. This errs to keeping data untransitioned: such an
    object is billed at its storage class until it is removed, or tagged by
    hand once checked.

  Since v0.58.0 tag-existing judges and tags each object at its one key
  alone, reads no other key of it, lists no root under the prefix with its
  `//`, `.` or `..` collapsed, and reports no `kept_cleaned_copies`
  ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)): a manifest
  that records a prefix that isn't canonical, or a key in another form, is
  refused as the format floor refuses what a release before v0.58.0 wrote.
  What the items above say of a key other than the one a manifest names, of
  the prefix collapsed and a resume's copies there, of a chunk before #1637
  and of a direct file from before v0.31.0 no longer arises.

  An object that already carries the tag is judged as any other, every run:
  one skipped unjudged was tagged once its tag was removed, or it was
  overwritten, before the tagging pass. So the objects only the flag tags
  are named each run, with the tag they carry, which tag-existing never
  removes, and fail nothing once they carry it.
- **What `balance` does with one.** Since v0.55.0 `balance --execute` and its dry
  run judge the upload's version chain as `sync` judges the chain
  it builds on, before they plan or write anything
  ([#2614](https://github.com/scttfrdmn/cargoship/issues/2614)). `--execute`
  refuses a chain a read refuses: exit `1`, nothing
  changed. A dry run shows its plan or report, says the run would be refused,
  and exits `1`. Before, balance refused an upload under a KMS key only by what
  its manifest's content records (#903). So a manifest stored again with
  `s3:PutObject` alone, its encryption left out, had balance rewrite the files
  it names into new chunks outside KMS and delete the chunks under the key. `--trust-plaintext-manifest` and `--trust-manifest-key`
  take such a chain as readers take it. Pass either only once you know the
  manifest is genuine. A flag's effect is per run, and never launders: a run
  either flag let a manifest through stores the rebalanced
  manifest as that manifest was stored, not under its data's key, so a read
  without the flag refuses it after as before. And balance doesn't write on
  data stored under a KMS key on a manifest a read refuses: `--execute`
  refuses it when `--trust-plaintext-manifest` let the manifest through, since
  it writes its new chunks as the bucket stores objects by default. Nor does
  it write them apart from that manifest: such a run's `--execute` refuses
  when the bucket's default is SSE-KMS or DSSE-KMS and the manifest isn't
  stored with it under its key, as the new chunks would be under the key and
  the manifest outside it, which every read after, and balance without the
  flag, refuses. A run the flag let nothing through is as one without it. A version the upload builds
  on is read as `sync` reads it (#2486). One that
  isn't there, or isn't a manifest the chain can use (its bytes, read in full,
  aren't one, or it records another upload or dataset), is refused, as `sync`
  refuses it, and no flag gets past that. Anything else that stops a read of
  one, as when S3 or KMS refuses or throttles it, or its response is cut
  short, says nothing of the manifest: the run fails with that error, exit `1`, a
  dry run too, and no refusal. So does a
  failed HEAD of how its data, or a manifest a trust flag let through, is
  stored, where nothing is refused; a HEAD of its data S3 denies is judged by
  the key its manifest records, as a read judges it.
- **Chunks `balance` moves.** The guard judges an upload by a few of its
  objects. Since v0.55.0 `balance --execute` also judges every chunk it moves
  files out of, by the HEAD that reads its storage class before it writes
  anything, and refuses, exit `1`, one stored
  under a KMS key its new chunks wouldn't be stored under: it writes them as
  the bucket stores objects by default, which it reads then
  (`s3:GetEncryptionConfiguration`), resolving a key that default names by an
  alias, or the AWS managed `aws/s3` key it stands for when it names none,
  with `kms:DescribeKey`, once a run. A dry run says `--execute` would refuse,
  and exits `1`. One that can't tell, as when S3 fails a read or the role may
  not make it, says the storage class is unknown, and why, which `--execute`
  would fail on, and goes on to say every refusal it found. A signal
  interrupts it (exit `130` or `143`), as it does `--execute`. An upload whose first chunks are outside
  KMS and the rest under a key, as a resume before v0.51.0 that added the key
  left one (#1527), had the rest rewritten outside the key, and the originals
  deleted.
- **Chunks that aren't the upload's.** A manifest rewritten with
  `s3:PutObject` alone, as the #1505 gap lets a plaintext one through the
  guard, can name as the upload's own a chunk of another dataset: one at a
  deeper prefix, or one in the root of an upload stored inside this upload's
  root. Before v0.57.0 `balance --execute` moved that chunk's files into the
  upload and deleted it once it was vacated, exit `0`, and the other dataset
  could no longer be restored
  ([#3010](https://github.com/scttfrdmn/cargoship/issues/3010)). Since
  v0.57.0, before it plans, it places each chunk the manifest names as the
  upload's own as `delete` and `dataset prune` place what they remove (#2653,
  #2662), and refuses, exit `1`, nothing read or written, one outside the
  upload's own `uploads/<id>/`. It refuses one in it too whose key balance
  reads it at is in the root of another upload whose manifest is stored there,
  or in, or beside, an upload root nested in the upload's own, or in an upload
  root outside it that the chunk is read in, that holds what CargoShip writes
  in one, as an upload still storing its first chunks there does before it
  saves its manifest (#2877); outside, a multipart upload counts too. What
  such a root outside holds of what a run writes there, a chunk exactly as a
  run names one (`shard-N/chunk-M` or `shard-N/chunk-rebalance-M`, N and M
  without leading zeros, `.tar.zst` or `.tar`), or a multipart upload of a balance's chunk, may instead be the
  upload's own leftovers, from a balance that failed before #1781, or the
  chunks a balance since v0.57.0 vacated there and kept, which can't be told
  from another upload's under the same ID. So the refusal names every one,
  with the command that checks it, and the keys there the upload reads, to
  keep ([#3079](https://github.com/scttfrdmn/cargoship/issues/3079)). It says
  to keep each chunk too, with no command that removes it: another upload, or
  a dataset's compacted version, may still name one a balance vacated there
  (#2781), so such an upload isn't balanced while they are there. Only for a
  multipart upload of a balance's chunk does it give a command. Only a balance
  writes such a key, and since #1637 in its own root, so one there was begun
  by a release before #1637. The refusal says how to tell it is a leftover
  (when it began, and who began it, by `list-multipart-uploads` and
  CloudTrail's `CreateMultipartUpload` events), and to leave them all if any
  isn't, or if that can't be told. Only then does it give the command that
  aborts each, by its exact key and upload ID; an abort removes no stored
  object. A file under `files/` or a manifest there, or a multipart upload of
  one or of an upload's chunk, which no balance writes, is another upload's,
  and refuses it outright, even where the manifest reads a chunk, as no
  CargoShip manifest does. So does a multipart upload open at a key the
  manifest reads a chunk at, and an object or a multipart upload at any other
  key, or whose key or upload ID holds a control character or isn't UTF-8,
  which the refusal shows escaped, on one line, with no command (#3079). The
  refusal names the first ten of those, and gives no command that removes
  them. A multipart
  upload elsewhere counts as an object at its key does. Before v0.58.0 the
  key balance read a chunk at was its own when S3 listed it there, and
  otherwise its key before #1637, where it might read it, and `--execute`
  checked again, before it wrote anything, any other key S3 then gave a chunk
  at. Since v0.58.0 balance reads each chunk at its one key alone
  ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). It
  lists those roots to tell. Its dry run says `--execute` would refuse, and
  exits `1`. A listing that fails refuses too, naming the prefixes
  `s3:ListBucket` must cover. The refusal names each chunk and the root it is
  in, and says how to tell whether the manifest is genuine, and what each root
  holds. No flag gets past it: no upload needs a balance. And just before it
  deletes the chunks it vacated, it keeps any outside the upload's own roots,
  as one v0.57.x read at its key before #1637 was (since v0.58.0 balance
  reads each chunk at its one key alone, #3168), where another upload or a
  dataset's compacted version may store an object (#2781), and any in, or
  beside, an upload root nested in them that holds what CargoShip writes in an
  upload's root, as `delete` and `dataset prune` do, and all of them when it
  can't list those roots. It names each, with the commands that check it,
  before any is removed by hand: the rebalanced manifest names none of them,
  so no later balance deletes them.
- **What that check can't see**
  ([#3079](https://github.com/scttfrdmn/cargoship/issues/3079)). It judges a
  chunk by the keys the manifest says it reads, and by what the roots that
  tell hold when it lists them. So three cases get past it, each a known
  limit:
  - A manifest planted under the upload's ID can name exactly the chunks that
    an upload still storing in a root outside has written there. Those chunks
    are then the keys it reads. The planted manifest gets past the check
    until that upload stores anything else there: a manifest, a file outside
    `shard-N/`, or a multipart upload. Once it does, the balance refuses.
  - Something stored where a chunk is read after the check lists that root,
    and before the balance's writes finish, isn't seen. The check before the
    plan lists once. The check at a read lists again only for a chunk read
    away from its own key.
  - The check at the read lists an upload root nested in the upload's own by
    the read key as it is. It misses one that is beside that key only once
    `path.Join` cleans the path, if that root appears after the plan. Direct
    uploads before v0.52.0 stored roots that way. The check before the plan
    lists the upload's roots whole, so one there by then is seen.

  None of these lets a balance delete another upload's chunk unseen. The look
  just before the deletes lists the upload's roots whole again, and keeps a
  vacated chunk in, or beside, a nested root that holds what CargoShip writes
  in one by then. It also keeps every vacated chunk outside the upload's own
  roots. What these cases can do is have the rebalanced manifest name another
  dataset's files as the upload's own. So before `balance --execute`, check
  three things:
  - The manifest is genuine. `aws s3api head-object` on it shows when it was
    last written, and CloudTrail's `PutObject` events show who wrote it. Its
    last writer should be your own upload, sync or balance.
  - Nothing else writes while the balance runs, under the upload's root, or,
    for an upload under the prefix `uploads`, under the bucket root's
    `uploads/<id>/`. That includes another upload, sync or balance, a release
    before v0.52.0, and any other tool.
  - You ran `--dry-run` first.
- **Data stored over since its manifest.** A version is judged by the first of
  its data objects found (of up to three it samples). One outside KMS shows no
  key. So someone who can write
  to the bucket could store junk over an older version's first object, outside
  KMS, to erase the evidence of its key. They could then plant a version over it
  that leaves files out. Genuine data is stored before its manifest. So since
  [#2397](https://github.com/scttfrdmn/cargoship/issues/2397), an object outside
  KMS that S3 dates after its version's plaintext manifest counts as stored over,
  and the next object is judged instead. Sometimes every object found was stored
  over while a KMS key is the version's: its manifest records one, or is stored
  under one. So it is when the search goes on past an object outside KMS (below)
  and finds no object under KMS but some stored over, though the first predates
  the manifest, as a resume before v0.51.0 that added `--kms-key-id` stored a
  version's first objects ([#1527](https://github.com/scttfrdmn/cargoship/issues/1527)).
  Then nothing shows how the version's data is stored:
  - plain `verify` reports the manifest as not trusted, or, under an encrypted
    version, that it couldn't check it (below);
  - `sync`, `upload --incremental` and `ghostship run` refuse to build on it;
  - a read refuses it when it reads data under a KMS key through it, as a
    restore of the version's other files does. In a chain without an encrypted
    manifest, a read doesn't judge data outside KMS against a plaintext
    manifest, so `restore` and `verify --deep` of a version whose data is all
    outside KMS still read it. In a chain with one, an encrypted version above it
    is judged first, and the read is refused for that version's key.

  The way past is `--trust-plaintext-manifest`. An encrypted version above it,
  the newest or another, is judged by the key of each data under a KMS key at
  or below the plaintext version it builds on, down to an encrypted version
  ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)), and the key of
  the data stored over isn't shown. No flag can name a key that isn't shown,
  so since [#2541](https://github.com/scttfrdmn/cargoship/issues/2541) the
  encrypted version is left unchecked whatever is trusted. The walk goes on
  below the data stored over, and refuses a key there that isn't the encrypted
  version's, beside it. A writer sealing under that key, or over the
  plaintext version, refuses it so too, whatever is trusted. The ways past are
  to store the data again under the KMS key its manifest records (when it
  records none, under the dataset's, and its manifests too unless they are
  stored under it already), or to write a full version, which builds on none. A refusal of the encrypted version's own key would let
  `--trust-manifest-key` naming that key alone past it, and so past whatever
  key the data stored over was under: anyone who may write to the bucket could
  store over the data of a version under the old key of a move, and a read
  trusting the new key alone would pass the move.
  Some cases read as before:
  - a dataset outside KMS, whose manifests record no key, copied to another
    bucket (`aws s3 sync` copies a version's manifest before its data);
  - objects at the prefix root from before v0.31.0, since an upload of another
    chain could store one over another then. Since v0.58.0 a manifest that
    records such a key is refused, so the guard reads none
    ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).
- **Junk under a KMS key**
  ([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). An object
  under a KMS key that S3 dates after its version's plaintext manifest counts
  as stored over too, when that manifest records no key, unless it is stored
  under the object's key. A copy of a dataset under its key stores its
  manifests under that key as well, and S3 stores no object under a key the
  caller may not use. A manifest that records a key is judged by that key
  instead (#2575, above): data under another key is a change of key, which
  needs both keys trusted, as data stored again in place under a new key
  does. An alias the reader or writer may not resolve (`kms:DescribeKey`
  denied, the alias not found, or no KMS client) shows no key to judge by, so
  below a version sealed over plaintext ones its version is judged as one
  whose manifest records no key: such an object shows no key, and the sealed
  version is refused for its key until `--trust-manifest-key` names it, even
  when a version further below has its data under that key. A writer sealing
  over it refuses it so too. Give the role `kms:DescribeKey` on
  the alias to judge the version by the key the alias names instead. Outside
  such a walk, the role notes the alias and judges the version by the key its
  data is under (#2575, above). v0.53.0 took such an object's key as its
  version's. Taken so, junk under the planter's key Ka over an older version's
  first object would show Ka, and a version they sealed under Ka over it would
  match that: a read with `--trust-plaintext-manifest` alone, which gets past
  the older version's own check (its manifest stored under another key than
  its data), would trust Ka, though no flag named it.
  The junk is passed over now, as an object outside KMS is, and when every
  object found was stored over, an encrypted version above it is left
  unchecked whatever is trusted, as above. Judging such an object takes a
  `HEAD` of its version's manifest, once. When the planter also stores the
  version's manifest again after the junk, so the junk predates it, the
  version's own check refuses the manifest, stored under another key than its
  data. `--trust-plaintext-manifest` gets past that check and trusts no key,
  so a version sealed over it is refused for its key until
  `--trust-manifest-key` names it, as one over data outside KMS is (#2397).
  Unlike that one, it is refused even when a version further below has its
  data under the seal key: anyone who may write to the bucket can plant over
  a dataset that was once under their key.
  One who stores the manifest again under Ka as well isn't detected when one
  of the version's samples, the first three objects its manifest names, is
  under Ka and each of the others is under Ka too, deleted, or refused with a
  403. While the manifest records no key, each of the others may also be
  stored again under any key after the manifest, or outside KMS. While it
  records a key, Ka too, a sample outside KMS stored since v0.52.0 leaves a
  version sealed over it unchecked, before the manifest or after it (#2575,
  above), unless it is a compacted version's pruned ancestors' object, which
  shows no key, as under a manifest that records none (#2586); and one under
  another key is a change of key. That is the limit
  [#2569](https://github.com/scttfrdmn/cargoship/issues/2569) documents for a
  plaintext manifest stored again, which only the bucket's controls close
  (#2586, below).
- **A version's samples under two keys**
  ([#2586](https://github.com/scttfrdmn/cargoship/issues/2586)). Below a
  version sealed over plaintext ones, a walk that judged each version by the
  first of its sampled objects found under a KMS key would let junk under Ka
  over that one object, and the version's manifest stored again under Ka
  after it, match a version sealed under Ka over it, and a read would take
  no flag, though the version's other samples are under the dataset's key.
  The walk compares each sampled object of such a version, the first three
  objects its manifest names: one under another KMS key than the one it
  judges the version by is a change of key, refused unless every key
  involved is trusted (the seal key too, when it is neither), and a writer
  sealing over it refuses it unless each other key is its own or trusted.
  Data under another key that, with its version's manifest, was stored
  before v0.44.0 is noted instead, as above (#946). One outside KMS that S3
  dates since v0.52.0, while the version's manifest records a key, leaves
  the version sealed over it unchecked, as when it is the first sample
  (#2575, above), wherever it is among the samples, and whether S3 dates it
  before the manifest or after it. That judges a version's own data: a
  version `dataset prune` compacted, judged by its pruned ancestors' objects,
  shows no key in one of them outside KMS, as a dataset that moved from no
  key to one keeps its older objects so (#2586). A sample that is missing, or
  whose `HEAD` S3 refuses (403), shows no other key: a version that lost some
  of its objects reads as before (#1634). Under a manifest that records no
  key, so does one outside KMS, or stored over since the manifest. A `HEAD`
  of one that fails otherwise leaves the version sealed over it unchecked,
  as above (#2541): an object stored under SSE-C, which anyone who may write
  to the bucket can store, fails a `HEAD` so, and so does a 503 that a retry
  may clear, for which the refusal says to run the command again. The
  comparison takes up to two more `HEAD`s of the data of each plaintext
  version below a version sealed over plaintext ones whose first sample
  found is under a KMS key, for a read, plain `verify` and a writer building
  on such a chain, and for a writer sealing over a plaintext chain (`sync
  --encrypt-manifest` over one). A read of a chain with no encrypted manifest
  takes none. A genuine version whose data is under two keys is refused the
  same way:
  - a version `dataset prune` compacted that names its pruned ancestors'
    objects from both sides of a key rotation (across a move from no key to
    a key, its pruned objects outside KMS show no key, as above);
  - an upload part-way through being stored again in place under a new key,
    which the refusal may say;
  - an upload a resume before v0.52.0 continued under another key;
  - an upload whose `--kms-key-id` alias was re-pointed to another key while
    it ran, its manifest recording the alias.

  Trust every key if each is the dataset's, or write a full version (`sync
  --force --kms-key-id KEY --encrypt-manifest`), which builds on none. For a
  re-store, finish it, every object of the upload under the one key, its
  manifest too: when its manifest records the old key (`--kms-key-id OLD`),
  the data then disagrees with that record (#2575, above), and reads with
  both keys trusted, or after a full version. Such a version was judged by
  its first sampled object under a KMS key, so whether it was refused
  depended on which key that object is under. Its objects under the other
  key are refused as they are read either way, since its plaintext manifest
  is stored under one key only.
- **A dataset under a KMS key copied or stored again outside KMS** is refused
  the same way. That is one copied to a bucket whose default encryption is
  SSE-S3 (`aws s3 sync`, S3 Batch Operations, DataSync), or whose objects were
  stored again in place without `--sse aws:kms`. Nothing tells its data from data
  stored over. The message says so: data stored over names a copy, and so does
  a manifest stored outside the key it records (below). Store the copy's objects
  under the dataset's KMS key, or pass the flag above. Lifecycle transitions and S3
  Intelligent-Tiering don't change an object's `LastModified`.
- **Its manifest stored again too.** Someone who also stores the version's
  manifest again, after the junk, makes the data predate it. So when a KMS key
  may be the version's (its manifest records one, or a version of the chain has
  an encrypted manifest), an object found outside KMS doesn't end the search:
  the guard samples the version's next objects for one under KMS, which shows
  the key, and takes one outside KMS only when none is. Neither condition takes
  a request, so a chain outside KMS takes no more; otherwise a version whose
  first object found is outside KMS takes up to two more `HEAD`s of its data.
  A `HEAD` of one of those that fails ends the search with that failure, as
  one of the first object does. Plain `verify` reports that it couldn't check
  the version when its `HEAD`s reach it. A `HEAD` S3 refused (403) is the
  exception in two places: of an older sealed version's own data, which plain
  `verify` doesn't report yet
  ([#2557](https://github.com/scttfrdmn/cargoship/issues/2557)), and on a
  plaintext manifest's walk that finds data under a KMS key further down, which
  that manifest is judged by. Below a version sealed over plaintext ones, the
  newest or an older one, one leaves that version unchecked (#2569, above).
  Below a version sealed over a
  plaintext one they go on, past data under the seal key, down to the first
  encrypted version ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)).
  Below a plaintext version they go no further than the first data under a KMS
  key, so one under a version whose own data is under its key isn't reached,
  and a read of that version's data fails as below. How the `HEAD` failed
  decides the rest:
  - **S3 refused it (403).** The version is unseen, as when the first object's
    `HEAD` is refused: S3 answers 403 for a missing object to a caller without
    `s3:ListBucket`, and for any object to one without `s3:GetObject` on it, as
    a write-only fleet writer is. `sync` judges it by the key its manifest records, and a
    read judges each object it reads. Below an encrypted version it leaves
    that version unchecked, whatever is trusted (#2569, above).
  - **S3 or the network may not fail so again.** That is a 5xx other than a
    501 or 505, a throttle the SDK's retries didn't outlast, or no answer (a
    timeout, a reset or refused connection, a DNS lookup that failed, or a
    TLS record damaged on the way). Any other TLS failure isn't one: a
    certificate that doesn't verify, a handshake that fails, or an endpoint
    that doesn't speak TLS. The version is
    unchecked: `sync` doesn't build on it, and a read fails (exit `1`) and
    says to run the command again, without suggesting a trust flag. The
    trust flags still get past it, but not below an encrypted version (next
    paragraph). A read whose `HEAD` of the version's
    manifest object fails so leaves the version unchecked too, also where
    it judges the version by how that object is stored (below), and
    `verify --deep` fails on it.
  - **Any other failure.** A read refuses the version, also for a `HEAD` of
    its manifest object that fails so, and the trust flags get past that.
    S3 fails a `HEAD` this way (a 400) for an object stored under SSE-C,
    which anyone who may write to the bucket can store.

  Below an encrypted version, a `HEAD` of a plaintext version's data that
  fails, either way, hides a key the encrypted version is judged by (#2515).
  Ending its walk there with a refusal of its own key would let
  `--trust-manifest-key` naming that key alone past it, and with it each key
  below: anyone who may write to the bucket could store an object with SSE-C
  over a version's data, under the old key of a move, and a read trusting
  the new key alone would pass the move. Since
  [#2541](https://github.com/scttfrdmn/cargoship/issues/2541) the walk goes on
  below the failure, and judges each key there, and the encrypted version is
  left unchecked whatever is trusted, beside any refusal the walk reaches: run
  the command again, or, if it fails again, store the data again under the
  dataset's key, or write a full version. A `sync` sealing under that key
  refuses it too. A `HEAD` of the
  encrypted version's own data that fails, and one of a manifest below whose
  data is outside KMS, hide no key below it: the walk goes on past them too,
  a refusal it reaches stands for them, and otherwise `--trust-manifest-key`
  with its key gets past them. A version there none of whose data
  is seen is left unchecked the same way (#2569, above): store its missing
  objects again, or write a full version.

  Junk over every object sampled (three, or all of a version's when it has
  fewer) still shows no key. Then a manifest that records the dataset's key
  but is stored outside KMS since v0.44.0 is judged by how it is stored, as for
  a writer that can't see the data, and refused. Under an encrypted version,
  nothing then shows that version's key either, so once
  `--trust-plaintext-manifest` trusts the manifest, the encrypted version is
  refused for its key, unless a version further down shows it: that flag
  doesn't trust a key, and the version takes `--trust-manifest-key` too. When
  the `HEAD` of that manifest object fails, nothing shows how it is stored:
  a read leaves the version unchecked, or refuses it, as above, and once
  `--trust-plaintext-manifest` trusts it, the encrypted version is left
  unchecked, or refused, until `--trust-manifest-key` names its key. Its walk
  goes on below that version first, and judges each key there (#2541).
- **What it can't detect.** Anyone allowed `kms:GenerateDataKey` on the key, which
  storing an object under it takes, can write a plaintext manifest the check
  accepts. Each fleet writer is allowed that for its own prefix, so a compromised
  writer can replace its own manifests with ones that pass. Data that isn't under a
  KMS key leaves nothing to check against. Nor does a version's data stored again
  under another key with its manifest stored again recording that key, below an
  encrypted version too, nor such data under a manifest that records no key, or
  an alias the role reading it can't resolve
  ([#2575](https://github.com/scttfrdmn/cargoship/issues/2575), above). Below
  an encrypted version it takes one of the version's samples, the first three
  objects its manifest names, stored again so, and each of the others under
  that key too, deleted, or refused with a 403: one under the dataset's key is
  a change of key there
  ([#2586](https://github.com/scttfrdmn/cargoship/issues/2586), above). Under
  a manifest that records no key, each of the others may also be stored again
  under any key after the manifest, or outside KMS; under one that records a
  key, one outside KMS since v0.52.0 leaves the encrypted version unchecked
  (#2575), unless it is a compacted version's pruned ancestors' object, which
  shows no key either (#2586). That is the limit
  [#2569](https://github.com/scttfrdmn/cargoship/issues/2569) documents for a
  plaintext manifest stored again.
  Versioning, with S3 Object Lock so no one can delete the versions it keeps,
  preserves each overwrite for an audit to find and to recover from. Only no
  `s3:PutObject` on the dataset's prefix for roles you don't trust prevents
  it. The check shows only that a plaintext
  manifest was written by someone who may use the key. An encrypted manifest
  shows the same of the key it is sealed under, and that key is judged as
  [above](#encrypted-manifests-and-the-key-they-are-sealed-under).

  Data stored over is told only by its date, and S3 dates an object completed
  from a multipart upload by when the upload was started. So someone who started
  one at a version's data key before its manifest was written, and completes it
  later, stores junk dated before the manifest, as genuine data is, and a version
  planted over it is accepted. Manifests record no S3 ETag of their data, only a
  SHA-256 of each chunk, which a `HEAD` doesn't return, so nothing the check reads
  shows it. `verify --deep` of the version stored over finds it by that checksum.
  A lifecycle rule that aborts incomplete multipart uploads
  (`AbortIncompleteMultipartUpload`) limits how long such an upload can be held
  open.

  The search past an object outside KMS is limited too. In a chain without an
  encrypted manifest, whose versions record no key, it stops at the first
  object found, so there a version's manifest stored again without the key it
  records, after junk over its first object, isn't told by plain `verify` or
  the writers. Junk over every object sampled, three of them or all of a
  version's when it has fewer, with the version's manifest stored again under
  the AWS managed key or without the key it records, isn't either. A read of
  the version's data under its key refuses it (`restore` of its other files),
  and so does `verify --deep`.

  A dataset's key may change between versions, and in a dataset without
  `--encrypt-manifest` nothing shows which key is the dataset's. So there the
  check accepts a version whose plaintext manifest is stored under the same KMS
  key as its own data, whichever key that is. Since
  [#2194](https://github.com/scttfrdmn/cargoship/issues/2194) it also accepts a
  version that names no data, as a deletion-only sync writes one, when its
  manifest is stored under a KMS key and records one. Either way, anyone who may
  store objects in the bucket under some KMS key can write a manifest the check
  accepts there, say one that tombstones files. The AWS managed `aws/s3` key
  lets any principal of the account that may write to the bucket do that, and a
  key of the writer's own works too. In a dataset with `--encrypt-manifest` that
  is refused, as above, except for:
  - a planted version that builds on none, which names only data of its own, or
    none at all (a version replaced by a plaintext one, above);
  - a version that builds on a plaintext one written before v0.52.0 over an
    encrypted one, which was accepted above: stored under the key that one is
    sealed under, or with both keys of the change trusted. Above that version the
    dataset is judged as one without `--encrypt-manifest`;
  - a plaintext version stored outside KMS, that records no data key, over an
    encrypted one stored again, under another key, naming no data. A release
    before v0.52.0 stored such a plaintext version for an `upload --incremental`
    without `--kms-key-id`, in a bucket whose default is SSE-S3. Neither it nor
    the version below shows a key to compare with the envelope's, so reads, and a
    writer without `--kms-key-id`, accept it with no flag, and a restore leaves
    out the files only the replaced version held. A writer with `--kms-key-id`
    refuses it, as it judges each encrypted version by its own key. Under an
    encrypted version, a read and a writer refuse it, by the keys of the data
    under a KMS key below;
  - a plaintext version over the dataset's plaintext versions, with its data and
    its manifest under a key the planter may use, read as the newest version
    ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). Nothing in its
    chain is encrypted, so nothing there shows which key is the dataset's. It
    takes only `s3:PutObject` when it is stored as a new version beside the
    dataset's encrypted ones. Stored at an encrypted version's upload ID, it also
    takes `s3:DeleteObject`, since a read prefers the encrypted manifest's object.
    So a deny of `s3:DeleteObject` leaves it only a new version's place. Object
    Lock doesn't: on a versioned bucket a `DELETE` without a version ID adds a
    delete marker, which retention and legal holds don't prevent, and a read of
    the encrypted manifest's key then finds no object there. The locked version
    is kept, for an audit to find and to recover from. A version sealed over it
    is refused, as above.

  Neither plain `verify` nor `sync`'s check of the chain it builds on refuses a
  planted version that names an encrypted version's objects, as a compacted
  version names its ancestors'. `verify --deep` and every read do.

  A bucket policy that lets writers store objects only under your key (a deny of
  `s3:PutObject` on the `s3:x-amz-server-side-encryption-aws-kms-key-id`
  condition key) keeps them from storing a manifest under another key, and the
  check then holds for any dataset in the bucket. That includes the plaintext
  version of [#2515](https://github.com/scttfrdmn/cargoship/issues/2515)'s plant,
  above, whose manifest and data need a key of the planter's, the account's
  `aws/s3` key among them. Test it against every writer of the bucket first: it
  refuses a write that doesn't name the key.
- **Which commands refuse** (exit `1`): `restore` (and so a `dvc pull`), `restore jobs download`,
  `download`, `browse`, the archive shell's
  `get`, `cat` and `head`, and `verify --deep`. So do the commands that build a
  new version on an earlier one, when that version's chain holds such a
  manifest: `sync`, which writes nothing; `upload --incremental`; and a
  `ghostship run` cycle, which fails with the refusal as the source's
  `last_error`
  ([#1629](https://github.com/scttfrdmn/cargoship/issues/1629),
  [#1652](https://github.com/scttfrdmn/cargoship/issues/1652)). **Which warn:**
  plain `verify` and `verify --quick`, whose exit code doesn't change.
- **The override.** Each refusing command but a `ghostship run` cycle takes
  `--trust-plaintext-manifest`, to read the manifest once you've found out how it
  got there; `sync --force` and an `upload` without `--incremental` store a full
  version that doesn't build on it, and a refused cycle names the full-version
  command that does the same for its watch path. See
  [A restore refuses the manifest as not trusted](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted).
  The DVC remote can't pass it (see [the DVC plugin](/guides/dvc/plugin#a-plaintext-manifest-is-refused)).
- **What `delete` does with one.** Since v0.55.0, `delete` judges the manifest
  of the upload it deletes as a read does, before it plans anything, in a dry
  run too. It refuses one a read refuses: exit `1`, nothing deleted. It takes
  `--trust-plaintext-manifest` and `--trust-manifest-key`, as `restore` does.
  `--trust-plaintext-manifest` also takes a manifest read from its encrypted
  object whose content records no manifest encryption, which CargoShip never
  seals: delete is how such a plant is removed, and it takes only what the
  rules below let it. A version whose chain can't be read is refused too,
  unless its parent isn't stored or it links into another dataset, or
  `--allow-unreadable` is given (a corrupt parent, a key KMS won't use): it is
  then judged on its own, with a warning.
  That alone can't stop a plant in a dataset outside KMS, since nothing tells a
  plaintext manifest written there from a genuine one. So `delete` takes, of
  what the manifest names, only the objects in the upload's own
  `uploads/<id>/`, and those in the `uploads/<id>/` of a version that
  `dataset prune` deleted, which a version prune compacted names. Such a root
  holds no final or partial manifest under any spelling of the prefix, and
  nothing was written there in the last 15 minutes. When the manifest names any
  other object, `delete` refuses: exit `1`, nothing deleted, the manifest
  neither, and the error names each object
  ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653)). Before, a
  manifest planted with `s3:PutObject` alone could name any object of the
  bucket, and the operator's `delete` removed it. A direct upload before v0.31.0
  stored each file at `PREFIX/<path>`, outside every upload's root. Once you
  had checked that its manifest was genuine, `--allow-outside-objects` deleted
  those files with it; since v0.58.0 a manifest that records such a key, or a
  chunk's earlier key, is refused, and `delete` judges each object at its one
  key ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)). Before
  v0.58.0 each key of an object was judged where it is, not only its first: a
  chunk's earlier key, where a `balance --execute` from v0.42.0
  until [#1637](https://github.com/scttfrdmn/cargoship/issues/1637) stored it
  under the prefix `uploads` or in a bucket named `uploads`, follows from the
  prefix and bucket the manifest records. A planted one places it at any
  object shaped like such a chunk. Outside every upload root, `delete`
  refuses to delete an object there without `--allow-outside-objects`. An
  object the manifest names, at its key or at such a key, in an upload root,
  `uploads/<id>/`, other than the upload's own and outside the prefix's own
  `uploads/` trees, that holds no manifest, no delete takes, whatever the
  flags. Such a root may be that of a version of another dataset that
  `dataset prune` compacted, whose data the compaction still reads there, as
  a manifest planted under a prefix that ends in `/uploads` names the data of
  the dataset one level up. The object refuses nothing, and is listed as
  **Not deleted**, with its root
  ([#2781](https://github.com/scttfrdmn/cargoship/issues/2781)). Any key
  with `uploads/<segment>/` in it, whatever the segment, is in such a root,
  and a genuine balance under the prefix `uploads` stored its chunks there
  too, so those are kept as well: check who wrote the manifest, and that no
  dataset at the root reads them, before you remove them by hand. No delete takes an object in the `uploads/<id>/`
  of another upload that holds its manifest, under any spelling of the prefix
  (a file under `x/y/uploads/<id>/` of an upload to `x//y` whose manifest is
  under `x//y/uploads/<id>/`). When another manifest under the prefix names
  it, delete leaves it in place, names it as **Not deleted**, and deletes the
  rest, as v0.54.0 did. One no other manifest names refuses the delete, and
  `--allow-outside-objects` leaves it in place. Nor does it take one in a root with no manifest where
  something was written in the last 15 minutes, which may be an upload still
  storing its first chunks. Run `delete` again later. A file of an upload a
  prune before v0.52.0 merged into the version, which that upload stored
  under the prefix with its `//` or `.` or `..` collapsed, refuses nothing:
  no delete takes one, whatever the flags, and it is listed as **Kept**
  ([#2689](https://github.com/scttfrdmn/cargoship/issues/2689)). Since
  v0.58.0 a manifest that names such a file, or a key at its pre-#1637 or
  pre-v0.31.0 form, is refused as the format floor refuses what a release
  before v0.58.0 wrote, so `delete` reads each object at its one key alone
  ([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)).

To make a manifest's contents tamper-evident, use `--encrypt-manifest`. A change
to the stored envelope then fails to open, and a manifest sealed under another key
than the dataset's is refused, as
[above](#encrypted-manifests-and-the-key-they-are-sealed-under). To keep a
replaced manifest recoverable, turn on S3 Versioning and Object Lock.

## KMS setup

Create a symmetric encrypt/decrypt key (an alias is recommended so you can rotate
without changing commands):

```bash
aws kms create-key --description "CargoShip data encryption key" --key-usage ENCRYPT_DECRYPT
aws kms create-alias --alias-name alias/cargoship-encryption --target-key-id KEY_ID
```

Grant least-privilege IAM permissions:

- **Upload:** `kms:GenerateDataKey`, plus `kms:Decrypt`, which S3 needs to complete
  an SSE-KMS multipart upload and which resume and `sync` need to read earlier
  manifests.
- **Download and restore:** `kms:Decrypt`.

Add `kms:DescribeKey` if your tooling checks the key first.

You can additionally enforce encryption on the bucket with an S3 bucket policy that
denies `s3:PutObject` unless `s3:x-amz-server-side-encryption` is `aws:kms`.

## Best practices

::: tip
- Use **key aliases** and separate keys per environment (prod / staging).
- Enable **automatic key rotation**: `aws kms enable-key-rotation --key-id KEY_ID`.
- **Always `--encrypt-manifest` in production** — metadata is sensitive. (For what
  production use of a `v0.x` release means, see
  [Using it in production today](/project/maturity#using-it-in-production-today).)
- Follow **least privilege**: uploaders get `GenerateDataKey`, downloaders get `Decrypt`.
- Enable **CloudTrail** for a KMS audit trail.
:::

## Prefixes that path.Join cleans

A direct upload before v0.52.0 to a prefix with an interior `//`, or a `.` or `..`
segment, such as `s3://b/x//y`, stored its manifests under `x//y` and its files
under the prefix as `path.Join` cleaned it, `x/y/uploads/{upload-id}/…`, where the
uploads stored at `x/y` keep theirs ([archive layout](/reference/format/archive-layout)).
From v0.52.0 to v0.57.x a version read its own files there by its upload ID,
and from v0.55.0 a compacted version read there the files a prune before
v0.52.0 merged into it, by the SHA-256 each records. Neither bound a file to
the version against someone who may write under `x//y`: a manifest planted
there that claimed the ID of a direct upload stored at `x/y` read that
upload's files under `x/y/uploads/{upload-id}/` as its own
([#2689](https://github.com/scttfrdmn/cargoship/issues/2689),
[#2738](https://github.com/scttfrdmn/cargoship/issues/2738),
[#2798](https://github.com/scttfrdmn/cargoship/issues/2798)).

Since v0.58.0 no reader reads there
([#3168](https://github.com/scttfrdmn/cargoship/issues/3168)): a manifest that
records a prefix that isn't canonical, or a file at any key but its one key
under its own upload's root, is refused as the [format
floor](/reference/format/#format-floor-since-v0-58-0) refuses what a release
before v0.58.0 wrote. What someone who may write under another spelling of
`x/y` can still do is make a destroyer refuse: `delete` of an upload at `x/y`
whose root holds no manifest, `scuttle`, and `ghostship scuttle
--purge-data` refuse while that upload's root under `x//y`, `x/./y`, `./x/y`
or `x/y/.` holds an object
([Layouts no release reads since v0.58.0](/reference/format/archive-layout#layouts-no-release-reads-since-v0-58-0)).
That errs to keeping data, never to deleting it. To keep it to those who
may write the dataset:

- **What to grant: an allow-list.** Grant `s3:PutObject` under the dataset's prefix
  only on its canonical spelling, `x/y/*`, and only to those who may read `x/y`, with
  no broader `s3:PutObject` grant in the bucket. The spellings that `path.Join`
  cleans to `x/y` have no end (`x//y`, `x///y`, `x/./y`, `x/../x/y`, `./x/y`, and
  each with a leading slash, as a release before v0.44.0 recorded `s3://b//x//y`), so
  no list of them to deny is complete. With the allow-list, whoever can write
  under any spelling of `x/y` may already read `x/y`. Before v0.58.0 that
  kept a planted manifest from reading what its planter couldn't; since, it
  keeps anyone else from making a destroyer refuse.
- **Where a deny is used instead,** as on top of a broader grant, deny `s3:PutObject`
  in the bucket policy on patterns that cover the shapes, not the spellings: `x//*`
  and `x/*//*` (an empty segment), `*/./*` and `*/../*` (a `.` or `..` segment),
  `./*`, `../*` and `/*` (one at the start). In IAM a `*` matches across `/`. A deny
  doesn't remove a manifest already stored under such a spelling: list the bucket for
  keys with `//`, `/./` or `/../` in them, or that start with `/`, `./` or `../`. In an
  identity policy it binds only the principals that carry it. It refuses every
  write of those shapes, your own tools' included. The patterns starting with `x`
  cover only that dataset, so each dataset needs its own, and a shape they don't
  list isn't covered. So a deny gives the guarantee above only for the shapes
  its patterns cover, and only for the principals it binds.

## Names on your terminal

The bucket names, keys, upload IDs and tags CargoShip prints come from S3, and
anyone who may store objects under a prefix chooses the keys there and the
manifests that name them. A key can hold characters a terminal acts on rather
than shows: an escape sequence that clears the screen or sets the window title, a
carriage return that writes over the line, or a bidi override that reverses the
text after it. Since v0.55.0
([#2815](https://github.com/scttfrdmn/cargoship/issues/2815)) CargoShip writes
them as escapes you read as text, such as `\x1b`, `\r` and `\u202e`:

- **stderr**, where the log, warnings and errors go, is always escaped.
- **stdout** is escaped only when it is a terminal. Piped or redirected, it is
  data, such as a YAML or JSON document, which escaping would alter, so it is
  written as it is. On a terminal, `--json` output is still JSON, and it decodes
  to the same values.
- **What passes.** Printable characters, spaces, newlines and tabs. So do
  CargoShip's own control sequences, such as the progress line's redraw and the
  colors of its headers. A name inside a colored header is escaped first.
- **`browse` and `dashboard`.** The full-screen views escape each name they
  show, such as a manifest's paths, upload ID and DVC stage, a writer's
  heartbeat, and the errors a listing returns, before they style it. They
  escape its newlines and tabs too (`\n`, `\t`), so a name can't draw a line of
  its own that passes for another file in the restore list, or another row.
- **Lists of files and keys.** Since v0.56.0
  ([#2879](https://github.com/scttfrdmn/cargoship/issues/2879)), on a terminal,
  `list`, `info`, `dataset diff`, the archive `shell`'s `ls`, `find`, `stage`
  and `stat`, and the plans `delete` and `dataset prune` print before they
  delete, escape a newline or a tab in each file name or key they show as a
  row (`\n`, `\t`). A name that holds one can't start a row of its own that
  passes for another entry. So do the warning of files that don't share one
  source root, the note of files under two spellings of a Windows root, and a
  restore dry run's list of the copies it leaves out
  ([#2938](https://github.com/scttfrdmn/cargoship/issues/2938)). Piped or
  redirected, stdout keeps the name's bytes, as it keeps all else.
- **Every command.** This holds for all of a command's output, its tables,
  reports, progress lines and warnings among them.
- **The archive `shell`'s `cat` and `head`.** A file anyone who may store
  objects under the prefix planted can hold escape sequences too. On a
  terminal, `cat` and `head` show its control characters as escapes, so `cat`
  shows a CRLF file's lines ending in `\r`. Piped or redirected, they write the file's
  bytes as they are. `get` downloads the file as it is.
- **What isn't covered.** A pipe to another program that writes to your terminal,
  such as `| cat`: CargoShip sees a pipe, not a terminal. Use `| cat -v` or
  `| less`, which show control characters as text.

## What each credential can do

| Identity | Can | Can't |
|----------|-----|-------|
| **Operator** (your normal upload role) | Upload, restore, `delete`, `dataset prune`, `lifecycle`, and `scuttle`, within its IAM grants | Whatever its IAM policy and the bucket's Object Lock forbid |
| **Fleet agent**, strict `--write-only` policy | Create and **overwrite** objects in its own `writers/<id>/` prefix; list that prefix; read its own signed config, and its own manifests by exact name (S3 decrypts them under the fleet key on its behalf; since v0.51.0) | Delete anything; list or read other writers; read any chunk or direct-upload file; open a manifest written with `encrypt_manifest: true` |
| **Restore-only reader** (break-glass) | `s3:GetObject` and `s3:ListBucket` on the data, and `kms:Decrypt` on the key | Write or delete anything |

Without S3 Versioning, an overwrite by a compromised agent replaces the old object.
With Versioning and Object Lock, the earlier versions survive; check the bucket with
`cargoship fleet lock-status`.

**What is plaintext.** Without `--encrypt-manifest`, a manifest's file paths, sizes and
the host name are readable by anyone who can read the bucket, and direct-upload object
keys are the files' paths. Alert secrets (SMTP password, webhook URLs) are never saved
to disk; they are read from `CARGOSHIP_*` environment variables
([list](/reference/environment-variables)).

## Fleet (ghostship) trust model

Running a [fleet](/enterprise/ghost-ship) adds a distinct security posture for
unattended agents:

- **Write-only, delete-free per-writer IAM.** Each agent gets `s3:PutObject` (and the
  `s3:PutObjectTagging`, used only for the opt-in lifecycle chunk tag) on its own `writers/<id>/` prefix, scoped `s3:ListBucket`, read-only `s3:GetObject` on its config
  prefix and, since v0.51.0, on its own manifests by exact name
  ([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)), since v0.57.0
  `s3:GetEncryptionConfiguration` on the bucket, which reads its default encryption and no
  object data ([#3064](https://github.com/scttfrdmn/cargoship/issues/3064)), and `kms:GenerateDataKey`
  — **no `s3:DeleteObject`, no `kms:Decrypt` of its own (only the one S3 makes on its
  behalf, via `kms:ViaService`: for an SSE-KMS multipart upload, and to decrypt the
  manifests it reads), no access to other writers**. It can list its own prefix and read
  its own manifests; it can't read any chunk or direct-upload file, delete anything, or
  reach another writer. With `encrypt_manifest: true` it can't open its manifests. But
  `s3:PutObject` lets it overwrite objects in its own prefix. `cargoship ghostship
  iam-policy --write-only` emits the policy and `ghostship init --mint` provisions it.
  A signed-config agent's prefix is `writers/<id>/` at the bucket root
  ([#958](https://github.com/scttfrdmn/cargoship/issues/958)). Policies made before
  v0.46.0 lack the `kms:Decrypt`-through-S3 grant, so regenerate them before adding a
  key. A policy made before v0.51.0 lacks the manifest read, so its agent diffs against
  its local manifest cache; regenerate it with `ghostship iam-policy --write-only` and
  attach it to add the read. A policy made before v0.57.0 can't read the bucket's default
  encryption, so after losing its manifest cache, a writer whose config names no KMS key
  is refused a cycle over a version stored under a key; regenerating the policy grants the
  read ([#3064](https://github.com/scttfrdmn/cargoship/issues/3064)).
- **Fleet data is CMK-encrypted only when the config names the key.** The signed config's
  `s3_config.kms_key_id` (which `ghostship init --kms-key-arn` writes) stores every data
  object and manifest SSE-KMS under the fleet key; `encrypt_manifest: true` also
  envelope-encrypts the manifests. Without a key, objects get the bucket's default
  encryption. `cargoship sync --kms-key-id [--encrypt-manifest]` does the same for a
  cron'd sync. A pulled config that drops either setting needs `allow_scope_expansion`.
  Since v0.47.0, the heartbeat is SSE-KMS under the fleet key
  too, so the control-side identity that runs `fleet status` or `fleet monitor` needs
  `kms:Decrypt` on it (#1212).
- **Signed config over S3.** Agents pull their config from a `fleet/<id>/` control prefix
  and verify an ed25519 signature against a baked public key (the operator holds the private
  key). Unsigned/tampered/wrong-key configs are refused; on a bad refresh the agent keeps the
  last-good config; widening what a writer reads or deletes requires an explicit signed
  `allow_scope_expansion`. The signature binds the writer id and control prefix, so one
  writer's config doesn't verify for another. The last-good config is saved locally, so a
  restart or a `--once` run still refuses a widening or a lower `version` (a replayed older
  config). A format-1 signature, which binds nothing but the bytes, is refused outright
  (#3171).
- **A signature proves who wrote a config, not that it's current.** Signed configs carry
  no time, so anyone who can write a writer's control prefix can withhold a newer config,
  or hold the agent on an older signed version it hasn't passed yet. The agent reports no
  error for that: it runs a config it verified. Spot it with `fleet status`, which shows
  each writer's config version (CONFIG; `config_version` in `--json`): one behind the version you published is held back.
  Signed freshness (a signing time and an expiry) is
  [#1712](https://github.com/scttfrdmn/cargoship/issues/1712).
- **A watch path backs up the directory the config names.** A link on the path is
  refused unless the signed config sets `follow_root_symlink: true` on it, and is
  then pinned: once it points anywhere else, the agent refuses the path. Since
  v0.53.0 that covers a junction or volume mount point on Windows too
  ([#2205](https://github.com/scttfrdmn/cargoship/issues/2205)). Before, a
  junction above the watch path was followed without the key, unpinned, and again
  after it was repointed, so anyone who could write above the watch path could
  point the agent at another tree.
  Since v0.53.0 each cycle also checks its watch directory again just before its
  scan, just after it and just before its upload, and stores nothing if a link
  appeared on the path or the directory was replaced in between
  ([#2206](https://github.com/scttfrdmn/cargoship/issues/2206)). Since v0.54.0
  it opens the directory once, just after its link check, and records the
  directory that handle is open on. Its scans, its case probe and every read
  of a file's bytes go through that handle, following no link below it, so a
  swap put in place and taken away again between two of those checks changes
  nothing it stores
  ([#2273](https://github.com/scttfrdmn/cargoship/issues/2273)). Magika, when
  on, and the estimates that size the upload still read by path; none of them
  decides what bytes are stored. See
  [A watch path that is a symbolic link](/enterprise/ghost-ship#a-watch-path-that-is-a-symbolic-link).
- **A writer that shares a budget store can write it.** To cap writers from the control
  machine, each writer's identity is granted `s3:PutObject` on the store's `accrual/*`
  ([Budgets for a fleet](/enterprise/ghost-ship#budgets-for-a-fleet)). A writer that can
  write the store can rewrite every budget and record in it, other writers' included.
  Since v0.56.0 the same grant covers the budget gate's reservations,
  `accrual/v1/reservations.json`, which every gated upload and `budget release` write
  ([#2880](https://github.com/scttfrdmn/cargoship/issues/2880)). Any writer of the store
  can plant one there:
  - one that can't be counted, which refuses every gate on the store until
    `cargoship budget release` removes it;
  - a left one that names another upload, whose way on then points an operator at
    deleting that upload. The checks the refusal and `budget status` give before any
    delete stop that: the upload must be your stopped run's, and a dry run that reads
    it as the delete would says `Will delete upload: <id>` of a completed one
    ([#2988](https://github.com/scttfrdmn/cargoship/issues/2988)).

  Weigh the cap against that, as against the store's budgets and records.
- **Break-glass restore is separate.** Recovery uses a distinct role with bucket read +
  `kms:Decrypt`, never the write-only agent identity — so decryption capability isn't sitting
  on the backup boxes.
- **CMK-custody is the long-term SPOF.** Use a dedicated fleet CMK (agent = `GenerateDataKey`,
  plus `Decrypt` only through S3; break-glass role = `Decrypt`). With no scheduled deletion and immutable history,
  **losing the CMK means losing the data** — enable key rotation and back up / multi-Region the
  key material. Verify the bucket's immutability posture with `cargoship fleet lock-status`.

## Compliance

AWS KMS uses FIPS 140-2 validated HSMs and is HIPAA-eligible, PCI DSS, and SOC 2
compliant; all KMS operations are logged to CloudTrail. KMS keys are regional —
SSE-KMS requires the bucket and key in the same region, while client-side manifest
envelope encryption allows cross-region uploads.

## Rotating GPG keys made before v0.23.0

`cargoship create keys` generates an OpenPGP key pair. No CargoShip command encrypts
archives with it; archive encryption is the KMS layers above. Private keys generated
before v0.23.0 are **unencrypted**, and were written to `$TMPDIR` by default. If you
hold such a key, treat it as exposed and see
[Rotating a key generated before v0.23.0](/guides/features/encryption#rotating-pre-v0230-keys).

## Reporting a vulnerability

Report security issues privately via
[GitHub Security Advisories](https://github.com/scttfrdmn/cargoship/security/advisories/new).

## See also

- [Encryption](/guides/features/encryption).
- [Encryption metadata format](/reference/format/encryption).
- [Costs & safety guarantees](/intro/costs-and-safety).
