# Encryption (KMS)

CargoShip encrypts with AWS KMS, at two layers you control independently: the S3
objects themselves (SSE-KMS) and, on top of that, the manifest's contents (KMS
envelope encryption). It doesn't encrypt anything client-side with keys of its
own: `cargoship create keys` makes an OpenPGP key pair, but no command encrypts
archives with it (see [GPG key pairs](#gpg-key-pairs)).

How the encryption metadata is recorded in the archive — so a reader knows how to
decrypt — is documented in the [encryption format spec](/reference/format/encryption).
This guide is about turning it on.

## SSE-KMS for data and manifests

Point CargoShip at a KMS key and every object the upload writes — chunks, or the
per-file objects of a [direct upload](/intro/how-it-works#small-uploads-direct-mode),
and the manifests — is stored with server-side encryption under that key:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --kms-key-id alias/my-key
```

`--kms-key-id` accepts a key ID, ARN, or alias. S3 encrypts each object at rest
with that key; decryption on download is transparent to anyone with `kms:Decrypt`
permission on the key, which reading a manifest now needs too. The key never
leaves KMS and access is governed by IAM.

- **Defaults from the config file.** `storage.kms_key_id` in your
  [config file](/guides/config/files) is the default `--kms-key-id` for `upload`,
  `sync`, `create upload`, `migrate` and `ghostship run`. With
  `security.require_encryption: true`, any of them without a key is refused (exit
  `2`), and so is a `resume` of an upload that was started without one. A fleet
  agent's key can also come from its config's `s3_config.kms_key_id`; with none from
  any source, `ghostship run` exits `2` before writing anything (`… sets
  security.require_encryption, so ghostship run needs a KMS key`). Before v0.51.0,
  `create upload`, `migrate`, `resume` and `ghostship run` ignored both keys and
  stored data under the bucket's default encryption
  ([#1459](https://github.com/scttfrdmn/cargoship/issues/1459)).
- **Without a key**, objects get only the bucket's default encryption (SSE-S3,
  or whatever the bucket is configured with).
- **The IAM identity** needs `kms:GenerateDataKey` and `kms:Decrypt` on the key:
  S3 needs both to write a multipart SSE-KMS object.

::: warning Uploads before v0.43.0 may not be under your key
Before v0.43.0, `--kms-key-id` reached only the chunked upload path. Direct uploads,
`--transporter none` and every resumed upload were stored with the bucket's default
encryption while the manifest said KMS. Those objects keep that encryption. Check
with `aws s3api head-object` (`ServerSideEncryption`, `SSEKMSKeyId`), and copy them
in place with `--sse aws:kms --sse-kms-key-id KEY` to re-encrypt. Before v0.44.0,
manifest objects themselves weren't stored under the key either.
:::

### After a change of key, then prune {#prune-after-a-change-of-key}

A `sync` with a new `--kms-key-id` stores its versions under the new key, and
the older versions stay under the old one. Since v0.55.0 the next `dataset
prune` that would delete data under a key the versions it keeps don't show, or
compact under a key nothing vouches for, is refused, exit `1`, with nothing
changed, until you vouch for the change
([#2657](https://github.com/scttfrdmn/cargoship/issues/2657),
[#2752](https://github.com/scttfrdmn/cargoship/issues/2752),
[#2697](https://github.com/scttfrdmn/cargoship/issues/2697)). A version planted
by someone who may write under the prefix could otherwise make a prune delete
your data. The refusal names the kept version's upload ID, its key and the flag
to pass:

- After `sync --force --kms-key-id NEW`, for a prune that deletes the data
  under the old key: `--trust-manifest-key NEW`, the new key's ARN or ID.
  After a full version that moves the data out of KMS:
  `--trust-manifest-key none`. `--kms-key-id` vouches for none of this
  ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657)).
- After `sync --kms-key-id NEW` without `--force`, or a move into KMS, for a
  prune that compacts: `--kms-key-id NEW` or `--trust-manifest-key NEW`,
  once, unless `storage.kms_key_id` or the bucket's default encryption
  already names the new key
  ([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)).
- After a rotation (`sync --kms-key-id NEW` while `storage.kms_key_id` names
  the old key), for a version with no data of its own under the new key, as a
  deletion-only sync writes: `--kms-key-id NEW`, or `storage.kms_key_id` set
  to it ([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)).

Vouch only for a change you made. Check with `cargoship dataset versions` (or
your sync's log) that the upload ID the refusal names is one your own sync
wrote, at that time. If it isn't, find out who stored that version before you
prune, by CloudTrail data events
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
A role without `s3:GetObject` on the data needs `--trust-manifest-key`
with the dataset's key on each prune that removes a version below a full
version. `dataset prune` doesn't yet prune a dataset with encrypted manifests,
so this applies to one whose manifests are stored under SSE-KMS but not
envelope-encrypted. See
[Upgrading](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle).

## Envelope-encrypt the manifest

The [manifest](/intro/concepts#manifest) is the index of what's in your upload —
file paths, sizes, layout. With `--kms-key-id` it is stored with SSE-KMS under the
same key as the data. You can add a second layer that encrypts the manifest's
contents with a KMS-derived data key (envelope encryption), so it's unreadable
without an explicit decrypt:

```bash
cargoship upload ./my-data s3://my-bucket/archives/ \
  --kms-key-id alias/my-key --encrypt-manifest
```

::: warning `--encrypt-manifest` requires `--kms-key-id`
Manifest envelope encryption is built on the same KMS key, so you must supply
`--kms-key-id`. Asking for it without a usable key fails the upload; it never
falls back to a plaintext manifest.
:::

Use this when even file *names and structure* are sensitive (e.g. clinical or
proprietary datasets), not just file contents. The final manifest is stored as
`manifest.encrypted.json.gz`, and the partial manifest of a running upload as
`manifest.partial.encrypted.json.gz`. An encrypted manifest is also authenticated,
as sealed under the KMS key that opened it: `info` and `verify` report it as
`encrypted (KMS envelope, authenticated as sealed under arn:aws:kms:…)`.

That shows only that its writer could use that key. Since v0.54.0 a reader
judges that key against the dataset's: the key of the version it builds on, and
the key its data is stored under. One sealed under another key is refused, and
so is a rotation to a new key (`sync --kms-key-id NEW --encrypt-manifest` over
versions under the old one), until you pass both keys:
`--trust-manifest-key OLD_KEY_ARN --trust-manifest-key NEW_KEY_ARN`. A change of
key is trusted only when both keys are. The syncs under the new key need the old
one: `sync --trust-manifest-key OLD_KEY_ARN` on each run while a version sealed
under it is in the chain, as a writer builds only on versions sealed under its own
key or one it is told to trust. So does the resume of an interrupted one,
`cargoship resume <upload-id> --trust-manifest-key OLD_KEY_ARN`, which the
interruption names ([#2620](https://github.com/scttfrdmn/cargoship/issues/2620)).
To skip the flag, rotate with a full version (`sync --force`). AWS KMS automatic
rotation keeps the key, so it needs neither. Everywhere but `dataset prune`,
`--trust-manifest-key` takes a key ARN or key ID, not an alias. On `dataset
prune` it also takes an alias exactly as a version's manifest records it, and
`none` ([above](#prune-after-a-change-of-key)). A dataset with encrypted
manifests isn't pruned yet, so its rotation needs no prune step. See
[Encrypted manifests and the key they are sealed under](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under).

A plaintext manifest is checked by how it's stored. Since v0.51.0 a reader
(`restore`, `download`, `browse`, the archive shell, `verify --deep`) refuses a
plaintext manifest beside data under a KMS key unless the manifest object is
stored under that key too, as CargoShip has stored it since v0.44.0. Otherwise
someone who can write to the bucket but can't use the key could replace an
encrypted manifest with a plaintext one that leaves files out. Plain `verify`
warns about one. See
[Plaintext manifests over KMS-encrypted data](/project/security#plaintext-manifests-over-kms-encrypted-data)
for what the check can't catch, and `--trust-plaintext-manifest` for a manifest
you know is genuine.

With `--encrypt-manifest`, every file is packed into chunks, including small
uploads that would otherwise take the direct-upload fast path. That path stores
each file as its own object named by its path, so anyone allowed to list the
bucket would see the names. Chunk keys (`uploads/<id>/shard-N/chunk-M.tar.zst`)
name no file. `--direct-upload` and `--force-direct-upload` are refused with
`--encrypt-manifest`. Objects written before v0.44.0 by a small encrypted upload
still have path-named keys; to hide those names, re-upload the data and delete
the old upload. Before v0.43.0, an encrypted upload could also leave a plaintext
`manifest.partial.json.gz` behind, or a plaintext final manifest after a resume;
delete any you find.

## Resume, sync and fleet agents

- **Resume** uses the key and `--encrypt-manifest` setting the upload started with.
  A resume that would change them is refused (exit `2`): a different
  `--kms-key-id`, or a key or `--encrypt-manifest` added to an upload that started
  without one. Before v0.51.0 an added key was taken, and the chunks stored before
  the resume weren't encrypted with it.
- **`sync`** takes `--kms-key-id` and `--encrypt-manifest` too. The next sync
  decrypts the previous manifest to compute its delta, so it needs `kms:Decrypt`.
  Once a dataset is encrypted, a sync without the same options is refused rather
  than writing its next version under weaker encryption; `--force` starts a new full
  version instead. Since v0.56.0 so is a sync, an `upload --incremental` or an agent
  cycle with `--kms-key-id alias/aws/s3` (or its alias ARN, or `kms_key_id` so set) over
  a version whose data is under another key: every principal in the account may use the
  AWS managed key through S3
  ([#2936](https://github.com/scttfrdmn/cargoship/issues/2936)).
- **`ghostship run`** takes `--kms-key-id` and `--encrypt-manifest`, or
  `s3_config.kms_key_id` and `encrypt_manifest: true` in its fleet config. A signed
  config that drops either is refused unless it sets `allow_scope_expansion: true`,
  and since v0.56.0 so is one that moves `s3_config.kms_key_id` from a customer managed
  key to the AWS managed key `alias/aws/s3`, which every principal in the account may
  use through S3 ([#2884](https://github.com/scttfrdmn/cargoship/issues/2884)).
  Since v0.52.0 a cycle also refuses to write the next version of an encrypted
  dataset with weaker encryption than that dataset's newest version, as `sync`
  does ([#1641](https://github.com/scttfrdmn/cargoship/issues/1641)). Since v0.57.0 a write-only
  writer that has lost its manifest cache, and so starts a new dataset, refuses the same way when its own
  prefix shows an encrypted manifest stored after every version of the watch path it can read, or
  that watch path's newest version records stronger encryption than its config's. It also refuses
  when that newest version's plaintext manifest isn't stored the way CargoShip stores one. A
  plaintext manifest that is stored the way CargoShip stores one isn't authenticated, though, so the
  check can't tell one planted with the writer's credentials from a genuine one
  ([#3001](https://github.com/scttfrdmn/cargoship/issues/3001)). A writer that can see no version of the
  watch path, because S3 refuses it the listing of part of its prefix or the read of the watch path's
  manifests, refuses a config that names `alias/aws/s3`; with no key it goes ahead, and its heartbeat
  says it couldn't check
  ([#3062](https://github.com/scttfrdmn/cargoship/issues/3062)). Put the setting back, or, to drop it on
  purpose, set `drop_encryption: true` on the watch path and re-sign the config
  (`--drop-encryption` in flag mode): the next cycle starts a new dataset. See
  [Encryption](/enterprise/ghost-ship#encryption).
  Writers provisioned before v0.46.0 need their IAM policy regenerated
  (`cargoship ghostship iam-policy --kms-key-arn …`) before they can use a key.

## Losing the key

Every object stored under `--kms-key-id`, and every `--encrypt-manifest` manifest,
is unreadable without that key. If the key is disabled, deleted (KMS deletes a key
only after a waiting period of 7 to 30 days), or its policy stops granting you
`kms:Decrypt`, the data can't be restored. Protect the key with the same care as
the data, and keep restore roles' `kms:Decrypt` grants in place.

## GPG key pairs

`cargoship create keys` generates an OpenPGP key pair:

```bash
cargoship create keys --name "Data Archive" --email archive@example.com
```

**No CargoShip command encrypts archives with these keys.** `upload`, `sync` and
`ghostship run` have no recipient or public-key option. Use the key pair with your
own OpenPGP tools if you need it; for encrypting CargoShip archives, use KMS as
described above. (The legacy suitcase format, removed in v0.6.0, could encrypt to a
GPG key.)

| Flag | Meaning | Default |
|------|---------|---------|
| `--type` | Key type: `rsa` or `x25519` | `rsa` |
| `--bits` | RSA key length | `4096` |
| `--name` | Name attached to the key | — |
| `--email` | Email attached to the key | — |
| `--no-passphrase` | Generate an **unencrypted** private key | `false` |
| `-d, --destination` | Directory to write the key files | current directory |

### Passphrase protection

The private key is encrypted with a passphrase. You'll be prompted for it, or
you can set `CARGOSHIP_GPG_PASSPHRASE` for non-interactive use:

```bash
export CARGOSHIP_GPG_PASSPHRASE='...'
cargoship create keys --name "Data Archive" --email archive@example.com
```

There is deliberately no `--passphrase` flag — a flag value ends up in shell
history, in `ps` output, and in CI logs that echo command lines.

::: warning `--no-passphrase` writes plaintext key material
`--no-passphrase` generates an unencrypted private key. Anyone who can read the
file can decrypt whatever was encrypted to it. Use it only where the file itself
is already protected by something else, and never on a shared filesystem.
:::

Existing `private.key` / `public.key` files are never overwritten — the command
fails instead, because a replaced private key cannot be recovered.

### Rotating a key generated before v0.23.0 {#rotating-pre-v0230-keys}

**Every private key CargoShip generated before v0.23.0 is unencrypted**, and by
default it was written into a temporary directory (`$TMPDIR`) rather than a
location you chose. Two consequences worth being blunt about:

- The passphrase option existed but was never applied, so supplying one did not
  protect the key. There was no way to get a protected key out of those versions.
- On multi-user systems `$TMPDIR` is often a shared filesystem, so the file may
  have been readable by others, and may also have been deleted from under you by
  a cleanup job.

No upgrade can fix a file already on disk. Rotation is a manual step. Treat
anything encrypted to an old public key (by your own tools, or by a pre-v0.6.0
suitcase archive) as exposed if the private key may have been read: rotating limits
future damage, but can't undo past exposure.

#### Steps

1. **Find the old keys.** They are likely still in your temp directory:

   ```bash
   ls -la "${TMPDIR:-/tmp}"/gpg-keys*
   ```

2. **Generate a replacement**, into a directory you choose, with a passphrase:

   ```bash
   mkdir -p ~/keys/cargoship && cd ~/keys/cargoship
   cargoship create keys --name "Data Archive" --email archive@example.com
   ```

3. **Confirm the new private key is actually encrypted.** Ask `gpg` what is in
   the packets:

   ```bash
   gpg --list-packets private.key | grep -i protection
   ```

   A protected key reports something like `iter+salt S2K, algo: 9, SHA1
   protection` and `skey[2]: [v4 protected]`. **Empty output means the key is
   not encrypted.**

   ::: warning Do not grep the key file for "ENCRYPTED"
   An armored PGP private key has no plaintext marker saying whether it is
   protected — the `BEGIN PGP PRIVATE KEY BLOCK` armor header is byte-for-byte
   identical either way. Searching the file for words like `ENCRYPTED` or
   `Passphrase` returns no match even for a correctly protected key, so it will
   tell you a safe key is unsafe. Only a tool that parses the packets, as in the
   command above, can answer this.
   :::

4. **Distribute the new public key** to whoever encrypts data for you.

5. **Re-encrypt anything that still matters** to the new key.

6. **Destroy the old private keys** once you are certain nothing you still need
   is encrypted only to them. On macOS and Linux:

   ```bash
   rm -rf "${TMPDIR:-/tmp}"/gpg-keys*
   ```

   Deleting a file does not reliably erase it from an SSD. If the key protected
   data you would report as breached, use full-disk-encryption key destruction or
   physical media destruction rather than `rm`.

::: tip Verify before you delete
Do step 6 last. If something you still need is encrypted only to the old key,
destroying that key destroys your access to it.
:::

## Best practices

::: tip
- **Use SSE-KMS with a dedicated key** for sensitive data — access is auditable
  and revocable through IAM/KMS.
- **Set `storage.kms_key_id` and `security.require_encryption: true`** in the
  config file so no upload, sync, migration or fleet agent's backup goes out
  unencrypted by mistake.
- **Add `--encrypt-manifest`** when file names or directory structure are
  themselves sensitive, not just contents.
- **Grant `kms:Decrypt` narrowly** — only the roles that must restore the data —
  and never schedule the key for deletion while data depends on it.
:::

## See also

- [Encryption metadata (format spec)](/reference/format/encryption) — how decryption info is recorded.
- [Uploading data](/guides/uploading) — where `--kms-key-id` and `--encrypt-manifest` fit in a run.
- [Security model](/project/security) — CargoShip's overall security posture.
- Reference: [Uploading & sync commands](/reference/commands/upload).
