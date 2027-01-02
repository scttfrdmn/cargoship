# CargoShip Development with Claude Code

## Project Context
CargoShip is a verifiable data-archiving tool for S3: an open archive format, end-to-end SHA-256 verification, selective recovery, and recovery without CargoShip, built on a cost-aware transfer layer (staging, compression, content-aware chunking, prefix sharding). (Multi-region is an experimental/roadmap library, not a shipping upload feature — see the Multi-Region section.)

**Current Version**: v0.57.0 (Released 2026-12-30)

**Formal assurance** lives in `formal/` (epic #3130): the M0 contract and assumptions, then a Lean 4 model. Never say CargoShip "is formally verified"; name each proven property, the model version, its assumptions and its conformance status (#3125).

## Response Style
- Concise by default. No explanations unless asked.
- No file creation unless explicitly requested.
- Fix bugs silently unless cause is non-obvious.

## Go Standards
- Go 1.27+ with modules
- `gofmt`, `goimports` on all code
- Pass `go vet`, `staticcheck`, `golangci-lint` before done
- Godoc comments on all exported identifiers
- No `panic` except unrecoverable init failures

## Code Style
- Idiomatic short names: `r` for reader, `ctx` for context, `err` for error
- Wrap errors with `fmt.Errorf("operation: %w", err)`
- Return early on errors; avoid deep nesting
- Prefer standard library over dependencies
- Group imports: stdlib, external, internal

## CLI Patterns
- Use `cobra` for CLI structure
- Flags over args when >1 input
- Exit codes: 0=success, 1=error, 2=usage error
- Stderr for errors/logs, stdout for output
- Support `--json` output where applicable

## AWS SDK
- Use `aws-sdk-go-v2`
- Load config with `config.LoadDefaultConfig(ctx)`
- Always pass context for cancellation
- Wrap SDK errors with operation context
- Use pagination helpers for list operations

### AWS Integration Testing (CargoShip-Specific)
Enable real AWS S3 integration tests with environment variables:
```bash
export CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1
export CARGOSHIP_TEST_BUCKET=cargoship-test-bucket
export AWS_REGION=us-west-2
export AWS_PROFILE=your-profile
go test -v -tags=integration ./pkg/aws/s3 -timeout=30m
```

Tests automatically create and clean up test buckets. Use custom bucket name via `CARGOSHIP_TEST_BUCKET`.

## Testing
- Minimum 60% coverage, target 80%+
- Table-driven tests as default
- Use `t.Helper()` in test helpers
- Mock AWS with interfaces, not SDK mocks
- Test error paths, not just happy path
- Use `testdata/` for fixtures
- Golden files for complex output verification

## Security
- Never log credentials or tokens
- Use `golang.org/x/crypto` for cryptographic operations
- Validate all external inputs
- Sanitize before logging user-provided data
- Budget alert credentials: Email SMTP passwords, Slack webhook URLs (opt-in, disabled by default)

## Git & GitHub
- Use `gh` CLI for all GitHub operations
- Conventional commits: `feat:`, `fix:`, `refactor:`, `test:`, `docs:`, `chore:`
- Branch naming: `feat/`, `fix/`, `refactor/` prefixes
- PR per feature/fix; link to issue
- Close issues via commit message: `Fixes #123`, `Closes #123`
- **Wait on CI with a watch, never a `sleep` poll.** Use
  `gh pr checks <pr> --watch --fail-fast` or `gh run watch <id> --exit-status`,
  backgrounded, so completion wakes you. A full check set takes ~5-8 min (the
  fuzz burst and race detector are the long tails), so any fixed sleep either
  wastes wall-clock or wakes early and needs another poll. Same rule for
  anything with a native wait (`wait`, `--follow`, `--wait`).

## Pre-commit Checks
- Run before every commit: `gofmt`, `go vet`, `staticcheck`
- Smoke tests: `go test -short ./...`
- Zero linting issues required

## Project Tracking
- Track all work via GitHub Issues: https://github.com/scttfrdmn/cargoship/issues
- Use GitHub Projects for planning/status
- Use Milestones for releases/versions
- Create labels as needed if no good existing match

## Do Not
- Create README, docs, or configs unless asked
- Add dependencies without justification
- Use `interface{}` or `any` without reason
- Ignore returned errors
- Use global state

## CargoShip Architecture (Key Components)

### Pipeline (pkg/pipeline/)
Streaming architecture: Scanner → Chunker → Archiver → S3 Uploader
- Zero local disk usage (io.Pipe streaming)
- Bounded memory: O(chunk_size × workers)
- Multi-prefix S3 sharding: shards × 2 workers × 4 parts of upload concurrency (S3 per-prefix limits apply only after S3 scales a prefix, #882)
- Adaptive shard count: Automatically optimizes S3 prefix count based on workload size, file count, and system resources (Issue #106)

### Budget & Cost Management (pkg/aws/cost/)
- Dual budget controls: Cost budgets (USD) + volume quotas (GB)
- Project-based tracking: Each manifest upload ID = project
- Forecasting (`cost forecast`, `burnrate`, `exhaustion`) is cut in the v0.60.0 redesign (#3109, decision 8 on #3113); don't extend it
- Multi-channel alerts: Email (SMTP), Slack, CloudWatch, custom webhooks

### Chunking Engine (pkg/chunking/)
Intelligent content-aware chunking with compression estimation and archive padding.

### Magika AI File Type Detection (pkg/detection/, Issue #30)
AI-powered file type detection using Google's Magika deep learning model:
- **Integration Point**: Scanner stage with batch processing (100 files/batch)
- **Performance**: ~1000 files/sec throughput, ~0.5ms amortized overhead
- **Detection**: 200+ content types vs ~100 file extensions (extension-based)
- **Priority System**: Magika AI → extension-based → unknown
- **Graceful Fallback**: Always functional, never blocks uploads
- **Metadata Storage**: Results in `File.Metadata["magika_type"]`
- **Compression Benefit**: 5-15% better compression ratios on mixed content

**Installation** (optional, opt-in feature):
```bash
pip install magika  # or: pipx install magika
magika --version    # verify: magika 1.0.x standard_v3_3
```

**Configuration** (see `examples/magika-config.yaml`):
```yaml
format_floor: v0.58   # required in every config file from v0.58.0 (#3166)
magika:
  enabled: true
  batch_size: 100
  timeout: "30s"
  enable_cache: true
```

**Architecture**:
1. Scanner discovers files via `filepath.Walk`
2. Batches 100 files → Magika CLI (`magika --json [files...]`)
3. Results stored in `File.Metadata["magika_type"]`
4. Compression selector checks metadata first, falls back to extension
5. If Magika unavailable: log warning, use extension-based detection

**Content-Aware Compression** (Issue #105 + Issue #30):
- **Code** (python, go, js, etc.): Level 9 (best compression)
- **Documents** (pdf, docx): Level 6 (good compression)
- **Images** (jpeg, png): Level 1 (already compressed)
- **Video/Audio** (mp4, mp3): No compression (already compressed)
- **Archives** (zip, tar): No compression (already compressed)
- **Binary** (elf, pe): Level 3 (fast compression)

Magika enhances detection by identifying content types that extensions miss (e.g., code in .bin files, misnamed files without extensions).

### Multi-Region (pkg/multiregion/) — EXPERIMENTAL / ROADMAP
A library in `pkg/multiregion` providing building blocks for region-aware load
balancing, health checking, and failover. **Not wired into `cargoship upload`** —
the CLI uploads to a single `--region`; the coordinator/health/failover paths are
simulated and reached only by internal tooling. Kept as a roadmap item; do not
describe it as a shipping feature. See `docs/guides/features/multi-region.md` and
`docs/project/maturity.md` (marked Experimental). The `check-no-dead-imports`
guard keeps it off the CLI until it's genuinely wired.

## CLI Commands Reference

### Core Operations
```bash
# Upload with automatic shard count (default behavior)
cargoship upload <path> s3://<bucket>/<prefix>

# Upload with manual shard count (override auto-detection)
cargoship upload <path> s3://<bucket>/<prefix> --shard-count 16

# Estimate costs
cargoship estimate <path> --storage-class GLACIER_IR
```

### Shard Count Optimization (v0.7.0, Issue #106)
Shard count is now automatically optimized by default based on:
- File count (1 shard per 10k files)
- Total compressed size (1 shard per 10 GB)
- Available CPU cores (1 shard per 2 cores)
- Available memory constraints
- Load balancing (minimum 6 chunks per shard)

**Range**: 4-32 shards (enforces minimum parallelism, caps maximum overhead)

```bash
# Auto mode (default, shard-count=0)
cargoship upload ./mydata s3://mybucket/backup

# Manual override
cargoship upload ./mydata s3://mybucket/backup --shard-count 20
```

### Budget Management (v0.6.0)
```bash
cargoship budget set <project-id> --cost 1000 --volume 500   # USD / GB; 0 = unlimited
cargoship budget set --global --cost 10000 --volume 5000      # org-wide ceiling
cargoship budget status
cargoship cost projects
cargoship cost forecast --model ensemble
cargoship alerts configure email --smtp-host smtp.gmail.com
```

### Fleet Mode (ghostship, v0.32.0)
```bash
cargoship ghostship config-keygen --out ./keys                # operator signing key (once)
cargoship ghostship init s3://bucket/base --writer-id ID \
  --public-key ./keys/config-signing-public.pem [--mint]      # bundle; --mint provisions IAM live
cargoship ghostship sign-config box.yaml --key ./keys/config-signing-private.pem \
  --config-url s3://bucket/base                               # bound to BASE/fleet/<id>/ (#1027)
cargoship ghostship run --config-url s3://bucket/base \
  --public-key pub.pem --writer-id ID                         # agent: pull + verify signed config
cargoship fleet status  s3://bucket/base                       # control side (read-only)
cargoship fleet monitor s3://bucket/base --once                # stale-writer alerts
cargoship fleet lock-status s3://bucket/base                   # immutability audit
cargoship ghostship scuttle ID [--purge-data s3://bucket/base --yes]
```

**Verify examples against the generated reference.** The command examples in this file are
hand-maintained and **not** covered by a drift gate (`scripts/ci/check-readme-commands.sh`
guards README.md only). Before trusting or copying one, check
`docs/gen/cli/cargoship_<command>.md` — generated from cobra and kept current by the CLI-docs
gate. A stale example here propagates into real work: that is how the invalid
`budget set --max-budget/--max-volume-gb` form survived until #656 (fixed 2026-09-19).

See full documentation in `docs/` for detailed usage.
