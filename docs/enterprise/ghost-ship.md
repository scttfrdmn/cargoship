# ghost-ship

A ghost ship is an unattended, **write-only** CargoShip agent deployed to a remote box
(a NAS, lab server, or workstation) that backs up its own directories to S3 on a
schedule — no data round-trip through a central host, and no inbound network. Run a
**fleet** of them against one bucket: each is isolated to its own `writers/<id>/`
prefix, pulls a signed config from S3, and can only append to its own subtree — never
read, decrypt, or delete anyone else's data.

For a step-by-step walkthrough, see the [fleet tutorial](/enterprise/fleet-tutorial).

## How it works

Each ghost ship runs `cargoship ghostship run` — CargoShip's real incremental-sync
engine, scheduled and headless. Every cycle it scans its `watch_paths`, uploads only
what changed since its last manifest (chunked archives + manifests + dataset
versioning), and writes a heartbeat you read with `cargoship fleet status`. Its config
is pulled from S3 and signature-verified (see [Signed config over S3](#signed-config-over-s3-pull-mode)),
and the writer's IAM is write-only and delete-free.

```yaml
# box.yaml — a ghostship sync config. Sign it and upload to <base>/fleet/<id>/; the
# agent pulls + verifies it. See the fleet tutorial for the full flow.
id: lab-nas-1
writer_id: lab-nas-1          # isolates this box under writers/lab-nas-1/
version: 1                    # bump on every change; reported in the heartbeat
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd   # optional: SSE-KMS under the fleet key
watch_paths:
  - path: /volume1/research-data
    storage_class: STANDARD_IA
    exclude_patterns: ["#recycle", ".aws", ".ssh", "@eaDir", ".DS_Store"]
  - path: /volume1/Documents
scan_interval: 1h
```

A writer id is 1 to 63 characters from `A-Z`, `a-z`, `0-9`, `.`, `_` and `-`, and can't
be only dots or contain `..`. It becomes a key segment, an IAM policy resource and an
IAM user name, so anything else (`*`, `?`, `${…}`, `.`) is refused rather than
widening the writer's scope. `--writer-id auto` derives a valid one from the host.

Add `tag_chunks: true` at the top level, or pass `ghostship run --tag-chunks`, to
write every chunk with the `cargoship-object=chunk` tag. That tag is what
[lifecycle templates](/guides/cost/lifecycle) tier by. It's off by default, and
it uses the writer policy's `s3:PutObjectTagging` grant.

`archival_rules` — the legacy per-file model (match by pattern + minimum age, pick a
storage class, delete-after-archive) — are **advisory-only in sync mode**: `ghostship
run` does directory sync and ignores them. They remain in the config schema for the
dormant rule-based daemon, not the fleet.

## `watch_paths` reference

Each entry names one directory to back up. Only `path` is required.

| Field | Status | What it does |
|---|---|---|
| `path` | **works** | Absolute path to back up. Mount it into the container read-only at the same path. |
| `exclude_patterns` | **works** | Patterns to omit (see below). |
| `storage_class` | **works** | Per-path S3 storage class, e.g. `STANDARD_IA`, `GLACIER_IR`. |
| `include_patterns` | **accepted, not implemented** | Parsed and validated, then ignored ([#710](https://github.com/scttfrdmn/cargoship/issues/710)). |
| `min_age` | **accepted, not implemented** | Same. |
| `recursive` | **accepted, not implemented** | Directories are always walked recursively. |

::: warning The three unimplemented fields are silently inert
`validate-config` accepts them and `sign-config` signs them, so a config can *look*
like it filters and not. Until [#710](https://github.com/scttfrdmn/cargoship/issues/710)
lands, express every exclusion through `exclude_patterns`.
:::

### `exclude_patterns`

Matched against each entry's path **relative to `path`**, using
[`filepath.Match`](https://pkg.go.dev/path/filepath#Match) syntax (`*`, `?`, `[...]`,
none of which cross `/`). A pattern matches when it matches:

1. the whole relative path; **or**
2. for a pattern containing `/`, that path **or anything beneath it** (subtree); **or**
3. otherwise, **any single path segment** — which is what makes directory exclusion work.

Rule 3 is the important one: `#recycle` excludes the directory *and everything under
it*, because the first segment of `#recycle/2026/notes.txt` matches. A trailing slash
is optional (`cache/` is the same as `cache`).

`**` is deliberately **not** supported: per-segment matching already covers subtree
exclusion. Patterns like `erebus-work/**/*.log` are tracked in
[#710](https://github.com/scttfrdmn/cargoship/issues/710).

```yaml
watch_paths:
  - path: /volume1/homes/alice
    exclude_patterns:
      - "#recycle"        # the NAS recycle bin - often most of the volume
      - ".aws"            # never archive credentials
      - ".ssh"            # never archive private keys
      - "@eaDir"          # Synology thumbnail/index metadata, nested everywhere
      - ".DS_Store"
      - "*.tmp"           # basename glob, in any directory
      - "build/cache"     # one specific subtree
```

::: tip Credentials
`.aws` and `.ssh` are worth excluding on principle. A backup is a copy you will later
restore somewhere else, and an archive is only as private as the bucket it sits in.
:::

Exclusions apply to **both** the uploader and the change-detection pass, so excluded
files are not merely skipped — they stop being reported as new work on every cycle
([#716](https://github.com/scttfrdmn/cargoship/issues/716)). Excluded directories are
pruned rather than walked, so a large excluded tree costs nothing per cycle.

Changing `exclude_patterns` for a path that is already backed up stops those files
being uploaded; with `track_deletes` on, the next cycle records them as deleted.

## Provisioning a writer (`init`)

`cargoship ghostship init` scaffolds a complete, deployable bundle for one writer —
a **write-only** IAM policy, a signed-config skeleton, a `compose.yaml` that mounts
credentials as a file (never env), and the baked config-signing public key:

```bash
cargoship ghostship config-keygen --out ./keys        # once per fleet
cargoship ghostship init s3://backups/nas --writer-id lab-nas-1 \
  --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd \
  --public-key ./keys/config-signing-public.pem --out ./lab-nas-1
```

By default it makes no AWS calls — attach the emitted `iam-policy.json` to a new IAM
identity with your own tooling. That policy is the genuine write-only footprint
(`ghostship iam-policy --write-only` emits it standalone): `s3:PutObject` and
`s3:PutObjectTagging` (used only with `tag_chunks: true`, for the lifecycle chunk tag) on
the writer's own prefix, scoped `s3:ListBucket`, read-only `s3:GetObject` on its config, and
on the fleet key `kms:GenerateDataKey` plus `kms:Decrypt` **only through S3**
(`kms:ViaService`), which AWS requires for an SSE-KMS multipart upload. A compromised
writer can neither read back, decrypt, nor delete any data. (Without read access to its
previous manifest, the agent diffs against its local manifest cache.) With `--kms-key-arn`
the config skeleton also sets `s3_config.kms_key_id`, so the agent stores data and
manifests under the key (see [Encryption](#encryption)). The bundle README walks through
signing + uploading the config and `docker compose up -d`.

**`--mint` (turnkey provisioning).** If the control-machine credentials have
`iam:Create*`, `ghostship init --mint` provisions the identity live: it creates the IAM
user `cargoship-writer-<id>`, attaches the write-only policy, creates an access key,
writes `aws-credentials` (0600) into the bundle, and runs the #529 access preflight.
Decommission with **`cargoship ghostship scuttle <id>`** — it deletes the access keys,
detaches + deletes the cargoship-managed policy, and deletes the user (idempotent; only
the cargoship policy is deleted). `--purge-data s3://BUCKET/BASE --yes` additionally
deletes that writer's `<BASE>/fleet/<id>/` config and any `<BASE>/writers/<id>/` data. The
base is required, so the purge can't reach another fleet in the same bucket.

::: warning Data written from a signed config
An agent running `ghostship run --config-url` writes its backups to `writers/<id>/` at
the **bucket root**. Every fleet in the bucket with a writer of that name shares that
path, so `--purge-data` reports it instead of deleting it. Once you've checked no other
fleet uses the writer name, delete it with
`cargoship scuttle --bucket BUCKET --prefix writers/<id>`.
:::

## Deployment

The recommended path is the bundle `cargoship ghostship init` emits (see
[Provisioning a writer](#provisioning-a-writer-init) above): it writes a `compose.yaml`
that runs `ghostship run --config-url` in signed-config pull mode, mounts AWS
credentials as a **file** (never env), and keeps a state volume. Deploy it with:

```bash
docker compose -f ./lab-nas-1/compose.yaml up -d
```

The image runs on QNAP Container Station / Synology Container Manager and any Docker
host; mount the data directories read-only. The emitted compose sets `--region`
explicitly (below) and `restart: unless-stopped`.

::: warning Region and platform
Set the region explicitly (the emitted compose passes `--region`; if you run the binary
directly, set `AWS_DEFAULT_REGION` to the bucket's region). The AWS SDK prioritizes the
environment variable over the config file, and a mismatch causes S3 301
`PermanentRedirect` errors. QNAP/Synology are typically x86_64 — run images with
`--platform linux/amd64` to avoid exec-format errors.
:::

A plain `docker run` also works if you manage the config + credentials yourself
(mount the signed config's public key + an `~/.aws/credentials` file, and invoke
`ghostship run --config-url s3://BUCKET/BASE --public-key … --writer-id …`).

## Signed config over S3 (pull mode)

Instead of shipping a config file to every box, the fleet can pull a **signed** config
from S3. The operator signs the config with an ed25519 key; each agent bakes only the
**public** key and refuses any config that doesn't verify — so a tampered or
attacker-substituted config can't tell a box what to back up.

```bash
# once, on the control machine:
cargoship ghostship config-keygen --out ./fleet-keys      # private + public PEM
cargoship ghostship sign-config box.yaml --key ./fleet-keys/config-signing-private.pem \
  --config-url s3://backups/nas                            # binds it to lab-nas-1 there

# upload the config + its signature to the control prefix:
aws s3 cp box.yaml     s3://backups/nas/fleet/lab-nas-1/config.yaml
aws s3 cp box.yaml.sig s3://backups/nas/fleet/lab-nas-1/config.yaml.sig

# on each agent (bake only the public key):
cargoship ghostship run --config-url s3://backups/nas \
  --public-key /etc/cargoship/config-signing-public.pem --writer-id lab-nas-1 --once
```

The config lives under a **control prefix** `fleet/<id>/`, separate from the
`writers/<id>/` data prefix, and the writer's IAM grants only read there
(`cargoship ghostship iam-policy` emits it). Bump the config's `version` before signing
— each writer reports the version it is running in its heartbeat (`fleet status`), so a
bad rollout is visible fleet-wide. Verification is fail-closed: an unsigned, wrong-key,
or tampered config is refused and nothing is backed up.

**Bound to one writer.** `sign-config --config-url s3://BUCKET/BASE` signs the writer id
(`--writer-id`, else the config's `writer_id`, else its `id`) and the control location
`s3://BUCKET/BASE/fleet/<id>` together with the config bytes. An agent verifies against
its own `--writer-id` and `--config-url`, so a config copied to another writer's control
prefix, another base or another bucket is refused, even though the whole fleet shares
one signing key. `validate-config --public-key` prints what a signature is bound to.

**Keep-last-good.** The agent re-pulls and re-verifies the config every cycle and swaps
only if it is a valid signed config. If a refresh fails — S3 unreachable, unsigned, bad
signature, invalid, or refused by one of the checks below — it keeps running the
**last-good** config, keeps backing up, and reports `config_error` in its heartbeat
(visible in `fleet status`) while still reporting the version it is actually running.
Push a fixed, re-signed config and the next cycle adopts it automatically.

**The last-good config survives restarts.** Each adopted config, with its signature, is
saved under `~/.cargoship/fleet-baseline/` (`--config-baseline-dir`; the compose file's
`cargoship-state` volume keeps it). On start, and on every `--once` run, the pulled
config is checked against that saved one exactly as a refresh is. If it is refused, the
agent runs the saved config instead, and `--once` exits non-zero so cron notices. Only a
writer with no saved config (its first start) has nothing to fall back to, and refuses
to run. Three checks apply against the last-good config:

- **No rollback.** A config whose `version` is lower than the one adopted is refused, so
  an older signed config replayed into the control prefix can't take effect.
- **No return to the old signature format.** Signatures made before v0.46.0 bind
  nothing but the bytes. They are still accepted, with a warning, until the writer adopts
  a bound one; after that an unbound config is refused. Upgrade the agents first, then
  re-sign each config with `--config-url` (an older agent can't verify a bound
  signature).
- **No silent scope-widening** (below).

**No silent scope-widening.** A signature proves the operator authored a config, but a
pulled config that *widens* what the writer reads or deletes — adds/broadens a watch
path, flips `recursive` on, adds includes, removes excludes, or enables
`delete_after_archive` — is refused unless it also sets `allow_scope_expansion: true`
(itself inside the signed bytes). Without that explicit opt-in the daemon keeps the
last-good config and reports `config_error`. Set `allow_scope_expansion: true` on the
rollout that legitimately widens scope; you can validate this before deploy with
`cargoship ghostship validate-config new.yaml --baseline deployed.yaml` (it prints
`WIDENS-SCOPE:` lines).

## Security

- Runs as a non-root user; data and AWS credentials are mounted read-only.
- Outbound HTTPS to S3 only; a ghost ship opens no listening port.
- Config is pulled read-only and signature-verified (see above); the writer cannot write
  its own control prefix.
- Optional KMS encryption under a fleet key (see [Encryption](#encryption)).

### Encryption

Fleet data is encrypted under a customer-managed KMS key only when the config names one:

```yaml
encrypt_manifest: true      # optional; needs kms_key_id
s3_config:
  bucket: backups
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd
```

- `s3_config.kms_key_id` stores every data object and manifest SSE-KMS under that key,
  like `cargoship sync --kms-key-id`. Without it, objects get the bucket's default
  encryption. `ghostship run --kms-key-id` sets the same for a flag-mode agent; when both
  are given they must agree.
- `encrypt_manifest: true` also envelope-encrypts each manifest (like
  `--encrypt-manifest`) and packs every file into chunks, so no object key or manifest
  readable without the key names a file.
- A pulled config that drops `kms_key_id` or `encrypt_manifest` is refused unless it sets
  `allow_scope_expansion: true`, like a scope widening.
- The heartbeat (`writers/<id>/status.json`) is stored SSE-KMS under the same key. The
  writer policy's `kms:GenerateDataKey` on that key covers it. Reading heartbeats
  (`fleet status`, `fleet monitor`, the dashboard) needs `kms:Decrypt` on the key; a
  heartbeat the control side can't read is reported as an error, not skipped.

`s3_config.storage_class` is likewise the default storage class for every watch path; a
watch path's own `storage_class` overrides it.

## Monitoring

Each backup cycle writes a heartbeat to `writers/<id>/status.json`. Read the fleet from
the control side (read-only — no agent identity needed):

```bash
cargoship fleet status  s3://my-bucket/backups            # last check-in, health, per writer
cargoship fleet monitor s3://my-bucket/backups --once     # alert on writers gone stale
```

`fleet monitor` fires a stale-writer alert (and evaluates budgets) through the channels you
configure with `cargoship alerts`; run it on a schedule from the control machine. With
`--once` it exits 1 when a writer is stale or an alert or budget check fails. Local
container health is still just:

```bash
docker ps | grep cargoship-ghost
docker logs cargoship-ghost-container --tail 20
```

## Retention, lifecycle & immutability

The agent is **write-only and delete-free** — its IAM policy grants no `s3:DeleteObject`, so
a compromised agent can only append to its own prefix, never destroy history. The flip side:
**all deletion happens on the control machine**, where the delete-capable credential lives.

### Control-side retention

Prune old dataset versions from the control machine, never the agent:

```bash
cargoship dataset prune --dataset-id <id> --keep-last 30 --region <r>
```

`dataset prune` needs `s3:DeleteObjects` — exactly the permission the agent withholds — so it
belongs to an operator role, not the fleet. (It does not yet support encrypted-manifest
datasets; those are retained until that lands.)

### Lifecycle hygiene (the agent never cleans up)

The agent's partial/rollback cleanup is intentionally disabled (it can't delete). Add an S3
lifecycle rule so failed multipart uploads don't accrue cost forever:

- `AbortIncompleteMultipartUpload` after e.g. 7 days, covering `<base>/writers/` (or the
  whole bucket) with no tag or size filter. A rule scoped to other objects doesn't count.

`ghostship init` writes this rule as `bucket-lifecycle.json`. Apply it with
`cargoship lifecycle --bucket BUCKET --import bucket-lifecycle.json`, which merges it into
the bucket's lifecycle configuration. `aws s3api put-bucket-lifecycle-configuration`
replaces every rule on the bucket, so don't use it on a shared bucket.

### Immutability backstop (versioning + Object Lock)

Enable **S3 Versioning + Object Lock (governance mode)** on the fleet bucket so that even a
*stolen delete-capable control credential* can't destroy history within the retention window.
Object Lock requires versioning and is set at (or, on a versioned bucket, via
`PutObjectLockConfiguration` per the AWS docs) bucket setup — it is deliberately **not** agent
code. Governance mode can be bypassed only by a principal holding
`s3:BypassGovernanceRetention`; compliance mode cannot be bypassed by anyone, including root.

Verify the backstop is actually in place (read-only, changes nothing):

```bash
cargoship fleet lock-status s3://my-bucket/backups
```

It audits versioning, Object Lock (mode + default retention), and the abort-incomplete-MPU
lifecycle rule, and prints remediation for anything missing.

### CMK custody is the long-term recovery SPOF

Use a **dedicated fleet CMK**: the agent gets `kms:GenerateDataKey` (+ `kms:Decrypt` only
through S3, which AWS requires for SSE-KMS multipart uploads) on that one key; a separate
restore/break-glass role holds `kms:Decrypt`. Be honest about the trade: with no scheduled deletion and immutable
history, **losing the CMK means losing the data**. Treat the key as the crown jewel — enable
key rotation, back up / multi-Region the key material, and guard its key policy accordingly.

## Disaster recovery: restore a writer to a new box

A ghostship's backups do not depend on the box that wrote them. If a NAS/server dies,
recover its **entire** backup onto any machine with read access to the bucket (and, if the
data is encrypted, `kms:Decrypt` on the key) — you do **not** need the old box, its
writer id, or any local state.

1. **Find the upload** — list the writer's uploads:
   ```bash
   cargoship dashboard s3://my-bucket/backups
   # or inspect the prefix directly:
   #   s3://my-bucket/backups/writers/<writer-id>/uploads/<upload-id>/
   ```
2. **Provision read / break-glass access** — a restore identity needs only
   `s3:GetObject` + `s3:ListBucket` on the writer's prefix (plus `kms:Decrypt` on the CMK
   if encrypted): the read-only inverse of the write-only policy that
   `cargoship ghostship iam-policy` emits.
3. **Restore the whole upload** to a fresh directory:
   ```bash
   cargoship restore s3://my-bucket/backups/writers/<writer-id>/uploads/<upload-id> ./restored --all
   ```
   `--all` reconstructs every file in the upload. Restore is self-describing — the manifest
   carries the chunk layout and (encrypted) data-key references; no writer identity or agent
   state is consulted.
4. **Verify** (optional):
   ```bash
   cargoship verify s3://my-bucket/backups/writers/<writer-id>/uploads/<upload-id>
   ```

This recovery path is exercised end-to-end in the emulator (`TestGhostshipRun_DisasterRecovery`)
and against real S3 (writer-scoped round-trip), and is surfaced in the per-release
[verification report](/project/verification-reports).

## See also

- [Distributed / Enterprise overview](/enterprise/).
- [QNAP / NAS deployment](/enterprise/qnap) — step-by-step QNAP guide.
