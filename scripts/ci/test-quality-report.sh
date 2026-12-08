#!/usr/bin/env bash
# scripts/ci/test-quality-report.sh
#
# Tests scripts/quality-report.sh, which the pre-commit hook runs, against
# stub golangci-lint, go and gofmt commands, so each case is quick and each
# tool's outcome is the one the case names.
#
# #1947: the report linted twice, the second time to count the issues, and
# counted them with `grep -c ':' || echo 0`. Under pipefail a failed lint, or
# a match count of 0, printed two numbers, which broke the score arithmetic,
# and a lint that timed out was scored by the lines of its error. The count
# must come from one run's issue lines, or from the hook's own run
# (QUALITY_LINT_ISSUES), and a tool that can't run must fail the report by
# name (exit 2).
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/../quality-report.sh"
failed=0

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The stubs. Each records its runs in $STUB_DIR, and does what its STUB_
# variable says.
stubs="$work/bin"
mkdir -p "$stubs"
cat >"$stubs/golangci-lint" <<'EOF'
#!/bin/sh
echo "$*" >>"$STUB_DIR/lint-runs"
case "$STUB_LINT" in
clean) exit 0 ;;
issues)
  # golangci-lint 2.15's report: each issue, its source line and a caret,
  # then the stats block. One source line holds a ":=".
  echo 'level=warning msg="[runner] cargoship-test 1947: a warning on stderr"' >&2
  printf 'pkg/a.go:6:11: Error return value of `os.Remove` is not checked (errcheck)\n\tos.Remove("a")\n\t         ^\n'
  printf 'pkg/b.go:7:2: ineffectual assignment to err (ineffassign)\n\tf, err := os.Open("b")\n\t^\n'
  printf 'pkg/c.go:9:9: Error return value of `f.Close` is not checked (errcheck)\n\tf.Close()\n\t       ^\n'
  printf '3 issues:\n* errcheck: 2\n* ineffassign: 1\n'
  exit 1 ;;
unlisted) exit 1 ;;
timeout)
  # What golangci-lint 2.15 prints and exits with when --timeout runs out.
  echo 'level=error msg="Running error: context loading failed: failed to load packages: err: context deadline exceeded: stderr: "' >&2
  echo 'level=error msg="Timeout exceeded: try increasing it by passing --timeout option"' >&2
  exit 4 ;;
silent-timeout) exit 4 ;;
broken)
  echo 'level=error msg="cargoship-test 1947: the linter could not run"' >&2
  exit 3 ;;
esac
exit 9
EOF
cat >"$stubs/go" <<'EOF'
#!/bin/sh
case "$1" in
vet)
  echo vet >>"$STUB_DIR/vet-runs"
  case "$STUB_VET" in
  issues)
    printf '# example.com/pkg\npkg/a.go:1:1: cargoship-test 1947 one\npkg/b.go:2:1: cargoship-test 1947 two\n' >&2
    exit 1 ;;
  silent) exit 1 ;;
  esac
  exit 0 ;;
test) : >coverage.out ;;
tool)
  [ "$STUB_COVER" = broken ] && exit 1
  printf 'total:\t(statements)\t80.0%%\n' ;;
esac
exit 0
EOF
cat >"$stubs/gofmt" <<'EOF'
#!/bin/sh
case "$STUB_GOFMT" in
broken)
  echo './bad.go:3:1: expected declaration, found cargoship' >&2
  exit 2 ;;
esac
exit 0
EOF
chmod +x "$stubs/golangci-lint" "$stubs/go" "$stubs/gofmt"

dir=""

# check NAME WANT_EXIT LINT_RUNS VET_RUNS WANT_LINE [VAR=VALUE | !NOT]...:
# the report, run with each VAR=VALUE (every stub passes by default), exits
# WANT_EXIT, runs golangci-lint LINT_RUNS times and go vet VET_RUNS times,
# prints a line that contains WANT_LINE, prints no shell or bc error, and
# prints none of the NOTs.
check() {
  local name=$1 want_exit=$2 want_lint=$3 want_vet=$4 want_line=$5
  shift 5
  local vars=() nots=() arg
  for arg in "$@"; do
    case "$arg" in
    '!'*) nots+=("${arg#!}") ;;
    *) vars+=("$arg") ;;
    esac
  done
  dir="$work/$name"
  mkdir -p "$dir"
  : >"$dir/LICENSE"
  : >"$dir/a.go"
  : >"$dir/lint-runs"
  : >"$dir/vet-runs"
  local out rc=0 bad=0
  out=$(cd "$dir" && env -u QUALITY_LINT_ISSUES -u QUALITY_LINT_TIMEOUT PATH="$stubs:$PATH" STUB_DIR="$dir" \
    STUB_LINT=clean STUB_VET=clean STUB_GOFMT=clean STUB_COVER=clean QUALITY_THRESHOLD=0 ${vars[@]+"${vars[@]}"} "$script" 2>&1) || rc=$?
  local lint_runs vet_runs
  lint_runs=$(wc -l <"$dir/lint-runs" | tr -d ' ')
  vet_runs=$(wc -l <"$dir/vet-runs" | tr -d ' ')
  if [ "$rc" != "$want_exit" ]; then
    echo "FAIL $name: exit $rc, want $want_exit"
    bad=1
  fi
  if [ "$lint_runs" != "$want_lint" ]; then
    echo "FAIL $name: golangci-lint ran $lint_runs times, want $want_lint"
    bad=1
  fi
  if [ "$vet_runs" != "$want_vet" ]; then
    echo "FAIL $name: go vet ran $vet_runs times, want $want_vet"
    bad=1
  fi
  if ! grep -qF -- "$want_line" <<<"$out"; then
    echo "FAIL $name: no line with: $want_line"
    bad=1
  fi
  local shell_errors='syntax error|parse error|integer expression expected|too many arguments|invalid number|[(]standard_in[)]'
  if grep -qiE "$shell_errors" <<<"$out"; then
    echo "FAIL $name: a shell or bc error:"
    grep -iE "$shell_errors" <<<"$out" | sed 's/^/  /'
    bad=1
  fi
  local not
  for not in ${nots[@]+"${nots[@]}"}; do
    if grep -qF -- "$not" <<<"$out"; then
      echo "FAIL $name: printed: $not"
      bad=1
    fi
  done
  if [ "$bad" = 1 ]; then
    echo "  output of $name:"
    sed 's/^/    /' <<<"$out"
    failed=1
  fi
}

# lint_args WANT: the last case's one lint run had the arguments WANT.
lint_args() {
  local got
  got=$(cat "$dir/lint-runs")
  if [ "$got" != "$1" ]; then
    echo "FAIL $(basename "$dir"): golangci-lint ran with '$got', want '$1'"
    failed=1
  fi
}

# Linting, run by the report: by default with no timeout, as the hook's own
# lint runs.
check clean 0 1 1 "(0 issues)"
lint_args "run ./..."
check issues 0 1 1 "(3 issues)" "STUB_LINT=issues"
check unlisted 0 1 1 "(1 issues)" "STUB_LINT=unlisted"
check timeout 2 1 1 "golangci-lint timed out after 2m (exit 4)" "STUB_LINT=timeout" "QUALITY_LINT_TIMEOUT=2m" "!Linting "
lint_args "run --timeout=2m ./..."
check silent-timeout 2 1 1 "golangci-lint timed out" "STUB_LINT=silent-timeout" "!Linting "
check broken 2 1 1 "golangci-lint failed (exit 3)" "STUB_LINT=broken" "!Linting "

# The hook's own lint run: the report doesn't lint again.
check hook 0 0 1 "the pre-commit hook's golangci-lint run" "QUALITY_LINT_ISSUES=0" "STUB_LINT=timeout"
check hook-garbled 2 0 0 "QUALITY_LINT_ISSUES" "QUALITY_LINT_ISSUES=none" "!Linting "

# go vet: one run, and a failed one is never 0 issues.
check vet-count 0 1 1 "(2 issues)" "STUB_VET=issues"
check vet-silent 0 1 1 "(1 issues)" "STUB_VET=silent"

# gofmt: a file it can't parse ends the report by name.
check gofmt-broken 2 0 0 "bad.go" "STUB_GOFMT=broken" "!Go Format"

# Any other step that fails ends the report by its line, not silently.
check cover-broken 2 1 1 "failed (exit 1), so the report has no score" "STUB_COVER=broken" "!Test Coverage"

if [ "$failed" != 0 ]; then
  exit 1
fi
echo "quality-report.sh: every case passed"
