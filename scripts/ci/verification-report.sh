#!/usr/bin/env bash
# scripts/ci/verification-report.sh
#
# Generates a dated, per-release integrity verification report from the output
# of the real-AWS integration suite (#270 leg 3, sub-issue #5: "publish a dated
# verification report per release"). Trust compounds when it is visible and
# dated: this turns the transient CI evidence into a durable, published artifact.
#
# It does NOT run the tests — it parses their `go test -v` output (so the report
# reflects exactly the run that gated the release, no double execution and no
# risk of the numbers drifting from what actually passed). The caller runs the
# suite, tees stdout to a log, and passes that log here.
#
# Inputs:
#   -i <file>   go test -v output log (required)
#   -v <ver>    version string, e.g. v0.15.0 (required)
#   -d <date>   ISO date stamp (required; passed in — the workflow owns the clock)
#   -c <sha>    commit SHA (optional)
#   -a <name>   the release archive whose binary the run tested (optional, the
#               Release workflow's: cargoship_<ver>_linux_x86_64.tar.gz)
#   -s <sha>    that binary's SHA-256, in hex (required with -a)
#   -o <file>   output markdown path (default: stdout)
#
# Exit codes: 0 = report written (suite passed); 1 = usage/parse error;
# 2 = the parsed log shows FAILs, or with -a the release binary's round-trip
# didn't pass (the report is still written, marked FAILED).

set -euo pipefail

LOG=""
VERSION=""
DATESTAMP=""
COMMIT=""
ARCHIVE=""
BINARY_SHA=""
OUT=""

usage() {
  cat <<EOF
Usage: $0 -i <test-log> -v <version> -d <iso-date> [-c <commit>]
          [-a <release-archive> -s <binary-sha256>] [-o <out.md>]

Generate a dated per-release integrity verification report from real-AWS
integration test output.
EOF
}

while getopts "i:v:d:c:a:s:o:h" opt; do
  case "$opt" in
    i) LOG="$OPTARG" ;;
    v) VERSION="$OPTARG" ;;
    d) DATESTAMP="$OPTARG" ;;
    c) COMMIT="$OPTARG" ;;
    a) ARCHIVE="$OPTARG" ;;
    s) BINARY_SHA="$OPTARG" ;;
    o) OUT="$OPTARG" ;;
    h) usage; exit 0 ;;
    *) usage; exit 1 ;;
  esac
done

if [ -z "$LOG" ] || [ -z "$VERSION" ] || [ -z "$DATESTAMP" ]; then
  echo "error: -i, -v, and -d are required" >&2
  usage
  exit 1
fi
if [ -n "$ARCHIVE" ] && [ -z "$BINARY_SHA" ]; then
  echo "error: -a needs -s, the SHA-256 of the binary the run tested" >&2
  usage
  exit 1
fi
if [ ! -f "$LOG" ]; then
  echo "error: test log not found: $LOG" >&2
  exit 1
fi

# --- Parse the round-trip evidence markers -----------------------------------
# The property test emits, per storage path:
#   VERIFICATION_EVIDENCE mode=direct files=10 bytes=12345 chunked=false
# Sum files/bytes across all markers and record which paths were exercised.
total_files=0
total_bytes=0
paths_seen=""
while IFS= read -r line; do
  files=$(echo "$line" | sed -n 's/.*files=\([0-9]*\).*/\1/p')
  bytes=$(echo "$line" | sed -n 's/.*bytes=\([0-9]*\).*/\1/p')
  mode=$(echo "$line" | sed -n 's/.*mode=\([a-z]*\).*/\1/p')
  [ -n "$files" ] && total_files=$((total_files + files))
  [ -n "$bytes" ] && total_bytes=$((total_bytes + bytes))
  [ -n "$mode" ] && paths_seen="$paths_seen $mode"
done < <(grep -F "VERIFICATION_EVIDENCE" "$LOG" || true)

# De-dup the storage-path list, preserving a stable order.
storage_paths=""
for p in direct chunked; do
  case " $paths_seen " in
    *" $p "*) storage_paths="${storage_paths:+$storage_paths, }$p" ;;
  esac
done
[ -z "$storage_paths" ] && storage_paths="(none observed)"

# --- Writer isolation evidence (#520/#604) -----------------------------------
# TestWriterIsolationRoundTrip emits a DISTINCT marker (deliberately NOT summed
# into the fixed-corpus files/bytes above):
#   VERIFICATION_WRITER_ISO writer_id=lab-nas-1 files=10 prefix=…
writer_iso_section=""
wiso=$(grep -F "VERIFICATION_WRITER_ISO" "$LOG" | head -1 || true)
if [ -n "$wiso" ]; then
  wfiles=$(echo "$wiso" | sed -n 's/.*files=\([0-9]*\).*/\1/p')
  wid=$(echo "$wiso" | sed -n 's/.*writer_id=\([^ ]*\).*/\1/p')
  writer_iso_section=$(cat <<WISO

## Writer isolation (#520)

- ✅ verified — **${wfiles}** files round-tripped byte-identical under \`writers/${wid}/\` on real S3 (fleet writer isolation).
WISO
)
fi

# --- Release artifact evidence (#3119) ---------------------------------------
# tests/artifact runs a built binary through upload, verify and restore --all,
# and emits a DISTINCT marker per storage path (not summed into the fixed
# corpus above):
#   VERIFICATION_ARTIFACT source=release sha256=<hex> mode=direct files=10 bytes=…
# source=release is the binary CARGOSHIP_RELEASE_BINARY named, the draft's own
# in the Release workflow; source=build is one built from the tree. With -a,
# the run was a release's: the section passes only when the test passed, and
# every marker names the release binary with the SHA-256 given by -s, for both
# storage paths. Anything else fails the report, as a release whose own binary
# wasn't the one tested is not verified.
art_result=""
if grep -qE '^--- FAIL: TestReleaseBinaryRoundTrip \(' "$LOG"; then
  art_result="FAIL"
elif grep -qE '^--- PASS: TestReleaseBinaryRoundTrip \(' "$LOG"; then
  art_result="PASS"
fi
art_markers=$(grep -F "VERIFICATION_ARTIFACT" "$LOG" || true)
art_files=0
art_bytes=0
art_modes=""
art_sources=""
art_shas=""
while IFS= read -r line; do
  [ -z "$line" ] && continue
  f=$(echo "$line" | sed -n 's/.*files=\([0-9]*\).*/\1/p')
  b=$(echo "$line" | sed -n 's/.*bytes=\([0-9]*\).*/\1/p')
  [ -n "$f" ] && art_files=$((art_files + f))
  [ -n "$b" ] && art_bytes=$((art_bytes + b))
  art_modes="$art_modes $(echo "$line" | sed -n 's/.*mode=\([a-z]*\).*/\1/p')"
  art_sources="$art_sources $(echo "$line" | sed -n 's/.*source=\([a-z]*\).*/\1/p')"
  art_shas="$art_shas $(echo "$line" | sed -n 's/.*sha256=\([0-9a-f]*\).*/\1/p')"
done <<<"$art_markers"
art_paths=""
for p in direct chunked; do
  case " $art_modes " in
    *" $p "*) art_paths="${art_paths:+$art_paths, }$p" ;;
  esac
done
# Human-readable byte size.
human_bytes() {
  local b=$1
  if [ "$b" -ge 1073741824 ]; then awk "BEGIN{printf \"%.2f GB\", $b/1073741824}"
  elif [ "$b" -ge 1048576 ]; then awk "BEGIN{printf \"%.2f MB\", $b/1048576}"
  elif [ "$b" -ge 1024 ]; then awk "BEGIN{printf \"%.2f KB\", $b/1024}"
  else echo "${b} B"; fi
}

artifact_ok=true
artifact_section=""
if [ -n "$ARCHIVE" ]; then
  why=""
  if [ "$art_result" != "PASS" ]; then
    why="TestReleaseBinaryRoundTrip ${art_result:-did not report a result}"
  elif [ "$art_paths" != "direct, chunked" ]; then
    why="the round-trip covered ${art_paths:-no storage path}, not both"
  else
    for src in $art_sources; do
      [ "$src" = release ] || why="the test ran a binary built from source, not the release's"
    done
    for sha in $art_shas; do
      [ "$sha" = "$BINARY_SHA" ] || why="the test ran a binary with SHA-256 ${sha}, not the release's"
    done
  fi
  if [ -z "$why" ]; then
    art_line="- ✅ verified — the release's own binary round-tripped **${art_files}** files ($(human_bytes "$art_bytes"); ${art_paths}) byte-identical through \`upload\`, \`verify\` and \`restore --all\` on real S3."
  else
    artifact_ok=false
    art_line="- ❌ not verified — ${why}. See CI."
  fi
  artifact_section=$(cat <<ART

## Release artifact (#3119)

- **Archive:** \`${ARCHIVE}\`, downloaded from the draft release and checked against its signed \`checksums.txt\`
- **Binary SHA-256:** \`${BINARY_SHA}\`
${art_line}
ART
)
elif [ -n "$art_result" ]; then
  artifact_section=$(cat <<ART

## Built binary

- TestReleaseBinaryRoundTrip: **${art_result}**, with a binary built from this commit's source (${art_paths:-no storage path}). This run tested no release artifact.
ART
)
fi

# --- Parse per-package pass/fail from `go test` summary lines ----------------
# Lines look like: "ok  \tgithub.com/.../pkg/pipeline\t105.336s"
#              or:  "FAIL\tgithub.com/.../pkg/foo\t0.5s"
pkg_ok=$(grep -cE '^ok[[:space:]]+github.com/scttfrdmn/cargoship' "$LOG" || true)
pkg_fail=$(grep -cE '^FAIL[[:space:]]+github.com/scttfrdmn/cargoship' "$LOG" || true)
pkg_ok=${pkg_ok:-0}
pkg_fail=${pkg_fail:-0}

bytes_h=$(human_bytes "$total_bytes")

status="PASSED"
badge="✅"
exit_code=0
if [ "$pkg_fail" -gt 0 ] || [ "$artifact_ok" != true ]; then
  status="FAILED"
  badge="❌"
  exit_code=2
fi

# --- Round-trip invariant result (#1594) ---------------------------------------
# The byte-identity cell comes from the round-trip test's own result, not the
# run's overall status: another suite failing says nothing about byte identity
# (v0.51.0 published ">=1" over a round-trip that passed). go test -v prints a
# top-level test's result at column 0:
#   --- PASS: TestRoundTripProperty (1.80s)
# Each file that differs after restore is one testify failure whose message
# holds
#   BYTE MISMATCH after round-trip for <path> (integrity invariant failed)
# The test says it once per file of each sub-test's corpus, from its full
# restore, which compares every file; its selective restore, which compares
# some of them again, says "mismatch for <path>" instead, so a file that
# differs is counted once against the files the markers report (#3178).
# The markers above are no use here: the comparison uses assert, so they are
# emitted even when a file differs. No result line at all (a timeout, a build
# failure, the test not run) is "unknown".
rt_result=""
if grep -qE '^--- FAIL: TestRoundTripProperty \(' "$LOG"; then
  rt_result="FAIL"
elif grep -qE '^--- PASS: TestRoundTripProperty \(' "$LOG"; then
  rt_result="PASS"
fi
rt_mismatches=$(grep -cF 'BYTE MISMATCH after round-trip for ' "$LOG" || true)
rt_mismatches=${rt_mismatches:-0}
# The files cell comes from the same result: the marker total counts files
# compared, not files that matched.
case "$rt_result" in
  PASS)
    identical_files="**${total_files}**"
    byte_identity="**0**"
    ;;
  FAIL)
    if [ "$rt_mismatches" -gt 0 ]; then
      identical_files="**$((total_files - rt_mismatches))** (of ${total_files}; ${rt_mismatches} differ)"
      byte_identity="**${rt_mismatches}** (the round-trip test failed, see CI)"
    else
      identical_files="**see CI** (the round-trip test failed)"
      byte_identity="**see CI** (the round-trip test failed)"
    fi
    ;;
  *)
    identical_files="**unknown** (the round-trip test's result is not in the log)"
    byte_identity="**unknown, see CI** (the round-trip test's result is not in the log)"
    ;;
esac

commit_line=""
[ -n "$COMMIT" ] && commit_line="- **Commit:** \`${COMMIT}\`"

# List the integration suites that ran (the `ok`/`FAIL` package lines), so the
# report names the actual evidence, not just a count.
suite_lines=$(grep -E '^(ok|FAIL)[[:space:]]+github.com/scttfrdmn/cargoship' "$LOG" \
  | sed -E 's#^(ok|FAIL)[[:space:]]+github.com/scttfrdmn/cargoship/([^[:space:]]+)[[:space:]]+([0-9.]+s).*#- `\2` — \1 (\3)#' \
  | sort -u || true)
[ -z "$suite_lines" ] && suite_lines="- (no integration packages recorded)"

render() {
  cat <<EOF
# Integrity Verification Report — ${VERSION}

${badge} **${status}**

- **Version:** ${VERSION}
- **Date:** ${DATESTAMP}
${commit_line}
- **Target:** real AWS S3 (dedicated \`cargoship-dev\` account)

CargoShip's core promise is that **what you restore is byte-identical to what
you uploaded**. This report is the dated, per-release evidence for that claim:
the whole-pipeline round-trip invariant and the credential-gated integration
suites, run against **real S3** at release time. It is generated from the actual
test output that gated this release — see [Integrity model](/project/integrity).

## Round-trip integrity invariant

A deliberately hostile corpus (empty files, large files, incompressible and
highly-compressible content, deep nesting, unicode / spaces / dotfile names) was
uploaded through the real pipeline and restored through the real
\`SelectiveExtractor.BatchRestore\`, then every file's SHA-256 was compared to
the source.

| Metric | Value |
|---|---|
| Files round-tripped byte-identical | ${identical_files} |
| Bytes round-tripped | **${bytes_h}** (${total_bytes} bytes) |
| Storage paths exercised | ${storage_paths} |
| Byte-identity failures | ${byte_identity} |
${writer_iso_section}
${artifact_section}

## Integration suites (real S3)

Passed: **${pkg_ok}** · Failed: **${pkg_fail}**

${suite_lines}

## What this does and does not show

- **Shows:** for this exact build, the upload→restore path preserves bytes
  across both direct and chunked storage, verified against real S3, over an
  adversarial corpus. The manifest is independently readable and schema-valid.
- **Does not show:** a proof for all possible inputs, protection against
  source-side corruption before upload, or cost/performance guarantees. Those
  are honestly bounded, not proven — see the Integrity model page.

## Reproduce

\`\`\`bash
# Requires AWS credentials + a test bucket (see docs/project/integrity.md).
CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1 \\
CARGOSHIP_ENABLE_AWS_INTEGRATION_TESTS=true \\
CARGOSHIP_TEST_BUCKET=<your-bucket> AWS_REGION=us-east-1 \\
  go test -tags integration -run TestRoundTripProperty -v ./pkg/pipeline/
# The release binary's round-trip, with the release's linux/amd64 archive
# unpacked in the current directory (#3119):
CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1 \\
CARGOSHIP_TEST_BUCKET=<your-bucket> AWS_REGION=us-east-1 \\
CARGOSHIP_RELEASE_BINARY="\$PWD/cargoship" CARGOSHIP_RELEASE_VERSION=${VERSION#v} \\
  go test -tags integration -run TestReleaseBinaryRoundTrip -v ./tests/artifact/
\`\`\`

---
_Generated by \`scripts/ci/verification-report.sh\` from the release-gating test run._
EOF
}

if [ -n "$OUT" ]; then
  render > "$OUT"
  echo "wrote verification report: $OUT (status=$status, files=$total_files, bytes=$total_bytes)" >&2
else
  render
fi

exit "$exit_code"
