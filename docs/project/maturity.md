# Project maturity & compatibility

CargoShip is production-oriented software, but it is still in the `v0.x` series
and maintained by a small open-source team. This page states plainly what is
stable, what is still evolving, and what guarantees you can (and can't) rely on —
so you can judge it against your own risk tolerance. For the semantic-versioning
rules behind these levels, see [API stability & versioning](/project/versioning).

## What the levels mean

Stable, Alpha, Beta and Experimental describe components, not the project's
release stage: CargoShip itself is pre-1.0 and hasn't yet been declared beta.

**Stable** means the interface is intended for continued use, and is covered by
the real-S3 verification run on every release tag. That run is recorded, not
blocking: a failure is published with the release rather than
stopping it, as happened for v0.43.0 and v0.44.0. It does not imply a commercial
support SLA or a long production history.

That distinction is deliberate. Stable paths *have* had consequential defects
found in them:

- v0.16.1 and v0.17.0 fixed last-file truncation in compressed chunks and a path
  traversal on the default `download` path.
- v0.42.0 and v0.43.0 fixed the 21 findings of a data-loss audit of the whole
  codebase ([#900](https://github.com/scttfrdmn/cargoship/issues/900)), among them
  retries that stored empty chunks, resume binding files to the wrong chunks, and
  restores that destroyed existing files. Until v0.43.0, `lifecycle` also replaced
  other teams' lifecycle rules on a shared bucket.
- v0.44.0 to v0.46.0 fixed a second audit
  ([#968](https://github.com/scttfrdmn/cargoship/issues/968)): among others,
  `--storage-class` ignored on the default path (#1000), a hidden $1000/month
  budget (#988), and documented settings and flags that did nothing.

What the label promises is not that no bug will be found; it is that the path is
covered by the release run and that a fix ships. Every release's verification
evidence is published — see [verification reports](/project/verification-reports#published-reports), and the
[upgrading page](/start/upgrading) for what each fix changed.

<a id="format-freeze"></a>

**Alpha** means functional, documented and covered by the release run, but not
yet frozen. The archive and manifest format is Alpha until the format freeze
(planned for v0.59.0, before beta), when the manifest is redesigned once and
frozen. Until then a release may refuse data written by an older one; v0.58.0
will refuse data from v0.57.0 and older (see [Upgrading](/start/upgrading)).
From the freeze on, every release reads what it and earlier releases since the
freeze wrote; a release refuses data that needs a newer one.

**Beta** means functional and used, but the command surface, configuration, or
wire format may change between minor releases (documented per release).
**Experimental** means a capability exists in the library but is not wired into
the CLI, or has not been exercised enough to rely on.

For capabilities that are **not** in CargoShip — those removed (some because they
were non-functional or simulated) or deferred, and what a real version would
take — see the [roadmap](/project/roadmap). Nothing there is a shipping feature.

For the capabilities that *are* here, each is mapped to the evidence that proves
it (and CI enforces those citations resolve) on the
[capability verification](/project/verification) page.

## Component maturity

| Capability | Status | What that means |
|-----------|--------|-----------------|
| **Archive & manifest format** | **Alpha** until the [format freeze](#format-freeze) | Documented in the [format spec](/reference/format/). Manifest is `v2.3`. Until the freeze, a release may refuse data written by an older one: v0.58.0, the alpha reset, set a [format floor](/reference/format/#format-floor-since-v0-58-0) and reads only what v0.58.0 or a later release wrote. The signed binary of the release that wrote an older archive still restores it. |
| **Core upload / verify / restore** | **Stable** | The canonical `cargoship upload`, `verify`, `download`, and `restore` paths are covered by integration + regression tests. On-disk format: see the format row. |
| **Cost, budget & lifecycle** | **Stable** | Estimation, budgets/quotas, and lifecycle commands are established. |
| **Pricing: contract pricing, GDEW, net enforcement** | **Beta** | New in v0.49.0: discounts, price overrides and the GDEW egress waiver under `cost_control.pricing`, with budgets enforced on net. `cost benchmark-compare` has applied the contract to storage and PUT requests since v0.51.0 ([#1449](https://github.com/scttfrdmn/cargoship/issues/1449)). The keys may change between minor releases. See [How CargoShip prices](/guides/cost/pricing). |
| **Sharding & compression** | **Stable** | Multi-prefix sharding and content-aware zstd are core to the pipeline. |
| **Encryption (SSE / KMS-envelope manifest)** | **Stable** | See the [security model](/project/security). The envelope manifest's on-disk format: see the format row. |
| **DVC integration** | **Beta** | The Go `dvc` commands and Python plugin work; command surface and metadata may change between minor releases (changes are documented per release). |
| **Magika AI file detection** | **Beta / opt-in** | Requires `pip install magika`; degrades gracefully when absent. |
| **Multi-region** | **Experimental** | A library capability in `pkg/multiregion`, **not** wired into `cargoship upload` today — see the [multi-region note](/guides/features/multi-region). Use `--region` + sharding for in-region parallelism. |
| **Fleet mode (ghostship)** | **Beta** | Unattended write-only agents with per-writer isolation, signed config over S3, heartbeats, per-writer budget caps (with a shared budget store; see [budgets for a fleet](/enterprise/ghost-ship#budgets-for-a-fleet)) and an immutability audit — shipped across v0.32.0–v0.35.0 ([#604](https://github.com/scttfrdmn/cargoship/issues/604)). Functional and exercised against real S3 and real IAM, but the config schema and the `fleet`/`ghostship` command surface may still change between minor releases. A signed-config agent writes at the bucket root rather than under the fleet base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)), and KMS for fleet data arrived only in v0.46.0. See [fleet mode](/enterprise/ghost-ship) and the [NAS guide](/enterprise/qnap). |
| **Legacy agents and controller** | **Removed** | The central controller, `cargoship-launch` agent and `webui` were **removed in v0.20.0** ([#340](https://github.com/scttfrdmn/cargoship/issues/340)); nothing accepts remote commands. The current fleet mode is outbound-only and unrelated to that design — see [Fleet mode](/enterprise/). |
| **Public Go API** | **Mixed** | Stability is per-package — some packages are stable, others beta. See [API stability](/project/versioning#stability-levels-for-the-go-library). |

## Guarantees

- **Archive compatibility** — held from the [format freeze](#format-freeze) on;
  until then a release may refuse data written by an older one. This is the
  guarantee that matters most for archival software, and it's the one we will
  hold most firmly. v0.58.0, the alpha reset, set a
  [format floor](/reference/format/#format-floor-since-v0-58-0): it refuses the archives, local
  state and config files that earlier releases wrote, which the release that
  wrote them still restores.
- **Versioning** — while pre-1.0, a minor release (`0.Y.0`) may change behaviour;
  each change is listed under "Behaviour changes" in the changelog and on the
  [upgrading page](/start/upgrading). A patch release (`0.Y.Z`) carries fixes, but
  a fix can itself change behaviour: v0.41.1 made `config --file x.toml` a usage
  error (exit 2). See [versioning](/project/versioning).
- **Security** — the current minor release receives security fixes; see the
  [Security Policy](https://github.com/scttfrdmn/cargoship/blob/main/SECURITY.md).

## What is *not* promised

- **No support SLA.** Issues and vulnerability reports are handled best-effort by
  a small team — there is no contractual response or resolution time.
- **No recovery-time objective** for fleet agents. A writer that stops is reported as
  stale by `cargoship fleet monitor`, but nothing restarts it for you.
- **`dataset prune` cannot prune encrypted-manifest datasets.** It needs to read the
  manifest chain to decide what is safe to delete, which it cannot do for
  `--encrypt-manifest` datasets, so those grow until pruned by hand or by an S3
  lifecycle rule.
- **Pre-1.0 API churn.** Alpha, beta and experimental components may change shape between
  minor releases; pin a version if you need stability.

## Using it in production today

Reasonable if you: pin a specific release, read the [upgrading page](/start/upgrading)
before moving to a new one, rely on the **stable** components, keep
`verify --deep` and a test restore in your workflow (prove the round trip), and
treat beta/experimental features as opt-in. The archive format's portability —
plain `tar.zst` objects plus a documented JSON manifest — means that, with an
unencrypted manifest and access to its objects and keys, your data isn't hostage
to the tool even if you stop using it
([recovering without CargoShip](/reference/format/#recovery-without-cargoship)).

Judge the claim on the evidence rather than the label:
[per-release verification reports](/project/verification-reports#published-reports)
record what round-tripped byte-identical on real S3 for each published version,
and the [integrity model](/project/integrity) explains how to reproduce it
yourself.
