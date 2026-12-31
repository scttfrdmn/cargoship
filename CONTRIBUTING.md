# Contributing to CargoShip

<div align="center">
  <img src="assets/images/logo.png" alt="CargoShip Logo" width="150" height="150">
</div>

Thank you for your interest in contributing to CargoShip! This project builds upon the foundation of Duke University's excellent [SuitcaseCTL](https://gitlab.oit.duke.edu/devil-ops/suitcasectl) with enterprise enhancements for AWS and modern cloud infrastructure.

## 🚀 Getting Started

### Prerequisites

- **Go 1.27+** - CargoShip is written in Go (see `go.mod`)
- **AWS CLI** (optional) - Only for opt-in real-AWS testing
- **Pre-commit hooks** - Automatic code quality/security checks

> Integration tests run against an **in-process Substrate emulator** — no Docker
> or LocalStack required (this replaced the old Docker/LocalStack setup in
> v0.13.1).

### Development Setup

1. **Fork and Clone**
   ```bash
   git clone https://github.com/your-username/cargoship.git
   cd cargoship
   ```

2. **Install Dependencies**
   ```bash
   go mod download
   ```

3. **Set Up Pre-commit Hooks**
   ```bash
   ./scripts/setup-hooks.sh
   ```

4. **Run Tests**
   ```bash
   make test
   go test -race ./...
   ```
   Integration tests use an in-process emulator, so no external services are
   needed:
   ```bash
   go test -tags integration ./...
   ```

## 📋 Development Process

### Code Standards

CargoShip enforces these standards via the pre-commit hook and CI:

- **Zero linting violations** - `golangci-lint` must pass
- **Security scanning** - `govulncheck` (zero known vulnerabilities), gitleaks, Trivy, Semgrep
- **Test coverage** - New code requires tests
- **Go module consistency** - All modules must be verified

### Commit Guidelines

We use conventional commits for clear change tracking:

```
feat: add BBR congestion control algorithm
fix: resolve S3 multipart upload memory leak
docs: update AWS integration guide
test: add coverage for cost optimization
```

### Pre-commit Checks

Our pre-commit hook automatically runs:
- **Dependency verification** - Ensures all tools are available
- **Go module consistency** - Validates module integrity
- **Security scanning** - Checks for vulnerabilities
- **Linting** - `golangci-lint`, on the default build and on the integration and e2e builds (`--build-tags integration,e2e`), then `staticcheck` on its own (it ignores `//nolint` comments); zero violations required
- **Complexity ratchet** - new code must meet the complexity thresholds, and no grandfathered function may grow (see below)
- **Test execution** - Full test suite with coverage

### Complexity ratchet

`.golangci.yml` sets complexity thresholds for non-test code:

| Linter | Threshold |
|---|---|
| `gocognit` | cognitive complexity 30 |
| `nestif` | nested-`if` complexity 5 |
| `funlen` | 100 lines or 60 statements |

The functions that were already over them when they were added (#3114) are
**grandfathered**. They are listed in `.complexity-baseline`, one declaration a
line (`cmd/cargoship/cmd/upload.go:NewUploadCmd 810 180 1447 67`: file and
name, then cognitive complexity, nestif total, lines and statements, with
`-` for a number within its threshold). They may
shrink but not grow. All other code must meet the thresholds.
`scripts/ci/complexity-ratchet.sh` enforces this in the pre-commit hook and in
CI's Lint job:

1. **New and changed code.** golangci-lint runs the three linters and keeps the
   findings on the lines your change touches. Locally, that is against the merge
   base with `main` or `origin/main`, whichever is newer. In CI, it is against a
   PR's base branch, or a push's previous tip. Any finding over a threshold in
   a function that isn't in the baseline fails. In a grandfathered function,
   the second check
   judges a nestif finding, and a gocognit or funlen finding at the `func` line
   when the function is within its baseline numbers (a changed signature, or a
   rename once the baseline is edited).
2. **No growth.** gocognit and funlen report a function at its `func` line, and
   nestif reports an `if` chain at its first `if`. An edit inside an existing
   function, or an `if` nested inside an existing one, doesn't touch those
   lines. So the ratchet also measures the whole tree. It fails if a baselined
   function's cognitive complexity, nestif total, line count or statement count
   rose, or if a function that isn't in the baseline is over a threshold. The
   **nestif total** is the sum of nestif's numbers for all the function's `if`
   chains, not only those at the threshold. So a chain that grows, or a new
   one, raises it wherever it is, even when another chain is flattened under
   the threshold to make room. An edit, a move or a reindent that grows
   nothing leaves it alone. The threshold of 5 applies to one chain: a
   function is over it when its deepest chain is, and once every chain is
   under 5 its nestif number is within the threshold, as any function's is.
3. **No `//nolint`** that silences these three linters, in any form
   golangci-lint honours: a bare `//nolint`, `//nolint:all`, `//nolint: funlen`,
   `//nolint:errcheck, GOCOGNIT`. It would hide a function from both checks.

Both checks measure the root module for linux/amd64, darwin/arm64,
windows/amd64 and freebsd/amd64, and for linux/amd64 with the custom build tags
(`integration`, `e2e`, and any other tag a non-test file's `//go:build` line
names). They measure each nested module (`benchmarks/cargohold`,
`examples/library-usage/*`) for linux/amd64. So a function in a `_windows.go`
file or an `e2e`-tagged file is held to the thresholds too. Every run has the
same environment (`CGO_ENABLED=0`, `GOTOOLCHAIN=local`, and no `GOFLAGS`,
`GOEXPERIMENT` or `GOWORK`), so your machine measures what CI does.

`go list` says which files each of those builds compiles. Every non-test Go
file must be in one of them, and must not carry a generated-code header
(`// Code generated ... DO NOT EDIT.`), which golangci-lint skips. Otherwise the
ratchet stops with exit 2 and names the file. It also stops on a package error
from `go list`. A file that legitimately can't be measured goes in
`.complexity-unmeasured`, with the reason. Today that is three small fallbacks
that build only for platforms CargoShip doesn't ship. Keep that list short: a
function in a listed file can grow unchecked.

The ratchet runs golangci-lint with a config of its own, which takes only the
four thresholds from `.golangci.yml`. An `exclusions` entry in `.golangci.yml`
can't hide a function from it.

When you shrink a grandfathered function, lower the baseline: run
`scripts/ci/complexity-ratchet.sh --update` and commit `.complexity-baseline`.
`--update` only lowers numbers and drops the functions that are now within every
threshold. It never raises a number or adds a function.

**A rename or a move needs a baseline edit.** The baseline keys a function by
its file and name, so renaming a grandfathered function, moving it to another
file, or renaming its file makes it a new function that isn't in the baseline.
Edit its key by hand in the same change, keeping its numbers, so review sees
it. A file's second `init` is `init#2`.

`.golangci.yml` sets the three linters' thresholds but doesn't enable them. A
bare `golangci-lint run` runs errcheck, govet, ineffassign, staticcheck and
unused over the whole tree, and `golangci-lint run --build-tags
integration,e2e` over the files behind those tags, which the bare run doesn't
build. `make lint`, the hook and CI run both, and both must report nothing. Run the ratchet itself with
`bash scripts/ci/complexity-ratchet.sh`. It needs golangci-lint v2: CI pins
v2.16.0, and `make install-tools` installs it.

The ratchet's job is to catch complexity growth that happens in the normal
course of work, reliably. It is not a security boundary. Each of these gets
past it, but needs a deliberate act that review can see:

- editing `.complexity-baseline` to raise a number or add a function, or
  carrying a function's numbers onto a new key that isn't a rename;
- listing a file in `.complexity-unmeasured`, or giving a hand-written file a
  generated-code header (which then needs a list entry);
- raising a threshold in `.golangci.yml`;
- editing the script, the program in `scripts/ci/complexityratchet`, or the
  CI step, or committing with `--no-verify` (CI still runs the check);
- moving code into a package-level function literal (`var f = func() {...}`),
  which none of the three linters measures;
- putting code in a `_test.go` file, which the thresholds exempt, or under
  `testdata/`, which nothing builds;
- deleting a grandfathered function and writing a new one under the same file
  and name, within the old numbers.

The thresholds tighten as the alpha reset (#3111) and the redesigns (#3109,
#3112) split the big functions. The goal is no function over cognitive
complexity 30.

## 🧪 Testing

### Test Categories

1. **Unit Tests** - Fast, isolated component testing
   ```bash
   go test -short ./...
   ```

2. **Integration Tests** - in-process Substrate S3 emulator (no Docker)
   ```bash
   go test -tags integration ./...
   ```

3. **Benchmarks** - Performance validation
   ```bash
   go test -bench=. ./...
   ```

4. **Real AWS Tests** - the same `integration` suites, run against a real S3
   bucket instead of the emulator. There is no separate build tag: real-AWS tests
   are gated by environment variables and skip themselves without them. This is
   what the release lane runs (`.github/workflows/real-aws-integration.yml`):
   ```bash
   CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1 \
   CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS=true \
   CARGOSHIP_TEST_BUCKET=<a throwaway bucket you own> \
   AWS_REGION=us-east-1 \
     go test -tags integration -p 1 -v ./... -timeout 30m
   ```
   `tests/artifact` runs a binary through `upload`, `verify` and `restore --all`:
   one it builds, or the one `CARGOSHIP_RELEASE_BINARY` names (an absolute path),
   as the Release workflow names the draft's own (#3119).
   It creates and deletes real objects (and costs a little money), and some suites
   empty the whole test bucket, so never point it at a bucket that holds data.
   `-p 1` keeps packages from cleaning up each other's objects in the shared
   bucket. A new real-AWS test must `t.Skip` when those variables are unset.

### Coverage Requirements

- **New code**: Must include comprehensive tests
- **Bug fixes**: Must include regression tests
- **Performance features**: Must include benchmarks

The pre-commit hook enforces a project-wide coverage floor (currently 56%) and a
code-quality score; check the current number with `make test-coverage`.

### Test Patterns

```go
func TestFeature(t *testing.T) {
    tests := []struct {
        name     string
        input    Input
        expected Expected
        wantErr  bool
    }{
        {"valid input", validInput, expectedOutput, false},
        {"error case", invalidInput, nil, true},
    }
    
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            // Test implementation
        })
    }
}
```

## 🏗️ Architecture

### Core Principles

1. **Modularity** - Clear separation of concerns
2. **Testability** - Easy to test components
3. **Performance** - Optimized for speed and efficiency
4. **Security** - Built-in security from the ground up
5. **Observability** - Comprehensive metrics and logging

### Key Modules

- **`pkg/pipeline/`** - Streaming pipeline (Scanner → Chunker → Archiver → Uploader)
- **`pkg/chunking/`** - File grouping into chunks and shard routing
- **`pkg/compression/`** - Compression (zstd and others)
- **`pkg/manifest/`** - Manifest read/write, query, and extraction
- **`pkg/aws/s3/`** - S3 upload transporters and Glacier restore
- **`pkg/launch/`** - Ghost-ship agents (autonomous NAS-side archival)
- **`pkg/tui/`** - Terminal user interface

### Adding New Features

1. **Design Document** - For significant features
2. **Interface Definition** - Clear API boundaries
3. **Implementation** - Follow existing patterns
4. **Testing** - Comprehensive test coverage
5. **Documentation** - Update relevant docs

## 📝 Documentation

### Documentation Types

- **User Documentation** - `docs/` folder for end users
- **API Documentation** - Go doc comments
- **Architecture Documentation** - Design decisions and rationale
- **Development Documentation** - Contributing and development guides

### Writing Guidelines

- Use clear, concise language
- Include code examples
- Keep documentation up to date with code changes
- Follow markdown best practices

## 🐛 Bug Reports

### Before Submitting

1. **Search existing issues** - Avoid duplicates
2. **Use latest version** - Ensure bug still exists
3. **Minimal reproduction** - Simplest case that shows the bug
4. **Environment details** - OS, Go version, CargoShip version

### Bug Report Template

```markdown
**CargoShip Version**: (output of `cargoship --version`)
**Go Version**: (output of `go version`)
**OS**: e.g. Ubuntu 22.04

**Description**
Clear description of the bug.

**Steps to Reproduce**
1. Run command `cargoship upload ...`
2. See error

**Expected Behavior**
What should have happened.

**Actual Behavior**
What actually happened.

**Logs/Output**
```
[Include relevant logs]
```
```

## 🌟 Feature Requests

### Feature Request Process

1. **Check roadmap** - See [ROADMAP.md](ROADMAP.md)
2. **Open discussion** - Use GitHub Discussions
3. **Gather feedback** - Community input welcomed
4. **Design proposal** - For complex features
5. **Implementation** - Follow development process

### Enhancement Guidelines

- Align with project goals
- Consider AWS optimization opportunities
- Maintain backward compatibility
- Include comprehensive testing

## 🎯 Priority Areas

We particularly welcome contributions aligned with the current
[roadmap](ROADMAP.md):

- **Cost & budget** - cost-analysis accuracy, reporting, budget/quota features
- **Reliability** - upload/restore robustness, resume, verification
- **Performance** - upload throughput and memory efficiency
- **DVC & workflows** - graduating the DVC integration from beta toward stable
- **Documentation & tests** - guides, examples, and edge-case coverage

Speculative directions (multi-cloud, ML-based optimization, a REST API) are
listed as **not committed** on the [roadmap](ROADMAP.md) — discuss in an issue
before investing significant effort.

## 🔄 Pull Request Process

### Before Submitting

1. **Fork from main branch**
2. **Create a branch** named for the change type: `git checkout -b feat/amazing-feature`
   (or `fix/…`, `refactor/…`, `docs/…`)
3. **Make changes** with tests
4. **Run pre-commit checks**
5. **Update documentation** if needed

### Pull Request Requirements

- **Clear description** - What and why
- **Breaking changes** - Clearly identified
- **Tests pass** - All checks green
- **Documentation updated** - If applicable
- **Conventional commits** - Clean commit history

### Definition of done

A change a user can notice isn't done until the docs that readers search for it
say so too:

- **Upgrading note.** Fill in the `## Upgrading note` section of the pull
  request description with one row per change a user can notice: a new refusal,
  a new exit code, output that moves between stdout and stderr, a changed column
  or default, or a new IAM permission. Each row says what changed and what to
  do about it. Don't edit `docs/start/upgrading.md` in the pull request; the
  maintainer folds the rows into it.
- **A troubleshooting row for every new refusal.** Add the symptom (the message
  the user sees), the cause and the fix to `docs/reference/troubleshooting.md`,
  and link to the detail rather than repeating it.
- **A recovery scenario if it can strand data.** If the change can leave objects
  billed in S3, a local store unreadable or a file unrestorable, add the steps to
  get out of it to `docs/reference/recovery.md`.
- **An exit-codes entry for a new exit code.** A command that now exits `1` or
  `2` where it exited `0`, or the other way round, goes in the release's
  "Changed in" box in `docs/reference/exit-codes.md`.
- **A verification row for each new guarantee.** A change that makes a promise
  (a refusal, a check, a figure the budget books) gets a row in
  `docs/project/verification.md` that cites the test proving it, as
  `` `test:Name` ``, so `scripts/ci/check-capabilities.sh` keeps the citation
  honest.
- **Regenerated CLI reference.** After any cobra command, flag or help-text
  change, run `bash docs/scripts/gen-cli.sh` and commit `docs/gen/cli`. CI fails a
  pull request whose generated reference is out of date. A new subcommand also
  needs an `@include` of its generated page in `docs/reference/commands/`.

### Review Process

1. **Automated checks** - CI must pass
2. **Code review** - At least one approval
3. **Testing validation** - Comprehensive testing
4. **Documentation review** - If docs changed
5. **Final approval** - Maintainer approval

## 🔒 Branch protection & releases

`main` and the `v*` release tags are protected by GitHub repository rulesets
(CSH-SEC-006), so all changes — **including release preparation** — land through
pull requests:

- **`main`**: no direct pushes and no force-push or deletion; linear history; a
  pull request is required; and a core set of always-run checks must pass before
  merge — **Build Tags Compile**, **Test with Race Detector**, **Integration
  (emulator)**, **Lint**, **Go Vulnerability Check**, and **Go SAST (gosec)**.
  (These come from the unconditional `test.yml`/`security.yml` workflows;
  path-filtered workflows like cross-platform smoke and doc-consistency are not
  required, so a docs-only or code-only PR is never stranded waiting on a check
  that its paths don't trigger.)
- **`v*` tags**: cannot be deleted or force-updated, so a published release's tag
  is immutable.

**Releasing is PR-based.** The version bump (`internal/version/version.txt` plus
the doc/CHANGELOG updates) goes up as a release-prep pull request. Those updates
include the framing of `docs/start/upgrading.md` (its description's version range,
a "Before you upgrade" entry, a checklist row for the release before, and "Check
your existing data once" rows) and the ids of the released section's headings,
which take the version (`{#unreleased-budgets}` becomes `{#v0-54-0-budgets}`) so
the next unreleased section can't reuse them. Once released, an id is frozen,
since links to it may be anywhere. So v0.53.0's subsections keep the
`{#next-*}` ids they were released with (`{#next-uploads}` and the rest), from
before this rule: don't rename them to `{#v0-53-0-*}`. Once the release-prep
pull request merges,
the annotated `vX.Y.Z` tag is created on the resulting `main` commit, which fires
the Release and docs workflows. The Release workflow builds a draft release,
verifies its signature and notarization, and runs the real-AWS lane against the
draft's own linux/amd64 binary. Only when they pass does it publish the draft,
then push the Homebrew cask, the Scoop manifest and the image's version and
`latest` tags, and start the docs deploy (#3119). A tag can't be moved or
deleted, so a failed candidate stays a draft, and its fix ships as the next
patch.

**A draft holds the docs deploys.** While `version.txt` on `main` names a
release that isn't published (its tag isn't pushed yet, its draft isn't made
yet, or the draft is waiting or failed), each push to `main` builds the docs
but doesn't deploy them. GitHub Pages serves a commit's first deployment, so
the deploy the Release workflow starts once it publishes must be the first one
of `main`'s commit, or the site keeps the previous release's root tree (#898).
A failed candidate's draft therefore holds `main`'s docs deploys until it is
published, by re-running the Release run's failed jobs. To give a candidate up,
delete its draft with `gh release delete vX.Y.Z --yes`. Leave out
`--cleanup-tag`, because the tag can't be deleted. Deleting the draft doesn't
end the hold by itself: a tag with no release looks the same as one whose
Release run hasn't made its draft yet. To deploy `main` before the next release
is published, run the Deploy Documentation workflow by hand, which always
deploys. Don't run it while a draft may still be published, since that deploy
would then be the commit's first.

The post-release
verification-report row is likewise filled via a follow-up PR; the live
verification-reports page is built from `main`, so it shows the row once that
PR merges (#717).

Two release-prep checks keep the framing from missing a release's changes:

- **The "Check your existing data once" rows.** A fix that leaves earlier
  damage in place says so in its upgrading row, in its What-to-do or in a
  sentence about the release before. Grep the new release's section for those
  sentences, with the release being cut as `NEW` and the one before as `PREV`:

  ```bash
  NEW=0.56.0 PREV=0.55.0
  P=${PREV//./\\.}
  awk -v h="## v$NEW" 'index($0, h) == 1 {f = 1; next} /^## v/ {f = 0} f {print NR ": " $0}' \
    docs/start/upgrading.md |
    grep -E "v$P deleted|and v$P (said|took|deleted)|deleted (those|them|it)|left,? .*billed|stayed billed|v$P or earlier|[Ii]f you .* v$P|v$P (took|numbered|kept|stored|wrote|closed|counted|read) |\| .*Before, "
  ```

  This is a first pass, not the check itself: it lists the rows that may need
  one (47 of v0.55.0's 150, among them all five that #2899 found missing; 10
  of v0.56.0's 71, among them the two that #3015 found missing, which it
  caught only once it took `and v$P said`, `left, … billed` and
  `deleted those`), and a person still reads each row it lists, and the rest
  of the section, row by row. Each row that states earlier damage needs a
  Check once row, or a note in the release-prep pull request on why it needs
  none (#2899).
- **The exit-codes box.** `docs/reference/exit-codes.md` needs the release's
  `::: warning Changed in vX.Y.Z` box, or, for a release that changes no exit
  code, the line `<!-- No exit code changed in vX.Y.Z -->`.
  `scripts/ci/check-doc-versions.sh` fails a tree whose `version.txt` names a
  release without one.

The real-AWS workflow has two jobs, which the Release workflow calls as
**Real-AWS verification**. **Real-AWS integration** fails only when
verification fails: the suite, or a release binary that wasn't the one tested.
**Attach report to release** uploads the report to the draft, passed or failed,
and fails only when that upload fails. Publishing needs both. When only the
attach failed, re-run the Release run's failed jobs: that attaches the report and
publishes. To re-attach a report without re-running anything, dispatch the
real-AWS workflow with `reattach_run_id` set to the Release run's ID.

**Which real-AWS runs can cancel which.** The suite can't share a bucket with a
concurrent run: `pkg/aws/s3` writes fixed keys at the bucket's root, and its
cleanup deletes everything it lists there. So runs on one bucket queue in one
concurrency group, and GitHub keeps one pending job per group: a third run
queued behind a pending one cancels it, even with `cancel-in-progress: false`.

- **A release's lane** runs in the release bucket and the one group
  `real-aws-release` when the repository variable `AWS_CI_RELEASE_BUCKET` names
  a bucket other than `AWS_CI_BUCKET`. Only releases' lanes join that group, so
  the canary and pre-checks never cancel one, and two releases' lanes at once
  (say a failed candidate's re-run while the next tag's lane runs) queue rather
  than share the bucket. A third release lane queued while one is pending does
  cancel the pending one. That is loud: its Release run fails and the draft
  stays unpublished. Re-running that run's failed jobs runs the lane again.
- **Without `AWS_CI_RELEASE_BUCKET`,** a release's lane shares
  `real-aws-integration` and `AWS_CI_BUCKET` with the canary and pre-checks, and
  its guard step warns. A third run queued behind it while it is pending cancels
  it, and the draft then stays unpublished until its failed jobs are re-run.
- **The weekly canary and a dispatched pre-check** share `real-aws-integration`
  and `AWS_CI_BUCKET`, without cancelling a running job. A third run queued
  behind a pending one cancels that pending one.
- **A re-attach** runs no suite and names a group of its own per Release run, so
  it never waits on or cancels a suite.

To set up the release bucket, create a second bucket in the same account and
region as `AWS_CI_BUCKET`, with the same settings (its lifecycle rule included),
give the CI role the same access to it, and set `AWS_CI_RELEASE_BUCKET` to its
name.

The docs deploy that the Release workflow starts after publishing names the
release (`release_tag`). That run reads the release list again, with backoff,
until it shows the release as published, and fails rather than deploy the
previous root (`scripts/ci/docs-release-read.sh`). It refuses a `release_tag`
that isn't `vX.Y.Z` or `vX.Y.Z-PRERELEASE` before reading anything, as the
real-AWS lane's guard does. The root tree is the newest
published stable release; a published prerelease never becomes the root, but it
does count as published, so it doesn't hold `main`'s deploys.

## 🤝 Community

### Code of Conduct

CargoShip is committed to providing a welcoming and inclusive environment for all contributors. Please:

- Be respectful and constructive
- Help others learn and grow
- Focus on what's best for the community
- Show empathy and kindness

### Getting Help

- **GitHub Discussions** - General questions and ideas
- **GitHub Issues** - Bug reports and feature requests
- **Documentation** - [cargoship.app](https://cargoship.app)
- **Code Review** - Learn from PR feedback

### Recognition

Contributors are recognized in:
- **CHANGELOG.md** - Feature and fix credits
- **Repository contributors** - GitHub contributors page
- **Release notes** - Significant contribution highlights

## 📜 License

By contributing to CargoShip, you agree that your contributions will be licensed under the MIT License.

---

## Attribution

CargoShip builds upon the excellent work of Duke University's SuitcaseCTL project. We gratefully acknowledge their innovation in research data management and continue their spirit of open collaboration.

**Ready to contribute?** Start by exploring our [good first issues](https://github.com/scttfrdmn/cargoship/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22) or join the discussion in [GitHub Discussions](https://github.com/scttfrdmn/cargoship/discussions).

---

*Ship your contributions with confidence. Ship them with CargoShip.* 🚢