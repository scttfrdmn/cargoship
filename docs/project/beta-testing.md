---
title: Tester brief
description: What to try, what is known-rough, and how to report findings — written for someone evaluating CargoShip for the first time.
---

# Tester brief

This page is for someone evaluating CargoShip who did not write it. It states what is
worth exercising, what is **already known to be rough** so you don't spend time
rediscovering it, and what a useful report looks like. CargoShip is pre-1.0 and hasn't
yet been declared beta; see [maturity](/project/maturity) for what is stable.

If you are deploying fleet mode on a NAS, read this first and then the
[NAS guide](/enterprise/qnap). If you used an earlier release, read
[Upgrading and behaviour changes](/start/upgrading) first: since v0.42, releases
have changed what several commands refuse.

## What is solid enough to lean on

These are covered by integration tests and a per-release run against **real AWS S3**,
published as a [dated verification report](/project/verification-reports) attached to every
release. The run is recorded, not blocking, and covers a 20-file corpus on the direct and
chunked paths:

- **Upload → verify → restore round-trips are byte-identical**, across both the `direct`
  (small-file) and `chunked` (`tar.zst`) paths, over an adversarial corpus (empty files,
  large files, incompressible and highly-compressible content, deep nesting, unicode /
  spaces / dotfile names).
- **The archive format is open and portable** — `tar.zst` plus a gzip-compressed JSON
  manifest. With an unencrypted manifest and access to its objects and keys, it's
  readable with `gunzip`, `jq`, `zstd` and `tar` without CargoShip installed
  (direct-upload objects are the files themselves; split files need concatenating; see
  [recovering without CargoShip](/reference/format/#recovery-without-cargoship)). This is the property to check if you care about
  long-term recoverability.
- **Releases are signed** (cosign keyless) and ship an SPDX SBOM. See
  [verifying a release](https://github.com/scttfrdmn/cargoship/blob/main/SECURITY.md#verifying-a-release).

## What we most want tested

Roughly in order of how much we would learn:

1. **Restore, not just upload.** A backup you have not restored is a hypothesis. Restore a
   single file with `--file`, and a whole dataset with `--all` into an empty directory,
   then `verify --deep` (plain `verify` reads only the manifest). This is the path where
   real-world surprises have historically shown up.
2. **Fleet mode on real hardware** ([NAS guide](/enterprise/qnap)) — a real NAS, real
   directory layout, left running for several cycles. Specifically: does it stay healthy
   across a reboot, and does `cargoship fleet status` tell you the truth about it?
3. **Incremental sync over time.** Let a writer run for days with files being added,
   changed, moved and deleted, then restore and compare. Check `delta_source` in
   `cargoship fleet status --json` — see "known-rough" below.
4. **Your actual data shape.** Our corpus is adversarial but synthetic. Millions of tiny
   files, or a handful of multi-TB files, will stress things our tests do not.
5. **Cost estimates against your real bill.** `cargoship estimate` models spend before
   upload; we would like to know how close it lands.

## Known-rough — please don't spend time here

Reporting these again costs you time and tells us nothing new.

| Area | Status |
|---|---|
| **`sync --checksum` is rejected** | It was never implemented — change detection is size + mtime only — and silently did nothing while promising accuracy, so it now **fails with an error** ([#678](https://github.com/scttfrdmn/cargoship/issues/678)). Use `--force` for a full re-upload when you need certainty. Note a same-size, same-mtime edit is still not detected by `sync`. |
| **Signed-config agents write at the bucket root** | A `--config-url` agent stores data and heartbeats at `writers/<id>/` in the bucket root, not under the fleet base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)). Point `fleet status` at `s3://BUCKET`. |
| **File names that aren't valid UTF-8 are refused** | The run fails and names them ([#1003](https://github.com/scttfrdmn/cargoship/issues/1003)); storing them losslessly is future work. |
| **`dataset prune` refuses encrypted manifests** | It needs to read the chain to decide what is safe to delete. It errors clearly rather than deleting the wrong thing, but those datasets accumulate. |
| **Multi-region is library-only** | `pkg/multiregion` is **not** wired into `cargoship upload`. Use `--region` plus sharding. See [maturity](/project/maturity). |
| **Legacy Docker images** | `docker/Dockerfile.{ghost-ship,qnap,astrapi}` build a dormant daemon and are not the fleet agent. Use the published `ghcr.io/scttfrdmn/cargoship` image. |
| **Fleet config surface may change** | Fleet mode is **Beta**: the config schema and `fleet`/`ghostship` commands can change between minor releases. |

## Specifically for write-only fleet agents

Since v0.51.0 a strict write-only identity can read its own manifests by exact name
([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)), so it diffs against its
previous manifest in S3. With `encrypt_manifest: true` it can't open them, and with a
policy made before v0.51.0 it can't read them, so CargoShip keeps a **local manifest
cache** and diffs against that. Two things to watch:

- **`delta_source` should be `s3`** on steady-state cycles with a v0.51+ policy, and
  `cache` with `encrypt_manifest: true` or an older policy. Either is correct. A writer
  reporting `none` every cycle is re-uploading everything — usually because it can't read
  S3 and the `cargoship-state` volume is missing from the compose file, so the cache is
  recreated empty on each restart.
- **A listing a month is expected** of a writer on the cache. The cache is trusted for 30 days, because it
  cannot detect that objects it vouches for were deleted or lifecycled. At expiry the cycle
  lists what the entry names and refreshes it when all of it is still stored. It uploads a
  full version only when something is missing, and the heartbeat warning says what.

If you suspect the cache is wrong, stop the agent and delete `manifest-cache/` from the
`cargoship-state` volume; the next cycle is a full sync that rebuilds it. (`ghostship run`
has no `--force`.) We would very much like to hear if you ever need that.

## What a useful report contains

File issues at
[github.com/scttfrdmn/cargoship/issues](https://github.com/scttfrdmn/cargoship/issues).

Most valuable, in order:

1. **`cargoship --version`**.
2. **The exact command**, with secrets removed, and its exit code (`echo $?`).
3. **What you expected and what happened.** For a data-integrity concern, the *specific*
   path that differed matters more than a summary count.
4. **Platform**: OS, architecture, and for fleet mode the NAS model and container runtime.
5. **Scale**: file count and total size, at least to an order of magnitude.
6. **The output**: `--verbose` logs, or `--json` where the command has it (`restore --json`
   lists every failed file in `errors`). For fleet mode, `cargoship fleet status --json`.

For anything that looks like **data loss, a wrong restore, or a byte mismatch**, say so
plainly in the title — that class gets priority over everything else, and we would rather
chase a false alarm than miss a real one.

Please report security issues **privately** via
[GitHub Security Advisories](https://github.com/scttfrdmn/cargoship/security/advisories/new),
not as a public issue.

## What we will not pretend

There is no support SLA, no recovery-time objective, and this is pre-1.0 software whose
components marked Alpha, Beta or Experimental may change shape between minor releases. The thing we will hold most firmly is
the [archive-compatibility guarantee](/project/maturity#guarantees), from the
[format freeze](/project/maturity#format-freeze) on (planned for v0.59.0, before beta). Until then, a
release may refuse data written by an older one: v0.58.0, the alpha reset, set a
[format floor](/reference/format/#format-floor-since-v0-58-0) and refuses what earlier releases wrote.
