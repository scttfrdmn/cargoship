#!/usr/bin/env bash
#
# complexity-ratchet.sh — the complexity ratchet (#3114).
#
# .golangci.yml sets the thresholds for non-test code: gocognit 30, nestif 5,
# and funlen 100 lines or 60 statements. When the ratchet began, the functions
# in .complexity-baseline were over them. This script keeps those from growing
# and refuses new ones:
#
#   1. No //nolint that silences gocognit, nestif or funlen, in any form
#      golangci-lint honours (a bare //nolint, //nolint:all, "//nolint: funlen",
#      "//nolint:errcheck, GOCOGNIT"): it would hide a function from steps 2
#      and 3.
#   2. New and changed code: golangci-lint runs gocognit, nestif and funlen and
#      keeps the findings on the lines this change touches (--new-from-rev at
#      the merge base). Code that already existed is grandfathered.
#   3. No growth: gocognit and funlen report a function at its func line, and
#      nestif an if at its if line. An edit inside an existing function, or an
#      if nested inside an existing if, never touches those lines, so step 2
#      alone lets the biggest functions grow. golangci-lint measures the whole
#      tree, and complexityratchet compares each function over a threshold
#      with .complexity-baseline: its cognitive complexity, its highest nestif
#      complexity, its lines and its statements. None may grow, and no
#      function may join it.
#
# Steps 2 and 3 run once for each build configuration below: linux/amd64,
# darwin/arm64 and windows/amd64, each with no build tags and with every
# custom tag (integration, e2e, and any other tag a non-test file's
# //go:build names), so a function in a _windows.go file or an e2e-tagged file
# is checked too. complexityratchet takes each function's highest numbers over
# the configurations. CGO_ENABLED=0 throughout, so the result is the same on
# every machine.
#
# Usage:
#   complexity-ratchet.sh [--check]    All three steps (default).
#   complexity-ratchet.sh --update     Steps 1 and 3, lowering .complexity-baseline
#                                      to today's numbers and dropping the functions
#                                      now within the thresholds. It never adds a
#                                      function or raises a number.
#   complexity-ratchet.sh --init       Steps 1 and 3, writing a first .complexity-baseline
#                                      from today's numbers. It refuses if one exists.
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
# The linters the ratchet runs. .golangci.yml sets their thresholds but doesn't
# enable them, so a plain golangci-lint run (CI's Lint job and the pre-commit
# hook) runs only the rest.
RATCHET_LINTERS="gocognit,nestif,funlen"
PLATFORMS=(linux/amd64 darwin/arm64 windows/amd64)
# The non-test files the ratchet measures: what its linters check.
GO_FILES=(-- '*.go' ':(exclude)*_test.go' ':(exclude)**/testdata/**')

MODE="check"
BASE_REV=""
while [ $# -gt 0 ]; do
  case "$1" in
    --check) MODE="check" ;;
    --update) MODE="update" ;;
    --init) MODE="init" ;;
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

tmp="$(mktemp -d -t cargoship-complexity.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT

# grep_files runs git grep over the working tree, untracked files included,
# and treats no match as no output. Any other failure is exit 2.
grep_files() {
  local rc=0
  git grep --untracked "$@" || rc=$?
  if [ "$rc" -gt 1 ]; then
    echo "complexity-ratchet: git grep failed (exit $rc)" >&2
    exit 2
  fi
}

# With CGO_ENABLED=0 a cgo file would go unmeasured, unseen.
cgo="$(grep_files -l '^import "C"' "${GO_FILES[@]}")"
if [ -n "$cgo" ]; then
  echo "complexity-ratchet: these files use cgo, which the ratchet measures with CGO_ENABLED=0 and so can't see:" >&2
  echo "$cgo" >&2
  exit 2
fi

# The custom build tags: integration and e2e, and every name a non-test
# file's //go:build line holds that isn't an OS, an architecture, a Go
# version, or one of Go's own tags. ignore is left out: it marks files that
# are never built.
known=" $(go tool dist list | tr '/' '\n' | sort -u | tr '\n' ' ') unix cgo gc gccgo ignore "
tags="integration,e2e"
grep_files -h '^//go:build' "${GO_FILES[@]}" >"$tmp/build-lines"
for tag in $(sed 's#^//go:build##' "$tmp/build-lines" | tr -c '[:alnum:]_.\n' '\n' | sort -u); do
  case "$tag" in go1.*) continue ;; esac
  case "$known ${tags//,/ } " in *" $tag "*) continue ;; esac
  tags="$tags,$tag"
done

# Step 1. golangci-lint reads "nolint" case-sensitively, but its linter list
# case-insensitively, so this lists every file that mentions nolint in any
# case, and complexityratchet parses their comments the way golangci-lint
# does.
grep_files -l -i nolint "${GO_FILES[@]}" >"$tmp/nolint.list"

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

base=""
if [ "$MODE" = "check" ]; then
  if ! base="$(resolve_base)"; then
    echo "complexity-ratchet: no merge base with ${BASE_REV:-main or origin/main}; pass --base REV" >&2
    exit 2
  fi
  stat="$(git diff --shortstat "$base" -- '*.go' || true)"
  echo "New and changed code: what differs from ${base:0:12} (${stat# }${stat:+, }plus untracked files)"
fi

# lint runs the ratchet's linters for one configuration and writes their
# findings to a JSON report. Its arguments are the report, then golangci-lint's.
lint() {
  local report="$1" rc=0
  shift
  golangci-lint run --allow-serial-runners --enable-only="$RATCHET_LINTERS" --tests=false \
    --issues-exit-code=0 --show-stats=false --output.json.path="$report" "$@" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "complexity-ratchet: golangci-lint failed (exit $rc) on $report" >&2
    exit 2
  fi
}

# Steps 2 and 3, for each configuration.
args=(-baseline "$BASELINE_FILE" -config .golangci.yml -nolint "$tmp/nolint.list")
echo "Measuring ${PLATFORMS[*]}, each with no build tags and with $tags"
for platform in "${PLATFORMS[@]}"; do
  for tagset in "" "$tags"; do
    name="${platform/\//-}${tagset:+-tagged}"
    flags=()
    if [ -n "$tagset" ]; then flags=(--build-tags="$tagset"); fi
    export GOOS="${platform%/*}" GOARCH="${platform#*/}" CGO_ENABLED=0
    if [ -n "$base" ]; then
      lint "$tmp/new-$name.json" ${flags[@]+"${flags[@]}"} --new-from-rev="$base"
      args+=(-new "$tmp/new-$name.json")
    fi
    lint "$tmp/all-$name.json" ${flags[@]+"${flags[@]}"}
    args+=(-lint "$tmp/all-$name.json")
  done
done
unset GOOS GOARCH CGO_ENABLED

if ! go build -o "$tmp/complexityratchet" ./scripts/ci/complexityratchet; then
  echo "complexity-ratchet: can't build scripts/ci/complexityratchet" >&2
  exit 2
fi
case "$MODE" in
  update) args+=(-update) ;;
  init) args+=(-init) ;;
esac
rc=0
"$tmp/complexityratchet" "${args[@]}" || rc=$?
case "$rc" in
  0|1) exit "$rc" ;;
  *) exit 2 ;;
esac
