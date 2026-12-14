# API stability & versioning

CargoShip follows [Semantic Versioning 2.0.0](https://semver.org/)
(`MAJOR.MINOR.PATCH`), whose compatibility rules differ before and after `v1.0`.
**CargoShip is currently `v0.x`, so the pre-1.0 policy below is the one in force
today.** This page explains what that means for the CLI and for projects that
import CargoShip as a Go library.

## Current policy (pre-1.0)

- **`0.MINOR.0`** (`v0.45 → v0.46`) — *may* contain **documented breaking
  changes** alongside new features. This is standard for the `0.x` series. Each
  one is listed under "Behaviour changes" or "Upgrade notes" in the changelog, and
  on [Upgrading and behaviour changes](/start/upgrading) with what to do.
- **`0.MINOR.PATCH`** (`v0.44.0 → v0.44.1`) — bug fixes, security patches,
  performance, and docs. A fix can still change behaviour where the old behaviour
  was the bug: v0.41.1 made `config --file x.toml` a usage error (exit 2), and
  stopped `config --show` rewriting the config file. Read the release notes before
  upgrading.

This applies to the Go packages as well as to the CLI: before 1.0, a minor release
can change any package, including those marked **Stable** below, without a
deprecation period. The changelog lists each change. Pin a version if you need
certainty across minor bumps.

## Policy after 1.0

Once CargoShip reaches `v1.0`, standard SemVer applies:

- **MAJOR** (`v1 → v2`) — breaking changes; migration guide provided.
- **MINOR** (`v1.1 → v1.2`) — backward-compatible additions only.
- **PATCH** (`v1.1.1 → v1.1.2`) — backward-compatible fixes.

## Stability levels for the Go library

Public APIs are classified into three levels. Before 1.0 a level says how much a
package is expected to change, not a promise that it won't: v0.51.0 made
`S3Config.Validate` refuse `UseTransferAcceleration: true` and made
`MultipartThreshold` take effect, changed the signature of
`cost.Manager.RecordOperationCost`, and removed two `pipeline.RebalanceConfig`
fields.

- **Stable** — `pkg/aws/s3` (the `Transporter`, `Archive`, `UploadResult` types)
  and `pkg/aws/config` (`S3Config`, `StorageClass` constants). Changed only to fix
  a defect, such as a setting that was accepted and never applied. New methods and
  fields may be added.
- **Beta** — cost-control config and `pkg/aws/cost`. Usable but still evolving;
  may change in a minor release.
- **Experimental** — `pkg/multiregion` (a library, not wired into the CLI, whose
  transfer path is simulated; see [maturity](/project/maturity)), `pkg/staging`,
  `pkg/s3optimization` (predictive prefetching), and `pkg/pipeline`, the upload
  pipeline the CLI drives. May change in any version without notice. A package not
  listed here is unclassified: treat it as Experimental.

## Deprecation policy

After 1.0, breaking a stable API is a multi-step process: mark it `// Deprecated`
with a replacement, keep both available for at least 2 minor versions (or 6
months) with a documented migration path, then remove it only in a major release.
Before 1.0, a change is listed in the changelog instead, and a deprecation period
is given where one is practical.

## Dependency pinning

For production (see [Using it in production today](/project/maturity#using-it-in-production-today)
for what that means while CargoShip is in `v0.x`), pin an exact version and test
before upgrading rather than tracking `latest`:

```
require github.com/scttfrdmn/cargoship vX.Y.Z   // the exact release you tested
```

Read the release notes before any upgrade, test minor upgrades in development
first, and plan for major upgrades using the migration guide.

## See also

- [Manifest schema (v2.3)](/reference/format/manifest) — the on-disk format version.
- [Upgrading and behaviour changes](/start/upgrading).
- [Reading archives (Go library)](/reference/format/library-api).
- [CHANGELOG](https://github.com/scttfrdmn/cargoship/blob/main/CHANGELOG.md).
