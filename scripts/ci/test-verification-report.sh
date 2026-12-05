#!/usr/bin/env bash
# scripts/ci/test-verification-report.sh
#
# Tests scripts/ci/verification-report.sh against recorded `go test -v` logs in
# scripts/ci/testdata/verification-report/. Each case checks the report's
# headline, its exit code, and its "Byte-identity failures" cell.
#
# #1594: that cell came from the run's overall status, so a release whose
# round-trip passed but some unrelated suite failed (v0.51.0) published
# "Byte-identity failures: >=1". The cell must come from the round-trip
# invariant test's own result.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/verification-report.sh"
data="$here/testdata/verification-report"
failed=0

# check LOG WANT_EXIT WANT_HEADLINE WANT_CELL
check() {
  local log=$1 want_exit=$2 want_headline=$3 want_cell=$4
  local out rc=0 cell
  out=$(bash "$script" -i "$data/$log" -v v0.0.0-test -d 2026-01-01 2>&1) || rc=$?
  if [ "$rc" -ne "$want_exit" ]; then
    echo "FAIL $log: exit $rc, want $want_exit"
    failed=1
  fi
  if ! grep -qxF -- "$want_headline" <<<"$out"; then
    echo "FAIL $log: no headline line '$want_headline'"
    failed=1
  fi
  cell=$(grep -F -- '| Byte-identity failures |' <<<"$out" || true)
  if [ "$cell" != "| Byte-identity failures | $want_cell |" ]; then
    echo "FAIL $log: byte-identity row"
    echo "  got:  $cell"
    echo "  want: | Byte-identity failures | $want_cell |"
    failed=1
  fi
}

check all-pass.log 0 "✅ **PASSED**" "**0**"
# The v0.51.0 case: another suite's failure says nothing about byte identity.
check roundtrip-pass-other-suite-fail.log 2 "❌ **FAILED**" "**0**"
check roundtrip-byte-mismatch.log 2 "❌ **FAILED**" "**2** (the round-trip test failed, see CI)"
check roundtrip-fail-before-compare.log 2 "❌ **FAILED**" "**see CI** (the round-trip test failed)"
check roundtrip-missing.log 2 "❌ **FAILED**" "**unknown, see CI** (the round-trip test's result is not in the log)"

if [ "$failed" -ne 0 ]; then
  echo "verification-report.sh: some cases failed"
  exit 1
fi
echo "✅ verification-report.sh: all cases passed"
