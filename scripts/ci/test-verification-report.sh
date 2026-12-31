#!/usr/bin/env bash
# scripts/ci/test-verification-report.sh
#
# Tests scripts/ci/verification-report.sh against recorded `go test -v` logs in
# scripts/ci/testdata/verification-report/. Each case checks the report's
# headline, its exit code, and its "Files round-tripped byte-identical" and
# "Byte-identity failures" cells.
#
# #1594: the byte-identity cell came from the run's overall status, so a
# release whose round-trip passed but some unrelated suite failed (v0.51.0)
# published "Byte-identity failures: >=1". And the files cell summed the
# evidence markers, which are emitted even when a file differs. Both cells
# must come from the round-trip invariant test's own result.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/verification-report.sh"
data="$here/testdata/verification-report"
failed=0

# row LOG REPORT LABEL WANT: the report's table row LABEL reads WANT.
row() {
  local log=$1 out=$2 label=$3 want=$4 got
  got=$(grep -F -- "| $label |" <<<"$out" || true)
  if [ "$got" != "| $label | $want |" ]; then
    echo "FAIL $log: '$label' row"
    echo "  got:  $got"
    echo "  want: | $label | $want |"
    failed=1
  fi
}

# check LOG WANT_EXIT WANT_HEADLINE WANT_FILES WANT_FAILURES
check() {
  local log=$1 want_exit=$2 want_headline=$3 want_files=$4 want_failures=$5
  local out rc=0
  out=$(bash "$script" -i "$data/$log" -v v0.0.0-test -d 2026-01-01 2>&1) || rc=$?
  if [ "$rc" -ne "$want_exit" ]; then
    echo "FAIL $log: exit $rc, want $want_exit"
    failed=1
  fi
  if ! grep -qxF -- "$want_headline" <<<"$out"; then
    echo "FAIL $log: no headline line '$want_headline'"
    failed=1
  fi
  row "$log" "$out" "Files round-tripped byte-identical" "$want_files"
  row "$log" "$out" "Byte-identity failures" "$want_failures"
}

check all-pass.log 0 "✅ **PASSED**" "**20**" "**0**"
# The v0.51.0 case: another suite's failure says nothing about byte identity.
check roundtrip-pass-other-suite-fail.log 2 "❌ **FAILED**" "**20**" "**0**"
# 20 files reported by the markers, 2 of them differ.
check roundtrip-byte-mismatch.log 2 "❌ **FAILED**" \
  "**18** (of 20; 2 differ)" \
  "**2** (the round-trip test failed, see CI)"
check roundtrip-fail-before-compare.log 2 "❌ **FAILED**" \
  "**see CI** (the round-trip test failed)" \
  "**see CI** (the round-trip test failed)"
check roundtrip-missing.log 2 "❌ **FAILED**" \
  "**unknown** (the round-trip test's result is not in the log)" \
  "**unknown, see CI** (the round-trip test's result is not in the log)"

# artifact LOG SHA WANT_EXIT WANT_HEADLINE WANT_LINE: the report of a release
# run (#3119), with -a and -s naming the release's binary, has headline
# WANT_HEADLINE and a line WANT_LINE in its release-artifact section. A run
# whose test passed with another binary than the release's fails the report.
artifact() {
  local log=$1 sha=$2 want_exit=$3 want_headline=$4 want_line=$5
  local out rc=0
  out=$(bash "$script" -i "$data/$log" -v v0.0.0-test -d 2026-01-01 \
    -a cargoship_0.0.0-test_linux_x86_64.tar.gz -s "$sha" 2>&1) || rc=$?
  if [ "$rc" -ne "$want_exit" ]; then
    echo "FAIL $log (-s $sha): exit $rc, want $want_exit"
    failed=1
  fi
  if ! grep -qxF -- "$want_headline" <<<"$out"; then
    echo "FAIL $log (-s $sha): no headline line '$want_headline'"
    failed=1
  fi
  if ! grep -qxF -- "$want_line" <<<"$out"; then
    echo "FAIL $log (-s $sha): no line '$want_line'"
    echo "  got: $(grep -F -- '- ✅ verified — the release' <<<"$out" || grep -F -- '- ❌ not verified' <<<"$out" || true)"
    failed=1
  fi
}

sha=771f3ddc878f2e86c5f02e2d3b5d6f49449982bbe98d6bebf5dac763c22ca5f1
other=0000000000000000000000000000000000000000000000000000000000000000
artifact artifact-release-pass.log "$sha" 0 "✅ **PASSED**" \
  "- ✅ verified — the release's own binary round-tripped **20** files (54.34 MB; direct, chunked) byte-identical through \`upload\`, \`verify\` and \`restore --all\` on real S3."
# The test passed, but with a binary that isn't the one -s names.
artifact artifact-release-pass.log "$other" 2 "❌ **FAILED**" \
  "- ❌ not verified — the test ran a binary with SHA-256 $sha, not the release's. See CI."
# CARGOSHIP_RELEASE_BINARY didn't reach the test, which built its own.
artifact artifact-built-pass.log "$sha" 2 "❌ **FAILED**" \
  "- ❌ not verified — the test ran a binary built from source, not the release's. See CI."
artifact artifact-release-mismatch.log "$sha" 2 "❌ **FAILED**" \
  "- ❌ not verified — TestReleaseBinaryRoundTrip FAIL. See CI."
# The package never ran.
artifact all-pass.log "$sha" 2 "❌ **FAILED**" \
  "- ❌ not verified — TestReleaseBinaryRoundTrip did not report a result. See CI."

# Without -a (the weekly canary), a built binary's round-trip is reported as
# that, and passes.
out=$(bash "$script" -i "$data/artifact-built-pass.log" -v v0.0.0-test -d 2026-01-01 2>&1) || {
  echo "FAIL artifact-built-pass.log without -a: exit $?, want 0"
  failed=1
}
want="- TestReleaseBinaryRoundTrip: **PASS**, with a binary built from this commit's source (direct, chunked). This run tested no release artifact."
if ! grep -qxF -- "$want" <<<"$out"; then
  echo "FAIL artifact-built-pass.log without -a: no line '$want'"
  failed=1
fi
if grep -qF '## Release artifact' <<<"$out"; then
  echo "FAIL artifact-built-pass.log without -a: a release-artifact section"
  failed=1
fi
# -a without -s is a usage error.
if bash "$script" -i "$data/all-pass.log" -v v0.0.0-test -d 2026-01-01 -a x.tar.gz >/dev/null 2>&1; then
  echo "FAIL -a without -s: exit 0, want 1"
  failed=1
fi

if [ "$failed" -ne 0 ]; then
  echo "verification-report.sh: some cases failed"
  exit 1
fi
echo "✅ verification-report.sh: all cases passed"
