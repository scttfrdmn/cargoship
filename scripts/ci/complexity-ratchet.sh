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
#      the merge base). Code that already existed is grandfathered. In a
#      function the baseline holds, step 3 judges a nestif finding, and a
#      gocognit or funlen finding at the func line when the function is within
#      its numbers there (a renamed one, say). Any other finding fails.
#   3. No growth: gocognit and funlen report a function at its func line, and
#      nestif an if chain at its first if. An edit inside an existing
#      function, or an if nested inside an existing one, never touches those
#      lines, so step 2 alone lets the biggest functions grow. golangci-lint
#      measures the whole tree, and complexityratchet compares each function
#      over a threshold with .complexity-baseline: its cognitive complexity,
#      its nestif total (the sum over all its if chains: the ratchet's runs
#      set nestif's min-complexity to 1, and the threshold of 5 judges the
#      deepest chain), its lines and its statements. None may grow, and no
#      function may join it.
#
# golangci-lint runs with a config complexityratchet writes: .golangci.yml's
# thresholds and nothing else from it, so none of its exclusions can hide a
# function. It excludes test files, and generated files only by the standard
# "// Code generated ... DO NOT EDIT." header.
#
# Steps 2 and 3 run once for each build configuration: the root module for
# linux/amd64, darwin/arm64, windows/amd64 and freebsd/amd64, and for
# linux/amd64 with every custom tag (integration, e2e, and any other tag a
# non-test file's //go:build names); each nested module for linux/amd64.
# Every go and golangci-lint run has the same environment: CGO_ENABLED=0,
# GOFLAGS, GOEXPERIMENT and GOWORK off, GOTOOLCHAIN=local. So the result is
# the same on every machine. The baseline keys a function by its
# declaration, file and name.
#
# Before trusting the reports, complexityratchet checks, with go list's word
# for what each configuration builds, that some configuration builds every
# non-test Go file, that none is generated, and that go list reports no
# package error. A file that fails that is exit 2, unless
# .complexity-unmeasured lists it with the reason.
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
# Exit codes: 0 = ok, 1 = a finding or a function grew, 2 = usage or tool
# error, or a file the ratchet can't measure.
set -euo pipefail

# pwd -P: the physical path. Run from a directory reached through a symlink,
# golangci-lint's --new-from-rev matches none of the changed lines, and so
# reports nothing at all: the new-code check would pass everything.
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
cd "$REPO_ROOT"

# Each go and golangci-lint run below builds what CI's does, whatever the
# caller's environment says. The loop sets GOOS and GOARCH for each
# configuration; unset, they are the host's, which the program is built for.
export GOFLAGS='' GOEXPERIMENT='' GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0
unset GOOS GOARCH
# core.quotePath=false for every git command, golangci-lint's included.
# Otherwise git quotes a name that isn't plain ASCII ("caf\303\251.go") in
# its diff and its list of untracked files, and --new-from-rev skips the
# file. This adds to the caller's GIT_CONFIG_* settings, not replacing them.
gc="${GIT_CONFIG_COUNT:-0}"
export "GIT_CONFIG_KEY_$gc=core.quotePath" "GIT_CONFIG_VALUE_$gc=false" GIT_CONFIG_COUNT=$((gc + 1))

BASELINE_FILE=".complexity-baseline"
ALLOWLIST_FILE=".complexity-unmeasured"
# The root module's platforms. Each nested module is measured for the first.
PLATFORMS=(linux/amd64 darwin/arm64 windows/amd64 freebsd/amd64)
# The non-test files the ratchet measures: what its linters check. Without
# glob magic, "**/testdata/**" needs a slash before testdata, and so misses a
# testdata directory at the root.
GO_FILES=(-- '*.go' ':(exclude)*_test.go' ':(exclude,glob)**/testdata/**')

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
  echo "complexity-ratchet: golangci-lint is not on PATH (CI uses v2.16.0)" >&2
  exit 2
fi
version="$(golangci-lint version --short 2>/dev/null || true)"
case "$version" in
  2.*|v2.*) ;;
  *)
    echo "complexity-ratchet: golangci-lint ${version:-of unknown version} can't read a version 2 config (CI uses v2.16.0)" >&2
    exit 2
    ;;
esac

tmp="$(mktemp -d -t cargoship-complexity.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT

if ! go build -o "$tmp/complexityratchet" ./scripts/ci/complexityratchet; then
  echo "complexity-ratchet: can't build scripts/ci/complexityratchet" >&2
  exit 2
fi
"$tmp/complexityratchet" -write-config "$tmp/golangci.yml" -config .golangci.yml

# git_files lists the working tree's files that match a pathspec, untracked
# ones included and deleted ones left out. -z: otherwise git quotes a name
# that isn't plain ASCII ("caf\303\251.go"), and the name matches no file.
git_files() {
  local f
  git ls-files -z --cached --others --exclude-standard "$@" | tr '\0' '\n' | sort -u | while IFS= read -r f; do
    if [ -f "$f" ]; then printf '%s\n' "$f"; fi
  done
}

# grep_files runs git grep over the working tree, untracked files included,
# and treats no match as no output. Any other failure is exit 2. It passes
# -z for the same reason as git_files: the names -l lists come unquoted.
grep_files() {
  local rc=0
  git grep --untracked -z "$@" | tr '\0' '\n' || rc=$?
  if [ "$rc" -gt 1 ]; then
    echo "complexity-ratchet: git grep failed (exit $rc)" >&2
    exit 2
  fi
}

git_files "${GO_FILES[@]}" >"$tmp/sources.list"
# The nested modules: each go.mod's directory but the root's.
git_files -- ':(glob)**/go.mod' ':(exclude,glob)**/testdata/**' | sed -n 's#/go\.mod$##p' >"$tmp/modules.list"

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

# The configurations, as "DIR PLATFORM [TAGS]".
configs=()
for platform in "${PLATFORMS[@]}"; do configs+=(". $platform"); done
configs+=(". ${PLATFORMS[0]} $tags")
while IFS= read -r dir; do configs+=("$dir ${PLATFORMS[0]}"); done <"$tmp/modules.list"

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

# lint runs the ratchet's linters in one module for one configuration, and
# writes their findings, with paths from the repository root, to a JSON
# report. Its arguments are the module's directory, the report, then
# golangci-lint's.
lint() {
  local dir="$1" report="$2" rc=0
  shift 2
  local prefix=()
  if [ "$dir" != . ]; then prefix=(--path-prefix="$dir"); fi
  (cd "$dir" && golangci-lint run --config "$tmp/golangci.yml" --allow-serial-runners \
    --issues-exit-code=0 --show-stats=false --output.json.path="$report" \
    ${prefix[@]+"${prefix[@]}"} "$@") || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "complexity-ratchet: golangci-lint failed (exit $rc) in $dir for $report" >&2
    exit 2
  fi
}

# built writes what the go command builds in one module for one
# configuration: each non-test file, and each package error, a line. Its
# arguments are the module's directory, the list, then go list's.
BUILT_TEMPLATE='{{if .Error}}error {{.ImportPath}} {{printf "%q" .Error.Err}}
{{end}}{{range .GoFiles}}{{$.Dir}}/{{.}}
{{end}}{{range .CgoFiles}}{{$.Dir}}/{{.}}
{{end}}'
built() {
  local dir="$1" list="$2" rc=0
  shift 2
  (cd "$dir" && go list -e -f "$BUILT_TEMPLATE" "$@" ./... >"$list") || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "complexity-ratchet: go list failed (exit $rc) in $dir" >&2
    exit 2
  fi
}

# Steps 2 and 3, for each configuration.
args=(-baseline "$BASELINE_FILE" -allowlist "$ALLOWLIST_FILE" -config .golangci.yml
  -sources "$tmp/sources.list" -nolint "$tmp/nolint.list")
echo "Measuring ${#configs[@]} configurations: ${PLATFORMS[*]}; ${PLATFORMS[0]} with $tags; and $(wc -l <"$tmp/modules.list" | tr -d ' ') nested modules"
n=0
for c in "${configs[@]}"; do
  read -r dir platform tagset <<<"$c"
  n=$((n + 1))
  flags=() goflags=()
  if [ -n "$tagset" ]; then flags=(--build-tags="$tagset") goflags=(-tags="$tagset"); fi
  export GOOS="${platform%/*}" GOARCH="${platform#*/}"
  built "$dir" "$tmp/built-$n.list" ${goflags[@]+"${goflags[@]}"}
  if [ -n "$base" ]; then
    lint "$dir" "$tmp/new-$n.json" ${flags[@]+"${flags[@]}"} --new-from-rev="$base"
    args+=(-new "$tmp/new-$n.json")
  fi
  lint "$dir" "$tmp/all-$n.json" ${flags[@]+"${flags[@]}"}
  args+=(-lint "$tmp/all-$n.json" -built "$tmp/built-$n.list")
done
unset GOOS GOARCH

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
