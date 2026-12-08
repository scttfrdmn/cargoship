#!/usr/bin/env bash
# scripts/ci/test-quality-report.sh
#
# Tests scripts/quality-report.sh, which the pre-commit hook runs, against
# stub golangci-lint, go and gofmt commands, so each case is quick and its
# linter's outcome is the one the case names.
#
# #1947: the report linted twice, the second time to count the issues, and
# counted them with `grep -c ':' || echo 0`. Under pipefail a failed lint, or
# a match count of 0, printed two numbers, which broke the score arithmetic,
# and a lint that timed out was scored by the lines of its error. The count
# must come from one run, and a timeout must fail the report by name.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/../quality-report.sh"
failed=0

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The stubs. golangci-lint does what STUB_LINT says and records each run;
# go and gofmt pass, except go vet, which does what STUB_VET says.
stubs="$work/bin"
mkdir -p "$stubs"
cat >"$stubs/golangci-lint" <<'EOF'
#!/bin/sh
echo run >>"$STUB_RUNS"
case "$STUB_LINT" in
clean) exit 0 ;;
issues)
  printf 'a.go:1:1: cargoship-test 1947 one (errcheck)\nb.go:2:1: cargoship-test 1947 two (errcheck)\n'
  printf 'c.go:3:1: cargoship-test 1947 three (errcheck)\n'
  exit 1 ;;
timeout)
  # What golangci-lint 2.x prints and exits with when --timeout runs out.
  echo 'level=error msg="Running error: context loading failed: failed to load packages: err: context deadline exceeded: stderr: "' >&2
  echo 'level=error msg="Timeout exceeded: try increasing it by passing --timeout option"' >&2
  exit 4 ;;
silent-timeout) exit 4 ;;
unlisted) exit 1 ;;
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
  [ "$STUB_VET" = issues ] || exit 0
  printf 'vet: a.go:1:1: cargoship-test 1947 one\nvet: b.go:2:1: cargoship-test 1947 two\n' >&2
  exit 1 ;;
test) : >coverage.out ;;
tool) printf 'total:\t(statements)\t80.0%%\n' ;;
esac
exit 0
EOF
printf '#!/bin/sh\nexit 0\n' >"$stubs/gofmt"
chmod +x "$stubs/golangci-lint" "$stubs/go" "$stubs/gofmt"

# check NAME LINT VET WANT_EXIT WANT_LINE [NOT...]: the report, with the
# linter and go vet doing LINT and VET, exits WANT_EXIT, runs the linter
# once, prints a line that contains WANT_LINE, prints no shell or bc error,
# and prints none of NOT.
check() {
  local name=$1 lint=$2 vet=$3 want_exit=$4 want_line=$5
  shift 5
  local dir="$work/$name" out rc=0 runs bad=0
  mkdir -p "$dir"
  : >"$dir/LICENSE"
  : >"$dir/runs"
  out=$(cd "$dir" && PATH="$stubs:$PATH" STUB_LINT=$lint STUB_VET=$vet STUB_RUNS="$dir/runs" \
    QUALITY_THRESHOLD=0 "$script" 2>&1) || rc=$?
  runs=$(wc -l <"$dir/runs" | tr -d ' ')
  if [ "$rc" != "$want_exit" ]; then
    echo "FAIL $name: exit $rc, want $want_exit"
    bad=1
  fi
  if [ "$runs" != 1 ]; then
    echo "FAIL $name: golangci-lint ran $runs times, want 1"
    bad=1
  fi
  if ! grep -qF -- "$want_line" <<<"$out"; then
    echo "FAIL $name: no line with: $want_line"
    bad=1
  fi
  local shell_errors='syntax error|parse error|integer expression expected|too many arguments|[(]standard_in[)]'
  if grep -qiE "$shell_errors" <<<"$out"; then
    echo "FAIL $name: a shell or bc error:"
    grep -iE "$shell_errors" <<<"$out" | sed 's/^/  /'
    bad=1
  fi
  local not
  for not in "$@"; do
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

check clean clean clean 0 "(0 issues)"
check issues issues clean 0 "(3 issues)"
check unlisted unlisted clean 0 "(1 issues)"
check timeout timeout clean 1 "golangci-lint timed out" "Linting "
check silent-timeout silent-timeout clean 1 "golangci-lint timed out" "Linting "
check broken broken clean 1 "golangci-lint failed (exit 3)" "Linting "
check vet-count clean issues 0 "(2 issues)"

if [ "$failed" != 0 ]; then
  exit 1
fi
echo "quality-report.sh: every case passed"
