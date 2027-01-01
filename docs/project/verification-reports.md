# Verification reports

The [Integrity model](/project/integrity) describes *how* CargoShip makes its
byte-identity claim checkable. This page is the other half: the **dated,
per-release evidence** that the claim actually held for each published version.

Trust in a storage tool is not a one-time proof — it is the same routine,
adversarial verification run again and again, in the open. Every CargoShip
release tag runs a verification lane against **real AWS S3**, and the result is
published as a dated report attached to the release.

The lane runs between the draft and its publication, and gates it
([#3119](https://github.com/scttfrdmn/cargoship/issues/3119)). The tag builds a
draft release. The lane runs against that draft's own artifacts: the
linux/amd64 binary downloaded from the draft, checked against its signed
`checksums.txt`, not a fresh build. Its report is attached to the draft, passed or
failed, and the draft is published only when the lane passes. A failure leaves
the release a draft, with its failed report attached, and the next patch is the
release. Up to v0.57.0 the lane ran alongside publishing instead, so a failure
was recorded but didn't block: v0.43.0, v0.44.0, v0.47.0 and v0.51.0 were
published with their failed reports.

## What each report contains

For a given version, the report records:

- **Files and bytes round-tripped byte-identical** — a hostile corpus (empty
  files, large files, incompressible and highly-compressible content, deep
  nesting, unicode / spaces / dotfile names) uploaded through the real pipeline
  and restored through the real restore path, then compared by SHA-256.
- **Storage paths exercised** — both `direct` (small files) and `chunked`
  (`tar.zst` objects) must pass; the report names which ran. The corpus is 20
  files, 61 MB. It does **not** cover fleet signed-config mode, resume, KMS or
  `--encrypt-manifest`, sync deltas, or Glacier retrieval; those are covered by
  unit and emulator tests (and, for fleet mode, a manual real-AWS run).
- **The release's own binary** — the draft's linux/amd64 binary, named by its
  archive and SHA-256, run through `upload`, `verify` and `restore --all` on real
  S3 over a hostile corpus, both storage paths, every file compared by SHA-256
  (`tests/artifact`, from v0.58.0). A run that tested another binary fails.
- **Integration suites** — the credential-gated `//go:build integration` suites
  that ran against real S3, with pass/fail counts.
- **The date, version, and commit** the evidence was produced from.

The report is generated from the **run on the release tag** — not a separate,
later run — so the published numbers can't drift from what that run found.

## Published reports

Every report below is linked directly — you should not have to dig through
release assets to find the evidence.

| Version | Date | Files | Bytes | Paths | Suites | Result | Report |
|---------|------|-------|-------|-------|--------|--------|--------|
| v0.57.0 | 2026-12-31 | 20 | 61.01 MB | direct, chunked | 63 / 0 | ✅ Passed | [`v0.57.0-2026-12-31.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.57.0/v0.57.0-2026-12-31.md) |
| v0.56.0 | 2026-12-29 | 20 | 61.01 MB | direct, chunked | 63 / 0 | ✅ Passed | [`v0.56.0-2026-12-29.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.56.0/v0.56.0-2026-12-29.md) |
| v0.55.0 | 2026-12-24 | 20 | 61.01 MB | direct, chunked | 61 / 0 | ✅ Passed | [`v0.55.0-2026-12-24.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.55.0/v0.55.0-2026-12-24.md) |
| v0.54.0 | 2026-12-20 | 20 | 61.01 MB | direct, chunked | 58 / 0 | ✅ Passed | [`v0.54.0-2026-12-20.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.54.0/v0.54.0-2026-12-20.md) |
| v0.53.0 | 2026-12-14 | 20 | 61.01 MB | direct, chunked | 56 / 0 | ✅ Passed | [`v0.53.0-2026-12-14.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.53.0/v0.53.0-2026-12-14.md) |
| v0.52.2 | 2026-12-13 | 20 | 61.01 MB | direct, chunked | 56 / 0 | ✅ Passed | [`v0.52.2-2026-12-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.52.2/v0.52.2-2026-12-13.md) |
| v0.52.1 | 2026-12-13 | 20 | 61.01 MB | direct, chunked | 55 / 1 | ❌ Failed ([#2182](https://github.com/scttfrdmn/cargoship/issues/2182)) | [`v0.52.1-2026-12-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.52.1/v0.52.1-2026-12-13.md) |
| v0.52.0 | 2026-12-12 | 20 | 61.01 MB | direct, chunked | 55 / 1 | ❌ Failed ([#2178](https://github.com/scttfrdmn/cargoship/issues/2178)) | [`v0.52.0-2026-12-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.52.0/v0.52.0-2026-12-12.md) |
| v0.51.1 | 2026-12-05 | 20 | 61.01 MB | direct, chunked | 54 / 0 | ✅ Passed | [`v0.51.1-2026-12-05.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/v0.51.1-2026-12-05.md) |
| v0.51.0 | 2026-12-05 | 20 | 61.01 MB | direct, chunked | 53 / 1 | ❌ Failed ([#1593](https://github.com/scttfrdmn/cargoship/issues/1593)) | [`v0.51.0-2026-12-05.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.51.0/v0.51.0-2026-12-05.md) |
| v0.50.0 | 2026-12-03 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.50.0-2026-12-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.50.0/v0.50.0-2026-12-03.md) |
| v0.49.0 | 2026-12-03 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.49.0-2026-12-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.49.0/v0.49.0-2026-12-03.md) |
| v0.48.0 | 2026-12-03 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.48.0-2026-12-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.48.0/v0.48.0-2026-12-03.md) |
| v0.47.1 | 2026-12-01 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.47.1-2026-12-01.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.47.1/v0.47.1-2026-12-01.md) |
| v0.47.0 | 2026-12-01 | 20 | 61.01 MB | direct, chunked | 52 / 1 | ❌ Failed ([#1371](https://github.com/scttfrdmn/cargoship/issues/1371)) | [`v0.47.0-2026-12-01.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.47.0/v0.47.0-2026-12-01.md) |
| v0.46.0 | 2026-12-01 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.46.0-2026-12-01.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.46.0/v0.46.0-2026-12-01.md) |
| v0.45.0 | 2026-11-30 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.45.0-2026-11-30.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.45.0/v0.45.0-2026-11-30.md) |
| v0.44.1 | 2026-11-30 | 20 | 61.01 MB | direct, chunked | 53 / 0 | ✅ Passed | [`v0.44.1-2026-11-30.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.44.1/v0.44.1-2026-11-30.md) |
| v0.44.0 | 2026-11-30 | 20 | 61.01 MB | direct, chunked | 52 / 1 | ❌ Failed ([#1136](https://github.com/scttfrdmn/cargoship/issues/1136)) | [`v0.44.0-2026-11-30.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.44.0/v0.44.0-2026-11-30.md) |
| v0.43.1 | 2026-11-26 | 20 | 61.01 MB | direct, chunked | 52 / 0 | ✅ Passed | [`v0.43.1-2026-11-26.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.43.1/v0.43.1-2026-11-26.md) |
| v0.43.0 | 2026-11-26 | 20 | 61.01 MB | direct, chunked | 50 / 2 | ❌ Failed ([#965](https://github.com/scttfrdmn/cargoship/issues/965)) | [`v0.43.0-2026-11-26.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.43.0/v0.43.0-2026-11-26.md) |
| v0.42.0 | 2026-11-24 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.42.0-2026-11-24.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.42.0/v0.42.0-2026-11-24.md) |
| v0.41.1 | 2026-11-20 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.41.1-2026-11-20.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.41.1/v0.41.1-2026-11-20.md) |
| v0.41.0 | 2026-11-16 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.41.0-2026-11-16.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.41.0/v0.41.0-2026-11-16.md) |
| v0.40.0 | 2026-11-16 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.40.0-2026-11-16.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.40.0/v0.40.0-2026-11-16.md) |
| v0.39.0 | 2026-10-27 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.39.0-2026-10-27.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.39.0/v0.39.0-2026-10-27.md) |
| v0.38.2 | 2026-10-05 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.38.2-2026-10-05.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.38.2/v0.38.2-2026-10-05.md) |
| v0.38.1 | 2026-10-05 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.38.1-2026-10-05.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.38.1/v0.38.1-2026-10-05.md) |
| v0.38.0 | 2026-10-04 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.38.0-2026-10-04.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.38.0/v0.38.0-2026-10-04.md) |
| v0.37.1 | 2026-10-04 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.37.1-2026-10-04.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.37.1/v0.37.1-2026-10-04.md) |
| v0.37.0 | 2026-10-04 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.37.0-2026-10-04.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.37.0/v0.37.0-2026-10-04.md) |
| v0.36.1 | 2026-10-03 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.36.1-2026-10-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.36.1/v0.36.1-2026-10-03.md) |
| v0.36.0 | 2026-10-03 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.36.0-2026-10-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.36.0/v0.36.0-2026-10-03.md) |
| v0.35.1 | 2026-10-02 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.35.1-2026-10-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.35.1/v0.35.1-2026-10-02.md) |
| v0.35.0 | 2026-10-02 | 20 | 61.01 MB | direct, chunked | 51 / 0 | ✅ Passed | [`v0.35.0-2026-10-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.35.0/v0.35.0-2026-10-02.md) |
| v0.34.1 | 2026-10-01 | 20 | 61.01 MB | direct, chunked | 50 / 0 | ✅ Passed | [`v0.34.1-2026-10-01.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.34.1/v0.34.1-2026-10-01.md) |
| v0.34.0 | 2026-10-01 | 20 | 61.01 MB | direct, chunked | 50 / 0 | ✅ Passed | [`v0.34.0-2026-10-01.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.34.0/v0.34.0-2026-10-01.md) |
| v0.33.0 | 2026-09-20 | 20 | 61.01 MB | direct, chunked | 50 / 0 | ✅ Passed | [`v0.33.0-2026-09-20.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.33.0/v0.33.0-2026-09-20.md) |
| v0.32.0 | 2026-09-17 | 20 | 61.01 MB | direct, chunked | 50 / 0 | ✅ Passed | [`v0.32.0-2026-09-17.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.32.0/v0.32.0-2026-09-17.md) |
| v0.31.3 | 2026-09-15 | 20 | 61.01 MB | direct, chunked | 49 / 0 | ✅ Passed | [`v0.31.3-2026-09-15.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.31.3/v0.31.3-2026-09-15.md) |
| v0.31.2 | 2026-09-15 | 20 | 61.01 MB | direct, chunked | 49 / 0 | ✅ Passed | [`v0.31.2-2026-09-15.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.31.2/v0.31.2-2026-09-15.md) |
| v0.31.1 | 2026-09-15 | 20 | 61.01 MB | direct, chunked | 49 / 0 | ✅ Passed | [`v0.31.1-2026-09-15.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.31.1/v0.31.1-2026-09-15.md) |
| v0.31.0 | 2026-09-15 | 20 | 61.01 MB | direct, chunked | 49 / 0 | ✅ Passed | [`v0.31.0-2026-09-15.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.31.0/v0.31.0-2026-09-15.md) |
| v0.30.0 | 2026-09-14 | 20 | 61.01 MB | direct, chunked | 49 / 0 | ✅ Passed | [`v0.30.0-2026-09-14.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.30.0/v0.30.0-2026-09-14.md) |
| v0.29.1 | 2026-09-14 | 20 | 61.01 MB | direct, chunked | 48 / 0 | ✅ Passed | [`v0.29.1-2026-09-14.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.29.1/v0.29.1-2026-09-14.md) |
| v0.29.0 | 2026-09-13 | 20 | 61.01 MB | direct, chunked | 48 / 0 | ✅ Passed | [`v0.29.0-2026-09-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.29.0/v0.29.0-2026-09-13.md) |
| v0.28.1 | 2026-09-13 | 20 | 61.01 MB | direct, chunked | 48 / 0 | ✅ Passed | [`v0.28.1-2026-09-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.28.1/v0.28.1-2026-09-13.md) |
| v0.28.0 | 2026-09-13 | 20 | 61.01 MB | direct, chunked | 48 / 0 | ✅ Passed | [`v0.28.0-2026-09-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.28.0/v0.28.0-2026-09-13.md) |
| v0.27.0 | 2026-09-13 | 20 | 61.01 MB | direct, chunked | 47 / 0 | ✅ Passed | [`v0.27.0-2026-09-13.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.27.0/v0.27.0-2026-09-13.md) |
| v0.26.0 | 2026-09-12 | 20 | 61.01 MB | direct, chunked | 47 / 0 | ✅ Passed | [`v0.26.0-2026-09-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.26.0/v0.26.0-2026-09-12.md) |
| v0.25.0 | 2026-09-12 | 20 | 61.01 MB | direct, chunked | 47 / 0 | ✅ Passed | [`v0.25.0-2026-09-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.25.0/v0.25.0-2026-09-12.md) |
| v0.24.5 | 2026-09-12 | 20 | 61.01 MB | direct, chunked | 47 / 0 | ✅ Passed | [`v0.24.5-2026-09-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.24.5/v0.24.5-2026-09-12.md) |
| v0.24.4 | 2026-09-12 | 20 | 61.01 MB | direct, chunked | 46 / 0 | ✅ Passed | [`v0.24.4-2026-09-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.24.4/v0.24.4-2026-09-12.md) |
| v0.24.3 | 2026-09-12 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.24.3-2026-09-12.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.24.3/v0.24.3-2026-09-12.md) |
| v0.24.2 | 2026-09-10 | 20 | 61.01 MB | direct, chunked | 42 / 0 | ✅ Passed | [`v0.24.2-2026-09-10.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.24.2/v0.24.2-2026-09-10.md) |
| v0.24.1 | 2026-09-10 | — | — | direct, chunked | — | ⚠️ Lane failed on CI infra ([#459](https://github.com/scttfrdmn/cargoship/issues/459)) | No report attached: the tagged real-AWS lane failed on the CloudWatch metrics tests (not the data path). Fixed in v0.24.2; data path verified via the emulator lane + a real-S3 dog-food. |
| v0.24.0 | 2026-09-10 | — | — | direct, chunked | — | ⚠️ Lane failed on CI infra ([#459](https://github.com/scttfrdmn/cargoship/issues/459)) | No report attached: same CloudWatch CI issue as v0.24.1; resolved in v0.24.2. Data path verified separately. |
| v0.23.0 | 2026-08-04 | 20 | 61.01 MB | direct, chunked | 43 / 0 | ✅ Passed | [`v0.23.0-2026-08-04.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.23.0/v0.23.0-2026-08-04.md) |
| v0.22.0 | 2026-08-04 | 20 | 61.01 MB | direct, chunked | 43 / 0 | ✅ Passed | [`v0.22.0-2026-08-04.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.22.0/v0.22.0-2026-08-04.md) |
| v0.21.0 | 2026-08-03 | 20 | 61.01 MB | direct, chunked | 43 / 0 | ✅ Passed | [`v0.21.0-2026-08-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.21.0/v0.21.0-2026-08-03.md) |
| v0.20.0 | 2026-08-03 | 20 | 61.01 MB | direct, chunked | 43 / 0 | ✅ Passed | [`v0.20.0-2026-08-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.20.0/v0.20.0-2026-08-03.md) |
| v0.19.0 | 2026-08-03 | 20 | 61.01 MB | direct, chunked | 46 / 0 | ✅ Passed | [`v0.19.0-2026-08-03.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.19.0/v0.19.0-2026-08-03.md) |
| v0.18.0 | 2026-08-02 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.18.0-2026-08-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.18.0/v0.18.0-2026-08-02.md) |
| v0.17.1 | 2026-08-02 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.17.1-2026-08-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.17.1/v0.17.1-2026-08-02.md) |
| v0.17.0 | 2026-08-02 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.17.0-2026-08-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.17.0/v0.17.0-2026-08-02.md) |
| v0.16.1 | 2026-08-02 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.16.1-2026-08-02.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.16.1/v0.16.1-2026-08-02.md) |
| v0.16.0 | 2026-07-31 | 20 | 61.01 MB | direct, chunked | 45 / 0 | ✅ Passed | [`v0.16.0-2026-07-31.md`](https://github.com/scttfrdmn/cargoship/releases/download/v0.16.0/v0.16.0-2026-07-31.md) |

*Files* = round-tripped byte-identical; *Suites* = integration suites
passed / failed against real S3. Reports begin at v0.16.0, the release that
introduced the lane; earlier versions have no published report.

A row reading **⏳ Run in progress** means the tag was just pushed and the
real-AWS lane has not finished. The row is added with the release commit rather
than after the fact, so every release has a row — but the numbers are
deliberately left blank until the run produces them, because they come from that
run and cannot be known in advance. If a row stays pending, the run has not
passed and the release should be treated as unverified.

The rest of this site is built from the newest release tag, but this page is
built from `main`, where each row's numbers are recorded once the run ends. A
row is filled in here without waiting for the next release
([#717](https://github.com/scttfrdmn/cargoship/issues/717)).

A row reading **❌ Failed** is kept, not removed: the run on that release's tag
failed, and its report is attached as evidence. From v0.58.0 on, a release that
fails is not published: its report is attached to the draft, which only
maintainers can see, so its row links the Release run, whose
`verification-report` artifact holds the same report. The linked issue says why and what
followed. v0.43.0 failed because four tests that need the local emulator also ran
against real AWS (#965). Its corpus still round-tripped byte-identical, and v0.43.1
ships the test fix with a passing report. v0.44.0 failed the same way: four new
chunk-tag tests read object tags, which the CI role is not granted (#1136). Its
corpus also round-tripped byte-identical, and v0.44.1 ships the test fix. v0.47.0 failed on a test that
assumed path-style S3 URLs, which only the emulator uses (#1371). Its corpus also
round-tripped byte-identical, and v0.47.1 ships the test fix.

The corpus is fixed, so the file and byte counts are expected to be identical
across releases — what each row attests is that *that build* preserved them. A
change in those numbers means the corpus changed, not that more was proven.

The *suite* count can move: it counts Go packages run under the `integration`
tag, so adding or deleting a package moves it. It rose at v0.19.0 (45 → 46) when
`internal/audit`, the structural tar-loop guard from #321, was added — more
surface covered, not more of the byte-identity claim proven. It fell at v0.20.0
(46 → 43) when `pkg/controller`, `cmd/controller` and `cmd/cargoship-launch` were
deleted with the distributed subsystem ([#340](https://github.com/scttfrdmn/cargoship/issues/340))
— less code to cover, not less coverage. It held at 43 across v0.21.0 even though
[#347](https://github.com/scttfrdmn/cargoship/issues/347) deleted 57 functions,
which is the expected behaviour: the count tracks *packages*, and `pkg/launch`
survived. It rose at v0.35.0 (50 → 51) when `pkg/manifestcache` was added for
write-only incremental sync ([#604](https://github.com/scttfrdmn/cargoship/issues/604))
— again a new package, not newly proven byte-identity. It rose at v0.43.0 (51 → 52)
when `pkg/migration` gained its first tests, and at v0.44.0 (52 → 53) when
`internal/testenv` was added to keep tests out of the real home directory
([#1048](https://github.com/scttfrdmn/cargoship/issues/1048)). A drop that does *not*
correspond to a deletion would mean a suite stopped running, which is a regression.

- Reports are also **attached to each
  [GitHub Release](https://github.com/scttfrdmn/cargoship/releases)** as
  `vX.Y.Z-YYYY-MM-DD.md`.
- The weekly canary produces one too (as a workflow artifact) to catch
  environmental drift between releases, even with no code change.

## What a report does and does not establish

- **Does** show that, for that exact build, upload → restore preserved bytes
  across both storage paths, verified against real S3, over an adversarial
  corpus, with an independently readable and schema-valid manifest.
- **Does not** show a proof for all possible inputs, protect against
  source-side corruption that predates the upload, or make cost/performance
  guarantees. Those are honestly bounded, not proven — see the
  [Integrity model](/project/integrity) for the full set of non-goals.

## Reproduce it yourself

You never have to trust the published report. With AWS credentials and a test
bucket, run the same invariant the release lane runs:

```bash
CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1 \
CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS=true \
CARGOSHIP_TEST_BUCKET=<your-bucket> AWS_REGION=us-east-1 \
  go test -tags integration -run TestRoundTripProperty -v ./pkg/pipeline/
```

## See also

- [Integrity model](/project/integrity) — the mechanisms behind the claim
- [`verify` command reference](/reference/commands/inspect)
- [Archive & Manifest Format Spec](/reference/format/)
