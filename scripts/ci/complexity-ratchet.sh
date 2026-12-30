#!/usr/bin/env bash
#
# complexity-ratchet.sh — the complexity ratchet (#3114).
#
# .golangci.yml sets the thresholds for non-test code: gocognit 30, nestif 5,
# and funlen 100 lines or 60 statements. When the ratchet began, 182 functions
# were over them. This script keeps those from growing and refuses new ones:
#
#   1. No //nolint for gocognit, nestif or funlen, and no bare //nolint, which
#      silences them too: either would hide a function from steps 2 and 3.
#   2. New and changed code: golangci-lint runs gocognit, nestif and funlen and
#      keeps the findings on the lines this change touches (--new-from-rev at
#      the merge base). Code that already existed is grandfathered.
#   3. No growth: gocognit and funlen report a function at its func line, and
#      an edit inside an existing function never touches that line, so step 2
#      alone lets the biggest functions grow. golangci-lint measures the whole
#      tree, and complexityratchet compares each function over a threshold
#      with .complexity-baseline: none may grow, and none may join it.
#
# Step 3 measures the linux/amd64 build, which is what CI lints, so the result
# is the same on every machine.
#
# Usage:
#   complexity-ratchet.sh [--check]    All three steps (default).
#   complexity-ratchet.sh --update     Steps 1 and 3, lowering .complexity-baseline
#                                      to today's numbers and dropping the functions
#                                      now within the thresholds. It never adds a
#                                      function or raises a number.
#   complexity-ratchet.sh --base REV   Step 2 compares with merge-base(HEAD, REV).
#                                      The default is the newer of the merge bases
#                                      with main and origin/main, since a worktree's
#                                      main can lag origin/main.
#
# Exit codes: 0 = ok, 1 = a finding or a function grew, 2 = usage or tool error.
set -euo pipefail

# pwd -P: the physical path. Run from a directory reached through a symlink,
# golangci-lint's --new-from-rev matches none of the changed lines, and so
# reports nothing at all: the new-code check would pass everything.
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
cd "$REPO_ROOT"

BASELINE_FILE=".complexity-baseline"
# The linters the ratchet runs. The whole-tree lint (CI's Lint job and the
# pre-commit hook) runs the rest of .golangci.yml's linters with
# --disable=gocognit,nestif,funlen.
RATCHET_LINTERS="gocognit,nestif,funlen"

MODE="check"
BASE_REV=""
while [ $# -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --update) MODE="update" ;;
    --base)
      BASE_REV="${2:-}"
      if [ -z "$BASE_REV" ]; then echo "--base needs a revision" >&2; exit 2; fi
      shift
      ;;
    -h|--help) sed -n '3,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
  shift
done

if ! command -v golangci-lint >/dev/null 2>&1; then
  echo "complexity-ratchet: golangci-lint is not on PATH (CI uses v2.15.0)" >&2
  exit 2
fi
version="$(golangci-lint version --short 2>/dev/null || true)"
case "$version" in
  2.*|v2.*) ;;
  *)
    echo "complexity-ratchet: golangci-lint ${version:-of unknown version} can't read .golangci.yml's version 2 schema (CI uses v2.15.0)" >&2
    exit 2
    ;;
esac

fail=0

# Step 1. A directive golangci-lint honours is //nolint with no space; this
# also matches "// nolint", which is harmless to refuse.
nolint="$(git grep --untracked -nE '//[[:space:]]*nolint([[:space:]]|$|:all([^[:alnum:]]|$)|:[^[:space:]]*(gocognit|nestif|funlen))' \
  -- '*.go' ':(exclude)*_test.go' ':(exclude)**/testdata/**' || true)"
if [ -n "$nolint" ]; then
  echo "FAIL: a //nolint that silences gocognit, nestif or funlen hides the function from the ratchet:" >&2
  echo "$nolint" >&2
  fail=1
fi

# Step 2.
resolve_base() {
  if [ -n "$BASE_REV" ]; then
    git merge-base HEAD "$BASE_REV"
    return
  fi
  local best="" ref mb
  for ref in main origin/main; do
    git rev-parse -q --verify "$ref^{commit}" >/dev/null || continue
    mb="$(git merge-base HEAD "$ref")" || continue
    if [ -z "$best" ] || git merge-base --is-ancestor "$best" "$mb"; then
      best="$mb"
    fi
  done
  [ -n "$best" ] && echo "$best"
}

if [ "$MODE" = "check" ]; then
  if ! base="$(resolve_base)"; then
    echo "complexity-ratchet: no merge base with ${BASE_REV:-main or origin/main}; pass --base REV" >&2
    exit 2
  fi
  stat="$(git diff --shortstat "$base" -- '*.go' || true)"
  echo "New and changed code: what differs from ${base:0:12} (${stat# }${stat:+, }plus untracked files)"
  rc=0
  golangci-lint run --allow-serial-runners --enable-only="$RATCHET_LINTERS" \
    --new-from-merge-base= --new-from-rev="$base" || rc=$?
  case "$rc" in
    0) ;;
    1) echo "FAIL: new or changed code is over a threshold (above). Split it before it lands." >&2; fail=1 ;;
    *) echo "complexity-ratchet: golangci-lint failed (exit $rc)" >&2; exit 2 ;;
  esac
fi

# Step 3.
tmp="$(mktemp -d -t cargoship-complexity.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT
rc=0
GOOS=linux GOARCH=amd64 golangci-lint run --allow-serial-runners --enable-only=gocognit,funlen \
  --new-from-merge-base= --issues-exit-code=0 --show-stats=false \
  --output.json.path="$tmp/report.json" || rc=$?
if [ "$rc" -ne 0 ]; then
  echo "complexity-ratchet: golangci-lint failed to measure the tree (exit $rc)" >&2
  exit 2
fi
if ! go build -o "$tmp/complexityratchet" ./scripts/ci/complexityratchet; then
  echo "complexity-ratchet: can't build scripts/ci/complexityratchet" >&2
  exit 2
fi
args=(-lint "$tmp/report.json" -baseline "$BASELINE_FILE" -config .golangci.yml)
if [ "$MODE" = "update" ]; then args+=(-update); fi
rc=0
"$tmp/complexityratchet" "${args[@]}" || rc=$?
case "$rc" in
  0) ;;
  1) fail=1 ;;
  *) exit 2 ;;
esac

exit "$fail"
