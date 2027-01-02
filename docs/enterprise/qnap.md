# QNAP / Synology NAS deployment

Deploy a CargoShip [fleet writer](/enterprise/ghost-ship) on a NAS: an unattended,
**write-only** agent that backs up the NAS's own directories to S3 on a schedule and pulls
a **signed** config from S3. It can list its own prefix and read its own manifests by
exact name (S3 decrypts them under the fleet key on its behalf); it can't read any chunk
or direct-upload file, delete anything, or reach another writer. With
`encrypt_manifest: true` it can't open its manifests either. (It can overwrite objects in
its own prefix; step 8 makes the history tamper-resistant.)

Written for QNAP Container Station; Synology Container Manager is the same picture with
its own volume paths. You drive setup from a **control machine** (your laptop) and the
NAS only ever runs the agent.

::: tip Incremental sync works under the strict write-only policy
Since v0.51.0 the write-only policy lets the agent read its own manifests by exact name
([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)), so each cycle diffs
against the previous manifest in S3 and uploads only the delta. A writer that can't read
it, because the config sets `encrypt_manifest: true` or its policy was made before
v0.51.0, uses a **local manifest cache** instead: after each successful cycle it records
what it stored, and the next cycle diffs against that instead of treating every file as
new. Either way a write-only agent uploads only the delta, with no read access to its
data.

The cache lives in the container's `cargoship-state` volume
(`~/.cargoship/manifest-cache`), which is why the compose file mounts it: delete that
volume and the next cycle is a full sync again.

Two things to know:

- **S3 always wins.** The cache is consulted only when S3 denies access to the previous
  manifest. It is a fallback, never an override. Any other read failure (throttling, a
  corrupt manifest, a version chain with a missing ancestor) fails the cycle, and the
  heartbeat shows the error. Before v0.44.0 the agent fell back to the cache and kept
  writing versions on top of a chain it couldn't restore.
- **It is trusted for 30 days.** The cache cannot tell that objects it vouches for were
  deleted or expired by a lifecycle rule, so it expires. Since v0.52.0 the cycle then
  lists what the entry names, and refreshes the entry when all of it is still stored. It
  uploads a full version only when something is missing, or when its role may not list
  its prefix ([Ghost Ship](/enterprise/ghost-ship#an-expired-cache-entry-is-re-validated)).
  Before v0.52.0 a quiescent dataset did one full cycle a month.

Use `--no-manifest-cache` to switch it off (every cycle becomes a full sync). A
`--manifest-cache-dir` given with it is ignored, as no directory is read or written;
since v0.55.0 the agent says so in a warning at startup
([#2630](https://github.com/scttfrdmn/cargoship/issues/2630)). If you
ever suspect the cache, stop the agent and delete `manifest-cache/` from the
`cargoship-state` volume: the next cycle is a full sync that rebuilds it.
`ghostship run` has no `--force`. The heartbeat reports which source each cycle used —
`delta_source` (in `cargoship fleet status --json`) is `s3`, `cache` or `none`; a writer
stuck on `none` is re-uploading everything.
:::

::: warning The non-strict policy is still an option
If you would rather the agent read its own manifest from S3 than rely on local state,
emit the non-strict policy (drop `--write-only`):

```bash
cargoship ghostship iam-policy s3://my-bucket/nas --writer-id lab-nas-1 \
  --kms-key-arn arn:aws:kms:… > iam-policy.json
```

That grants `GetObject` on **its own prefix only** (plus `kms:Decrypt` on the one fleet
key). It is still delete-free and still cannot touch another writer's data. This is no
longer required for incremental sync — it is a choice between trusting S3 reads and
trusting local cached state.

Like `init`, it scopes data to `writers/lab-nas-1/` at the bucket root, where a
`--config-url` agent writes. For a cron'd `cargoship sync --writer-id lab-nas-1` to
`s3://my-bucket/nas`, which writes under `nas/writers/lab-nas-1/`, add `--data-under-base`.
A policy generated before v0.46.0 lacks the `kms:Decrypt`-through-S3 grant that SSE-KMS
uploads need; regenerate it before you add `kms_key_id` to the config.
:::

## Prerequisites

- **On the NAS:** Container Station (QNAP) or Container Manager (Synology), and SSH.
- **On your control machine:** `cargoship` installed ([install](/start/install)), AWS
  credentials that can create IAM identities (or your own IAM tooling), and an existing
  S3 bucket.
- The NAS needs **outbound HTTPS only**. No inbound port, no port forwarding.

::: tip Architecture is handled for you
The published image is a multi-arch manifest (`linux/amd64` + `linux/arm64`), so the same
reference works on older Intel NAS boxes and newer ARM ones. You no longer build or
transfer an image — that is what the old version of this guide did.

Container Station's docker binary is not on `PATH` for SSH sessions. It is at
`/share/<volume>/.qpkg/container-station/bin/docker`, and a NAS with several volumes
can have one per volume (`ZFS1_DATA`, `ZFS2_DATA`, `ZFS530_DATA`, …), so a glob can
match several. Pick one and use it everywhere:

```bash
DOCKER=$(ls -d /share/*/.qpkg/container-station/bin/docker 2>/dev/null | head -n 1)
echo "${DOCKER:?no Container Station docker under /share/*/.qpkg}"
```

`head -n 1` takes the first in name order, so it picks the same one every time. The
`echo` prints the path, or fails with that message if there is none. Below, `docker`
means `"$DOCKER"`.
:::

## 1. Create the fleet signing key (control machine, once)

The operator signs configs; the NAS only ever holds the **public** half.

```bash
cargoship ghostship config-keygen --out ./fleet-keys
```

Keep `config-signing-private.pem` off the NAS. Anyone holding it can tell your fleet what
to back up.

## 2. Scaffold the writer bundle (control machine)

```bash
cargoship ghostship init s3://my-bucket/nas \
  --writer-id lab-nas-1 \
  --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd-1234 \
  --public-key ./fleet-keys/config-signing-public.pem \
  --region us-west-2 \
  --out ./lab-nas-1
```

You get `iam-policy.json`, a `config.yaml` skeleton, the baked public key, a
`compose.yaml` that already references the published image, and a README.

Add `--mint` if your credentials have `iam:Create*` and `iam:GetUser` and you want CargoShip to create the
IAM user, attach the policy, and write `aws-credentials` (mode 0600) into the bundle for
you. Otherwise attach `iam-policy.json` to a new IAM identity yourself and drop its key
into `./lab-nas-1/aws-credentials` in standard credentials-file format.

## 3. Fill in and sign the config (control machine)

Edit `./lab-nas-1/config.yaml` so `watch_paths` names the NAS paths to back up, **as the
container will see them**. Synology shares live under `/volume1/…`; QNAP shares live
under `/share/…` (for example `/share/Research`):

```yaml
format_floor: v0.58   # every config for v0.58.0 and later carries this line
id: lab-nas-1
writer_id: lab-nas-1
version: 1
s3_config:
  bucket: my-bucket
  kms_key_id: arn:aws:kms:us-west-2:123456789012:key/abcd-1234   # set by init --kms-key-arn
watch_paths:
  - path: /volume1/research-data          # QNAP: /share/research-data
    storage_class: STANDARD_IA
    exclude_patterns: ["#recycle", "@Recycle", "@eaDir", ".aws", ".ssh", ".DS_Store"]
  - path: /volume1/Documents
scan_interval: 1h
```

On a NAS the exclusions matter more than anywhere else. `#recycle` (Synology) and
`@Recycle` (QNAP) hold *already-deleted* files and are routinely the largest thing on
a volume — on one real deployment, 20 GB of a 26 GB home directory. `@eaDir` is
Synology thumbnail and index metadata, regenerated locally and nested throughout the
tree. And `.aws`/`.ssh` should never reach an archive at all.

A bare pattern matches any path segment, so it excludes the directory *and everything
under it*; see the [`watch_paths` reference](/enterprise/ghost-ship#watch-paths-reference)
for the exact rules.

Check it, then sign it:

```bash
cargoship ghostship validate-config ./lab-nas-1/config.yaml
cargoship ghostship sign-config ./lab-nas-1/config.yaml \
  --key ./fleet-keys/config-signing-private.pem --config-url s3://my-bucket/nas
```

`--config-url` is required, and binds the signature to this writer and this control
prefix. If the NAS already runs an agent older than v0.46.0, upgrade it before you
re-sign: an older agent can't verify a bound signature and keeps its last-good config.

Upload the config and its signature to the control prefix:

```bash
aws s3 cp ./lab-nas-1/config.yaml     s3://my-bucket/nas/fleet/lab-nas-1/config.yaml
aws s3 cp ./lab-nas-1/config.yaml.sig s3://my-bucket/nas/fleet/lab-nas-1/config.yaml.sig
```

## 4. Add the data mounts

The emitted `compose.yaml` has a commented placeholder. Mount every `watch_paths`
directory **read-only, at the same path** the config names:

```yaml
    volumes:
      - ./config-signing-public.pem:/etc/cargoship/config-signing-public.pem:ro
      - ./aws-credentials:/home/cargoship/.aws/credentials:ro
      - cargoship-state:/home/cargoship/.cargoship
      - /volume1/research-data:/volume1/research-data:ro   # add these
      - /volume1/Documents:/volume1/Documents:ro
      # QNAP: - /share/research-data:/share/research-data:ro
```

Read-only is deliberate: the agent only ever reads your data.

**Keep the `cargoship-state` volume.** It holds resume state *and* the manifest cache, so
on a write-only writer losing it costs a full re-upload of everything — not just a
re-scan. If you recreate the container, keep the volume.

## 5. Deploy (on the NAS)

Once per bucket, from the control machine, apply the bundle's lifecycle rule so
interrupted multipart uploads are cleaned up:

```bash
cargoship lifecycle --bucket my-bucket --import ./lab-nas-1/bucket-lifecycle.json
```

It merges into the bucket's existing rules. Don't apply the file with
`aws s3api put-bucket-lifecycle-configuration`, which **replaces** every rule on the
bucket.

Then copy the bundle to the NAS and start it:

```bash
ssh admin@nas.local "mkdir -p ~/cargoship"
scp -r ./lab-nas-1/* admin@nas.local:~/cargoship/

# Make the credentials readable by the container user — see the warning below.
ssh admin@nas.local "sudo chown 65532:65532 ~/cargoship/aws-credentials"

ssh admin@nas.local 'DOCKER=$(ls -d /share/*/.qpkg/container-station/bin/docker 2>/dev/null | head -n 1) &&
  cd ~/cargoship && "${DOCKER:?no Container Station docker under /share/*/.qpkg}" compose up -d'
```

The single quotes make the NAS's shell expand `$DOCKER`, not yours.

::: danger The chown is not optional
`aws-credentials` is written **0600 owned by whoever ran `ghostship init`**. The agent runs
as **uid 65532**, so without the `chown` it cannot read the file, starts with no
credentials, and crash-loops — reporting an **EC2 IMDS timeout** that mentions neither the
file nor permissions ([#692](https://github.com/scttfrdmn/cargoship/issues/692)):

```
failed to refresh cached credentials, no EC2 IMDS role found,
operation error ec2imds: GetMetadata, request canceled, context deadline exceeded
```

Keep the mode at 0600 — change the owner, not the permissions. Current releases fail fast
with a message naming the file, but older agents show only the IMDS error.
:::

::: warning Synology: it is `docker-compose`, not `docker compose`
On DSM, Compose is a **standalone binary**, not a `docker` subcommand
([#694](https://github.com/scttfrdmn/cargoship/issues/694)):

```bash
/usr/local/bin/docker-compose -p lab-nas-1 up -d     # Synology DSM
docker compose up -d                                  # QNAP Container Station
```

On both, `docker` is **not on `PATH`** for non-interactive SSH, so use the absolute path
(`/usr/local/bin/docker` on Synology; on QNAP, `"$DOCKER"` from
[Prerequisites](#prerequisites)).
:::

The agent pulls its config, **verifies the signature** against the baked public key, and
starts backing up on the interval. An unsigned, tampered, or wrong-key config is refused
and nothing is uploaded. `restart: unless-stopped` brings it back after a NAS reboot.

## 6. Watch it from the control machine

You do not need to SSH in to see whether the fleet is healthy — every cycle writes a
heartbeat to S3. The agent writes it at the bucket root, under `writers/lab-nas-1/`
([#958](https://github.com/scttfrdmn/cargoship/issues/958)), so point the read side
there:

```bash
cargoship fleet status  s3://my-bucket              # host, release, config version, age, health
cargoship fleet status  s3://my-bucket --json       # also delta_source
cargoship fleet monitor s3://my-bucket --once       # alert on stale, unhealthy or warned writers, or none
cargoship dashboard     s3://my-bucket              # TUI; press 6 for the Fleet tab
```

After the first backup finishes, the NAS has a row:

```
WRITER     HOST       INSTANCE  VERSION  CONFIG  AGE  HEALTHY  SOURCES  UNFINISHED  HELD  LAST ERROR
lab-nas-1  lab-nas-1  6f1c2a9e  0.54.0   v1      2m   yes      2        0           0     -
```

`VERSION` is the cargoship release in the container, so a NAS still on an old image
stands out. `UNFINISHED` counts the uploads the NAS's failed cycles left, which stay
billed until you delete them from the control machine, and `HELD` the failed cycles'
resume states the agent keeps (see
[What a failed cycle leaves](/enterprise/ghost-ship#what-a-failed-cycle-leaves)). `CONFIG` is the
config `version` it runs: after you publish a new one, a NAS that still shows the old
number refused it: it shows `HEALTHY NO`, with the reason as its `LAST ERROR`
(`config_error` in `fleet status --json`).

`fleet status`'s HOST column is the container's host name. The compose file `init`
writes sets it with `hostname:`, to the writer id, so it stays the same when the
container is recreated. Change it to the NAS's own name if you prefer. A compose file
without that line shows the container id instead (`7328eee1f289`), which can't tell
you which box went dark.

All are read-only and need no agent credentials. With a fleet key, the heartbeat is
stored SSE-KMS under it, so the reading identity needs `kms:Decrypt` on the key; an
unreadable heartbeat makes `fleet status` exit 1 and is listed after the others. On the
NAS itself, run
`docker compose logs -f` in `~/cargoship` (on Synology, `docker-compose -p lab-nas-1 logs
-f`) — the agent binds **no** port, so there is no health endpoint to curl.

## 7. Rehearse a restore before you trust it

A backup you have not restored is a hypothesis. Do this once, from the control machine,
with a break-glass identity (bucket read + `kms:Decrypt` — *not* the writer's key):

```bash
cargoship fleet status s3://my-bucket --json       # sources[].upload_id
cargoship restore s3://my-bucket/writers/lab-nas-1/uploads/<upload-id> ./restore-test --all
```

Use a new, empty directory: restore refuses to replace files that already exist.

::: warning Don't sort upload IDs to find the newest
An upload ID is `YYYYMMDD-` and 16 random hex digits (8 before v0.51.0): the UTC date the upload started,
then a random part. Uploads from different days sort by date, but within a day the
random part decides the order. So sorting IDs (`aws s3 ls … | sort | tail -1`) can
pick an older upload, and its restore then looks like it lost files. Instead:

- **The newest upload:** `cargoship fleet status s3://my-bucket --json`
  (`sources[].upload_id`), or `cargoship dataset versions
  s3://my-bucket/writers/lab-nas-1 --dataset-id <id>`, which lists a dataset's
  versions newest first, with each one's upload ID and creation time.
  `cargoship dataset list s3://my-bucket/writers/lab-nas-1` gives the dataset ID.
- **When one upload was made:** `created_at` in
  `cargoship list s3://my-bucket/writers/lab-nas-1/uploads/<upload-id> --json`, the
  manifest's start time.
:::

Compare a few files against the NAS. Recovery never needs the original box, its writer
id, or any local state.

## 8. Protect the history

The agent cannot delete, but a stolen *control* credential could. Enable S3 Versioning +
Object Lock on the bucket and verify it:

```bash
cargoship fleet lock-status s3://my-bucket
```

See the retention and immutability section of [Fleet mode](/enterprise/ghost-ship) for
the rest, including why pruning runs from the control machine and why losing the fleet
CMK loses the data.

## Troubleshooting

| Symptom | Cause & fix |
|---------|-------------|
| `docker: command not found` over SSH | Container Station's docker is not on `PATH`; use its full path, found as in [Prerequisites](#prerequisites). The glob can match one per volume, so take one (`head -n 1`) and use it consistently. |
| `fleet status` shows a container id as HOST | The compose file sets no `hostname:`, so the heartbeat records the container id. Add `hostname: "<name>"` under `ghostship:` and recreate the container. `ghostship init` writes one, from the writer id. |
| `exec format error` | An image built for the wrong arch. The published image is multi-arch — pull it rather than building locally, and don't pin an `-amd64`/`-arm64` suffixed tag by hand. |
| `exec: cargoship: not found` | You are running a locally built image that has no binary in it. Pull `ghcr.io/scttfrdmn/cargoship:<version>`. |
| S3 301 `PermanentRedirect` | A region mismatch on an agent older than v0.46.0, which corrects it automatically. Set `--region` in the compose file to the bucket's region (`init --region` writes it), or upgrade. |
| Credentials mounted but "no credentials" | Mounted at `/root/.aws`? The image runs as uid 65532 whose home is `/home/cargoship` — mount `/home/cargoship/.aws/credentials`. |
| `Permission denied` reading `aws-credentials`, or an EC2 IMDS error | The container user can't read the file: `sudo chown 65532:65532 ~/cargoship/aws-credentials` on the NAS, keeping the mode 0600. |
| Config refused: signature | The uploaded `config.yaml` no longer matches `config.yaml.sig`. Re-sign after **every** edit and upload both. |
| Config refused: "widens scope" | The config widens what the NAS reads (a new or broadened watch path, `recursive` or `follow_root_symlink` turned on, an include added, an exclude removed) or weakens its encryption (`kms_key_id` or `encrypt_manifest` dropped, for one), and the refusal lists each change. That needs `allow_scope_expansion: true` in the signed config — deliberately, so a config pull cannot silently broaden what the NAS reads or weaken how it encrypts. `ghostship validate-config --baseline` shows each one as `WIDENS-SCOPE` before you upload. |
| Every cycle re-uploads everything | Check `delta_source` in `cargoship fleet status --json`. `none` every cycle means the agent has nothing to diff against: it can't read its previous manifest in S3 (`encrypt_manifest: true`, or a writer policy made before v0.51.0), and the manifest cache is not persisting — most often the `cargoship-state` volume is missing from the compose file, so the cache is recreated empty on each restart. A `manifest cache` warning in the agent log names the reason. Also expected for one cycle a month, when the 30-day trust window expires. |
| `fleet status` reports a heartbeat it can't read, and exits 1 | The heartbeat is SSE-KMS under the fleet key. Give the control identity `kms:Decrypt` on the key. |
| `fleet status` shows nothing | No heartbeat yet (give it one interval), or you pointed it at the fleet base. A signed-config agent writes its heartbeat at the bucket root, so use `s3://my-bucket`, not `s3://my-bucket/nas` ([#958](https://github.com/scttfrdmn/cargoship/issues/958)). |
| Cycle fails: `cannot read the previous backup state` | The previous manifest exists but can't be read, and S3 didn't deny access (throttling, a KMS error, a corrupt object, a broken chain). Since v0.44.0 the agent fails the cycle instead of writing a new version on top of it. Fix the cause shown in `fleet status`, or run the `docker compose exec ghostship cargoship sync --force …` command the error names once, from the directory that holds `compose.yaml`, to start a new full version. Since v0.52.0 that command carries the watch path's `exclude_patterns`, as `--exclude`, and its encryption ([#1784](https://github.com/scttfrdmn/cargoship/issues/1784)). Before, the error named a bare `cargoship sync --force`, which backed up what the excludes leave out. Since v0.52.0, when the cause is a manifest under the writer's prefix that can't be read (`N manifest(s) under … exist but could not be read`), the error names no full version: every cycle lists the manifests there and is refused while one can't be read, so a full version doesn't get past it. Make the manifest readable: fix what refuses the read, or put back a readable copy, such as an earlier object version. One a newer cargoship wrote (`this archive needs a newer cargoship`) isn't damaged, so run that cargoship and don't remove it. A damaged one that can't be repaired can be removed by hand. That gives up its version and every later version that builds on it, which the error names; since v0.58.0 the next cycle then finds the version those build on gone and uploads a full version, with a heartbeat warning that names their broken chain ([#3167](https://github.com/scttfrdmn/cargoship/issues/3167)); before, it was refused on that chain until the full version the error named. `cargoship delete s3://…/uploads/<id>` removes the rest of an upload's objects, and refuses one that a later version builds on: delete the versions given up first, in the order the error names them (the furthest down the chain first, so none builds on one before it), or pass `--allow-dependents`, which makes the uploads its refusal names unrestorable. While another manifest under the prefix can't be read, whether it, or a version whose chain runs through it, builds on the one removed is unknown, so the refusal names those as what the removal may also give up, and delete refuses on the same grounds. Pass `--allow-unreadable` only once you know none of them builds on the upload. A newer cargoship reads its own manifests, so when one of them sits beside a damaged one, run it first: it names every version the removal gives up, or, beside a second damaged one, more of them, and those it may also give up. If delete names other uploads that use the upload's objects (a compacted version or a copy that names them, or an interrupted upload), leave those objects in place rather than pass `--allow-dependents` ([#1849](https://github.com/scttfrdmn/cargoship/issues/1849)). |
| Writer shows `HEALTHY NO`, every cycle failing with `refusing to run upload …, so nothing was stored: the lock that keeps a second run of it under this state directory (…) out (#3137) can't be taken: …` | The agent can't write its state directory, `$HOME/.cargoship/state`, so since v0.58.0 every cycle is refused before it stores anything; until then it warned and uploaded. The message names the directory as the agent resolved it, and the uid it runs as. Mount a directory that uid can write where the message says, or run the agent as the image's user, as the compose file `ghostship init` writes does. The compose file doesn't support running the agent as another user yet, as `user: "1027:100"`: that takes more changes than a mount. See [Running the agent as another user](/enterprise/ghost-ship#running-the-agent-as-another-user). |
| Writer shows `HEALTHY NO` with a refused config as its last error (`config_error`) | A bad config refresh keeps the **last-good** config running, and backups go on; the writer is unhealthy until it runs the config you published. Fix and re-upload; the next cycle adopts it. |
| Writer shows `HEALTHY NO (stale)` | The NAS hasn't checked in within `--threshold` (default `2h`, or twice its cycle when that is longer), whatever its last heartbeat says: the container stopped or is restarting, the NAS is asleep or offline, or it can't reach S3. On the NAS, run `docker compose ps` and `docker compose logs --tail 50` in `~/cargoship`. Give `fleet status --threshold` the `--threshold` you give `fleet monitor`, so the two agree on what is stale. |
| Writer shows `HEALTHY yes` with `warning: this cycle left out N files that vanished, were replaced or changed while they were read (…)` | Amber, not red: files on the share changed, were deleted or were renamed over while the cycle read them, as on a busy share. Since v0.53.0 the cycle leaves them out rather than storing them torn; it stored and recorded every other file, and the next cycle stores them as they are then. A file that changes on every cycle is never stored: back it up from a snapshot of the volume (QTS snapshots), or exclude it if you don't need it. Since v0.54.0 `fleet monitor` alerts on the warning. See [What is and isn't backed up](/intro/data-safety#files-that-change-during-the-upload). |
| Looking for a metrics or health endpoint | There isn't one. The agent is outbound-only; `fleet status` and `docker logs` are the status channels. |

## Security notes

- The agent runs as **non-root** (uid 65532) and mounts your data **read-only**.
- Its IAM identity is **write-only and delete-free** — no `s3:DeleteObject`, no access to
  other writers, and (with `--write-only`) `kms:Decrypt` only through S3, for SSE-KMS
  multipart uploads and for reading its own manifests. It can list its own prefix and read
  its own manifests by exact name; it can't read any chunk or direct-upload file. So a
  compromised NAS cannot delete your backups or read their data back, though it can read
  the manifests it wrote (with `encrypt_manifest: true`, not even those). It can
  overwrite objects in its own prefix, so enable Versioning and Object Lock (step 8).
- With `--kms-key-arn`, the bundle's `config.yaml` sets `s3_config.kms_key_id`, so data and
  manifests are stored SSE-KMS under the fleet key. Add `encrypt_manifest: true` to also
  envelope-encrypt the manifests. Without a key, objects get the bucket's default encryption.
- Credentials arrive as a **mounted file**, never environment variables, which would
  otherwise be visible in `docker inspect` and NAS UI panels.
- No inbound port is opened or needed.
- Decommission a writer with
  `cargoship ghostship scuttle lab-nas-1`. Adding `--purge-data s3://my-bucket/nas --yes`
  deletes its config. Its backups live at `writers/lab-nas-1/` in the bucket root, so the
  purge reports them and prints the command to delete them (see
  [Fleet mode](/enterprise/ghost-ship)).

## See also

- [Fleet mode (ghostship)](/enterprise/ghost-ship) — the fleet agent in full.
- [Fleet tutorial](/enterprise/fleet-tutorial) — the same flow without NAS specifics.
- [Deployment guide](/enterprise/deployment).
