# Integrity model

This page states what CargoShip promises about the integrity and recoverability
of your data — and, just as importantly, what it does **not**. It is written
like a threat model: descriptive, bounded, and backed by mechanisms you can
inspect and verify yourself, not by assurances you have to take on faith.

::: info Why "integrity model", not "guarantees"
No tool can promise your bytes are eternally safe — that depends on AWS, the
network, and hardware nobody controls. What CargoShip *can* do is make a
**narrow, checkable claim** and give you the tools to falsify it at any time.
That's the model below. For the separate question of *who can read* your data,
see the [Security model](/project/security).
:::

## The core claim

> **Every file CargoShip uploads is recorded with enough information to detect,
> on restore, any deviation from what was uploaded — and you can verify this
> yourself, with CargoShip or, with an unencrypted manifest and access to its
> objects and keys, without it.** See
> [recovering without CargoShip](/reference/format/#recovery-without-cargoship).

This is the same trust model that established backup tools (`restic`, `borg`)
rely on: integrity is not asserted once, it is **continuously and independently
checkable**. Three things make the claim real.

## 1. Integrity is checkable — `verify --deep`

Every upload records a SHA-256 checksum at two levels:

- **Per chunk** — the exact bytes of each stored `.tar.zst` object.
- **Per file** — the content of each individual file inside the archive. On by
  default for `upload` and `sync` (opt out with `--no-file-checksums`); the
  `ghostship` fleet agent always records them and offers no opt-out, so a signed
  config cannot quietly weaken an unattended writer's verifiability. Framed chunks
  written between v0.27.0 and v0.38.0 have no per-file checksum — see the
  granularity note below.

The algorithm is recorded in the manifest (`checksum_algorithm`), so a reader
always knows how to recompute.

[`cargoship verify`](/reference/commands/inspect) validates the manifest's
internal consistency. **`cargoship verify --deep`** goes further: it
re-downloads the stored objects, recomputes both levels of checksum, and
compares them to the manifest. It exits non-zero on **any** corrupted, missing,
or unverifiable file or chunk.

```bash
# Fast: manifest structure only.
cargoship verify s3://bucket/prefix/uploads/<upload-id>

# Deep: re-download and re-checksum the actual stored data.
cargoship verify s3://bucket/prefix/uploads/<upload-id> --deep
```

Deep verify is the mechanism behind the core claim, and it is deliberately strict
about one thing: it never reports data as verified when nothing recorded vouches
for the bytes. What it does *not* do is insist on a particular granularity.

::: tip The three outcomes, and what each proves
- **OK** — the file's own recorded SHA-256 matched the bytes fetched back. The
  strongest result: corruption is localised to that file.
- **Covered by chunk digest** — the file records no checksum of its own, but the
  chunk holding it hashed byte-identical to the digest the manifest recorded for
  that chunk. **This is a pass**: a matching chunk digest proves every byte of the
  chunk, which includes this file's bytes. What is weaker is only the *granularity
  of localisation* — a corrupt chunk implicates all of its files rather than naming
  one. It is counted and reported under its own name so the distinction stays
  visible instead of being folded into OK.
- **Unverifiable** — nothing recorded vouches for the bytes: no per-file checksum
  *and* no usable chunk digest, or a `checksum_algorithm` that cannot be
  recomputed. **This fails.**

A file is never reported covered by a chunk that chunk-level verification would
itself reject, and a per-file checksum that *mismatches* always fails even when
the surrounding chunk is intact.
:::

Uploads from v0.27.0 to v0.37.x do not record a per-file SHA-256 on framed chunks, so
**covered by chunk digest is the normal result for those datasets**, not an
exception. Before this was implemented, deep verify reported every such file as
unverifiable and exited non-zero — failing on healthy data
([#713](https://github.com/scttfrdmn/cargoship/issues/713)).

Direct uploads (the small-file fast path) store one object per file and record no
chunks at all; those files are verified as individual objects against their own
checksums ([#724](https://github.com/scttfrdmn/cargoship/issues/724)). An object
that is absent is reported missing; one whose size contradicts the manifest is
reported corrupt even when no checksum was recorded.

### Verify on restore, too

`verify --deep` is an explicit audit, but you don't have to remember to run it
to be protected on the path that matters most. **`cargoship restore` verifies
each file's checksum as it writes**, and **refuses to write a file whose stored
bytes don't match the manifest** — it counts that file as failed rather than
handing you corrupt data. A file with no recorded checksum is checked through its
chunk's digest instead (the chunk's SHA-256, or every frame's checksum for a
framed chunk) and is kept only if that matches. A file whose chunk records no
such digest (an archive from before CargoShip recorded them) restores unchecked.
Pass `--no-verify` to skip the check when
throughput matters more than catching corruption.

## 2. The format is open

Integrity you can only check with the tool that wrote the data is weak
integrity. CargoShip's on-disk format is **open, documented, and versioned**:

- Chunks are `tar` archives, usually compressed with `zstd` as a series of
  independently decodable frames (one every 16 MiB by default), which `zstd -d`
  decodes as one stream; chunks of already-compressed files are plain `.tar`.
  Direct-upload objects are the files themselves.
- The manifest is gzip-compressed JSON with a
  [published schema](/reference/format/manifest).
- The full wire format is specified in the
  [Archive & Manifest Format Spec](/reference/format/).

This is enforced, not just claimed:

- A **machine-checkable JSON Schema** ships in the repo
  (`pkg/manifest/schema.json`) and is **drift-checked in CI** against the Go
  structs, so the schema, the code, and the docs cannot silently diverge.
- An **independent-reader test** extracts a manifest and a file using only
  standard-library tooling (`gzip`, `json`, `tar`) plus `zstd` — none of
  CargoShip's own code — proving the spec is sufficient for a third party to
  recover data in any language.
- **Version fixtures** are checked in: the manifest this release writes must keep parsing and
  validating, so a change to the structs or schema can't silently orphan what it wrote, and the
  `v2.0` to `v2.3` manifests earlier releases wrote must keep being refused with the
  [format floor](/reference/format/#format-floor-since-v0-58-0)'s one message (since v0.58.0).

If CargoShip disappeared tomorrow, an upload with an unencrypted manifest
would still come back with common tools, given access to its objects and keys:
`gzip`, `tar` and a JSON parser ship with every Unix system, and `zstd` is one
package away (`brew install zstd` on macOS). See
[recovering without CargoShip](/reference/format/#recovery-without-cargoship).

## 3. The claim is tested continuously

The integrity mechanisms are exercised on every change, not just at release:

- Emulator-based round-trip tests (upload → download → verify) run on every PR,
  credential-free.
- A real-AWS integration lane runs the same round-trip against a real S3 bucket
  on **every release tag**, and the result is published as a
  [verification report](/project/verification-reports). The lane runs alongside
  publishing, and its report attaches to the release afterwards. A failure is
  recorded, not blocking: v0.43.0 and v0.44.0 shipped with failing runs (both from
  emulator-only tests, with the corpus round-tripping byte-identical), and the next
  patch carried the fix. A weekly canary runs the same lane to catch environmental
  drift between releases. It deliberately does *not* run per-PR: it needs real
  credentials and mutates a shared bucket, and the emulator lane above already
  guards every change.
- The deep-verify path is tested against **deliberately corrupted** objects —
  the test suite confirms that flipping a byte in storage makes `verify --deep`
  fail loudly. Detecting corruption is the guarantee; the tests prove it detects.
- The format and verification code is **fuzzed** — see below.

### Fuzzing the trust surface

Hand-written tests cover the cases someone thought of. Fuzzing covers the ones
nobody did, which is exactly where integrity bugs hide: a manifest is external
input, and the code that parses it, resolves S3 keys from it, and turns its
recorded paths into local filenames is all reachable from data CargoShip did not
author.

So those functions are fuzzed against **invariants**, not just for crashes:

| Target | Invariant |
| --- | --- |
| Restore path sanitizer | An accepted path always lands **inside** the destination directory. A violation is a [path traversal](/project/security), not a wrong answer. |
| S3 key resolver | A resolved key is never a URL, is always prefix-scoped, and resolving twice changes nothing. |
| Schema validator | Any manifest CargoShip writes validates against its own [published schema](/reference/format/manifest). |
| Manifest (de)serializers | Arbitrary bytes never panic; a parsed manifest re-serializes byte-identically. |

Every pull request runs a short burst against each target; a weekly lane runs
them roughly 40× longer. Every crashing input ever found is committed to the
repository as permanent regression corpus, so a fixed bug is re-tested on every
run forever. This has already found real defects that tests missed — including a
resolver that destroyed any object key containing `://` in a filename, and
manifests being written in a shape the published schema rejected.

## What CargoShip does **not** promise

Being explicit about the boundaries is part of the model:

- **Not durability.** CargoShip does not protect against AWS losing an object,
  a bucket being deleted, or a region outage. That is S3's durability domain
  (and your bucket policy, versioning, and replication choices). CargoShip lets
  you **detect** loss on restore; it does not prevent it. Enable S3 Versioning
  and appropriate replication for durability.
- **Not tamper-proofing against an attacker with write access.** The checksums
  detect accidental corruption and bitrot. An adversary who can rewrite *both*
  a chunk and the manifest it's checksummed in could produce a self-consistent
  forgery. When the data is under a KMS key, readers refuse a plaintext manifest
  that isn't stored under that key, which narrows this to someone who can use
  the key: anyone allowed `kms:GenerateDataKey` on it, each fleet writer for its
  own prefix included, can still write a plaintext manifest the check accepts
  (see [Plaintext manifests over KMS-encrypted data](/project/security#plaintext-manifests-over-kms-encrypted-data)).
  For confidentiality and authenticated metadata, use
  [manifest encryption](/project/security). An encrypted manifest shows that
  it hasn't changed since it was sealed, and the KMS key it was sealed under,
  not that the key is your dataset's. Since v0.54.0 reads and writers judge
  that key against the keys of the versions and data below it, and against
  the keys `--trust-manifest-key` names, so the metadata is authenticated
  only as far as the keys trusted are. Anyone who may use one of them can
  still seal a manifest the check accepts, and some plants only the bucket's
  controls close (see "What it can't detect" in
  [Encrypted manifests and the key they are sealed under](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under)).
  For immutability, use S3 Object
  Lock — and audit that it's actually enabled with
  [`cargoship fleet lock-status`](/enterprise/ghost-ship), which reports bucket
  versioning + Object Lock + the abort-incomplete-MPU lifecycle rule.
- **Fleet mode narrows the write-access threat.** A fleet agent's IAM is
  **write-only and delete-free** (PutObject on its own `writers/<id>/` prefix,
  GetObject only on its signed config and, since v0.51.0, its own manifests, no
  `s3:DeleteObject`, and `kms:Decrypt` only through S3), so a compromised agent
  cannot read its own or other writers' data, or delete anything.
  It *can* overwrite objects in its own prefix, chunks and manifests included:
  without S3 Versioning that replaces history. With S3 Versioning + Object Lock on
  the bucket, the earlier versions survive, and even a stolen *delete-capable*
  control credential can't destroy history within the retention window. The agent's config is pulled from S3 and **ed25519
  signature-verified** (keep-last-good on a bad refresh, and scope-widening
  requires an explicit signed opt-in), so a tampered config can't redirect what a
  writer reads or deletes. See [fleet mode](/enterprise/ghost-ship).
- **Not verification of data CargoShip never saw.** Deep verify confirms stored
  bytes match what was recorded *at upload time*. It cannot vouch for a file
  that was already corrupt on disk before upload — checksum what matters at the
  source if that is a concern.
- **Not a snapshot of files that are being written.** CargoShip reads each file
  as it is at that moment. Since v0.53.0 a file that changed while a run read
  it is left out of the run, which exits `1`, rather than stored torn
  ([Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload)).
  S3's own checksum doesn't catch such a file: over HTTPS, aws-sdk-go-v2
  computes it from the bytes as they are sent and sends it after them, so S3
  stores the changed bytes and answers `200`
  ([#2602](https://github.com/scttfrdmn/cargoship/issues/2602)). CargoShip's
  own checks of each file's size, modification time and status change time are
  what find the change.
  To back such files up, upload from a filesystem snapshot or an application's
  dump, or pause the writers
  ([Backing up live data](/guides/backing-up-live-data)).
- **Not detection of a copy an earlier release stored torn.** Before v0.53.0 a
  file rewritten in place while it was read could be stored torn, with the
  checksum of the torn bytes
  ([#2200](https://github.com/scttfrdmn/cargoship/issues/2200)), so `verify --deep` passes it: deep verify proves the bytes
  match the manifest, not that the file was whole. Restore such a file, such as
  a database or VM image that was being written during its upload, and check it
  with the application's own tools. Before v0.54.0, two more cases kept bytes
  that `verify --deep` passes: a resume skipped a stored file whose size and
  modification time were unchanged without reading it again, so a file
  rewritten in place at its size with its time put back kept the bytes the
  interrupted run stored
  ([#2369](https://github.com/scttfrdmn/cargoship/issues/2369)); and on
  Windows each check of whether a file changed compared only its size and last
  write time, so such a rewrite could be stored torn
  ([#2418](https://github.com/scttfrdmn/cargoship/issues/2418)).
  [Check your existing data once](/start/upgrading#check-your-existing-data-once)
  says how to find them.
- **Standalone auditing is not automatic.** Restore verifies as it writes (see
  above), so the recovery path is guarded by default. But the proactive
  `verify --deep` audit — re-downloading data to catch bitrot *before* you need
  a restore — costs GET requests and transfer and is a command you run (or
  schedule), not a background process. Run it periodically for long-term
  archives.

## Verifying for yourself

You never have to trust this page. To confirm integrity end to end:

```bash
# 1. Deep-verify a completed upload against its manifest.
cargoship verify s3://bucket/prefix/uploads/<upload-id> --deep

# 2. Or, with an unencrypted manifest and access to its objects and keys,
#    bypass CargoShip entirely — pull a chunk and extract with standard tools.
#    (gunzip -c manifest.json.gz | jq shows which chunk holds which file. What
#    that takes: /reference/format/#recovery-without-cargoship.)
aws s3 cp s3://bucket/prefix/uploads/<upload-id>/shard-0/chunk-0.tar.zst .
zstd -dc chunk-0.tar.zst | tar xf -      # a plain chunk-N.tar needs only tar xf

# 3. Recompute a file's checksum and compare it to the manifest's record.
sha256sum path/to/restored/file
```

If step 3's digest matches the `checksum` recorded for that file in the
manifest, the file is byte-identical to what was uploaded. That check depends on
nothing but `sha256sum` and a JSON parser — which is the whole point.

And you don't have to take the claim on faith for a given release either. The
same round trip is run against real S3 on each release tag, and the result is
published with the release: how many files and bytes round-tripped
byte-identical, through the direct and chunked paths, and how many integration
suites passed. See [the published reports](/project/verification-reports#published-reports),
newest first, each linked to its release.

## See also

- [Verification reports](/project/verification-reports) — dated, per-release
  evidence this claim held on real S3
- [`verify` command reference](/reference/commands/inspect)
- [Archive & Manifest Format Spec](/reference/format/)
- [Manifest schema](/reference/format/manifest)
- [Security model](/project/security) — confidentiality and encryption
- [Recovery & operations runbook](/reference/recovery)
