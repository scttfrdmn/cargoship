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
  # then the stats block. One source line holds a ":=". The warning on
  # stderr is as the linter prints one; it pins nothing.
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
    # A cold module cache's line first, which isn't an issue.
    printf 'go: downloading example.com/dep v1.0.0\n# example.com/pkg\n' >&2
    printf 'pkg/a.go:1:1: cargoship-test 1947 one\nvet: pkg/b.go:2:1: cargoship-test 1947 two\n' >&2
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
unformatted)
  # gofmt -l FILE...: each file it was given is unformatted.
  for f in "$@"; do
    case "$f" in -*) ;; *) echo "$f" ;; esac
  done
  exit 0 ;;
broken)
  echo './bad.go:3:1: expected declaration, found cargoship' >&2
  exit 2 ;;
esac
exit 0
EOF
# bc, but one that fails on the score's sum when STUB_BC=fail-sum, and on a
# percentage when STUB_BC=fail-percentage.
real_bc=$(command -v bc)
cat >"$stubs/bc" <<STUB
#!/bin/sh
in=\$(cat)
case "\$STUB_BC:\$in" in
"fail-sum:"*" + "* | "fail-percentage:scale=1; "*" * 100 / "*)
  echo 'cargoship-test 1947: bc failed' >&2
  exit 1 ;;
esac
printf '%s\\n' "\$in" | "$real_bc" "\$@"
STUB
chmod +x "$stubs/golangci-lint" "$stubs/go" "$stubs/gofmt" "$stubs/bc"

dir=""

# check NAME WANT_EXIT LINT_RUNS VET_RUNS WANT_LINE [VAR=VALUE | +ALSO | !NOT]...:
# the report, run with each VAR=VALUE (every stub passes by default) in a git
# checkout that tracks a.go and not other/b.go, exits WANT_EXIT, runs golangci-lint LINT_RUNS
# times and go vet VET_RUNS times, prints a line that contains WANT_LINE and
# each ALSO, prints no shell or bc error and none of the NOTs, and, with no
# score (exit 2), leaves no JSON report.
check() {
  local name=$1 want_exit=$2 want_lint=$3 want_vet=$4 want_line=$5
  shift 5
  local vars=() alsos=() nots=() arg
  for arg in "$@"; do
    case "$arg" in
    '!'*) nots+=("${arg#!}") ;;
    '+'*) alsos+=("${arg#+}") ;;
    *) vars+=("$arg") ;;
    esac
  done
  dir="$work/$name"
  mkdir -p "$dir"
  : >"$dir/LICENSE"
  : >"$dir/a.go"
  # A .go file git doesn't track, as in another checkout below this one.
  mkdir -p "$dir/other"
  : >"$dir/other/b.go"
  : >"$dir/lint-runs"
  : >"$dir/vet-runs"
  # Git's own environment, as a hook sets it, must not reach this checkout.
  env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE git init -q "$dir"
  env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE git -C "$dir" add a.go
  local out rc=0 bad=0
  out=$(cd "$dir" && env -u QUALITY_LINT_ISSUES -u QUALITY_LINT_TIMEOUT -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE \
    PATH="$stubs:$PATH" STUB_DIR="$dir" STUB_LINT=clean STUB_VET=clean STUB_GOFMT=clean STUB_COVER=clean STUB_BC=clean \
    QUALITY_THRESHOLD=0 ${vars[@]+"${vars[@]}"} "$script" 2>&1) || rc=$?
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
  local want
  for want in "$want_line" ${alsos[@]+"${alsos[@]}"}; do
    if ! grep -qF -- "$want" <<<"$out"; then
      echo "FAIL $name: no line with: $want"
      bad=1
    fi
  done
  if [ "$rc" = 2 ] && ls "$dir"/reports/*.json >/dev/null 2>&1; then
    echo "FAIL $name: a run with no score left its JSON report"
    bad=1
  fi
  local shell_errors='syntax error|parse error|integer expression expected|too many arguments|invalid number|[(]standard_in[)]'
  if grep -qiE "$shell_errors" <<<"$out"; then
    echo "FAIL $name: a shell or bc error:"
    grep -iE "$shell_errors" <<<"$out" | while IFS= read -r line; do printf '  %s\n' "$line"; done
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
    while IFS= read -r line; do printf '    %s\n' "$line"; done <<<"$out"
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
# A lint that can't finish says so, and gives the linter's own words.
check timeout 2 1 1 "golangci-lint timed out after 2m (exit 4)" "STUB_LINT=timeout" "QUALITY_LINT_TIMEOUT=2m" \
  "+Timeout exceeded: try increasing it by passing --timeout option" "!Linting "
lint_args "run --timeout=2m ./..."
check silent-timeout 2 1 1 "golangci-lint timed out" "STUB_LINT=silent-timeout" "!Linting "
check broken 2 1 1 "golangci-lint failed (exit 3)" "STUB_LINT=broken" "+cargoship-test 1947: the linter could not run" \
  "!Linting "

# A supplied lint count, as the hook supplies its own run's: the report
# doesn't lint again.
check hook 0 0 1 "Using the supplied golangci-lint count, QUALITY_LINT_ISSUES=0" "QUALITY_LINT_ISSUES=0" \
  "STUB_LINT=timeout"
check hook-garbled 2 0 0 "QUALITY_LINT_ISSUES" "QUALITY_LINT_ISSUES=none" "!Linting "

# go vet: one run, and a failed one is never 0 issues.
check vet-count 0 1 1 "(2 issues)" "STUB_VET=issues"
check vet-silent 0 1 1 "(1 issues)" "STUB_VET=silent"

# gofmt: on the files git tracks, and a file it can't parse ends the report
# by name, with gofmt's own status.
check gofmt-count 0 1 1 "(1 issues)" "STUB_GOFMT=unformatted"
check gofmt-broken 2 0 0 "gofmt failed (exit 2)" "STUB_GOFMT=broken" "+bad.go" "!Go Format"

# Any other step that fails ends the report with no score, not silently:
# one of its own lines, by its line; one in a function, by the exit trap.
check cover-broken 2 1 1 "failed (exit 1), so the report has no score" "STUB_COVER=broken" "!Test Coverage"
check bc-sum 2 0 0 "a step failed (exit 1), so the report has no score" "STUB_BC=fail-sum" "!Go Vet"
# display_metric's percentage, which a `local x=$(...)` hid: bash 3.2 then
# printed the metric at 0.0%, and bash 5's printf failed on it.
check bc-percentage 2 0 0 "a step failed (exit 1), so the report has no score" "STUB_BC=fail-percentage" \
  "!Go Format" "!invalid number"

# A score below the threshold is still exit 1, past the exit trap, with no
# word of a failed step.
check below 1 1 1 "Quality score below threshold (100%)" "QUALITY_THRESHOLD=100" "!a step failed"

if [ "$failed" != 0 ]; then
  exit 1
fi
echo "quality-report.sh: every case passed"
