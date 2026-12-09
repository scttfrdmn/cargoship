#!/usr/bin/env bash
# Split a package's tests into shards for the integration jobs, and prove that
# the shards run every test.
#
# Why this exists (#1862): under -race, cmd/cargoship/cmd's integration suite
# ran past go test's 25m timeout (1501 s at 82408a7a). It wasn't hung: the
# package had just grown longer than the limit, so the job stopped giving race
# coverage for cmd. Raising the limit again would only defer the next timeout,
# so the job runs the package in shards, one runner each. #2098: without
# -race the package reached 860 s of the integration job's 15m, so that job
# shards it too. The script takes no flag of its own: each job passes its own,
# -race or not, to go test.
#
# A test's shard is a hash of its name. So a new test lands in a shard without
# anyone listing it, and adding one doesn't move the others. Each shard runs
# its tests with `-run '^(A|B|…)$'`. `check` proves that those patterns, as go
# test itself matches them, select every test of the package exactly once. A
# pattern that missed one would skip it silently.
#
# Usage:
#   scripts/ci/race-shards.sh run <shard> <shards> <pkg> [go test flags...]
#       Run shard <shard> (1 to <shards>) of <pkg>'s tests with the flags.
#   scripts/ci/race-shards.sh check <shards> <pkg> [go test flags...]
#       Exit 1 unless the shards' patterns select every test, fuzz test and
#       example of <pkg> exactly once, and no shard is empty.
#   scripts/ci/race-shards.sh entry <label> <index> <shards>
#       Exit 1 unless a matrix entry at <index> (strategy.job-index, from 0)
#       of <shards> (strategy.job-total) is labelled shard <index> + 1, so a
#       matrix that lists its shards as 1 to <shards>, in order, runs each.
#
# Listing and running take the same flags, so -tags gives both the same test
# list, and with -race the run reuses the listing's build.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT" || exit 1

usage() {
  sed -n '/^# Usage:/,/^#$/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

# names prints, one per line, the tests, fuzz tests and examples of pkg whose
# names match pattern, as `go test -list` matches them. Benchmarks aren't
# printed: they don't run without -bench. It fails when go test does, as on a
# build failure.
names() {
  local pkg=$1 pattern=$2
  shift 2
  local out
  out=$(go test "$@" -list "$pattern" "$pkg") || return 1
  printf '%s\n' "$out" | awk '/^(Test|Fuzz|Example)/'
}

# assign prints "<shard> <name>" for each name on stdin, with shard 1 to n from
# a hash of the name. Every value stays below 2^53, so the arithmetic is exact
# in mawk, gawk and BSD awk alike, and they agree.
assign() {
  awk -v n="$1" '
    BEGIN { for (i = 32; i < 127; i++) ord[sprintf("%c", i)] = i }
    {
      h = 0
      for (i = 1; i <= length($0); i++) h = (h * 31 + ord[substr($0, i, 1)]) % 2147483647
      print h % n + 1, $0
    }'
}

# pattern prints the -run pattern of shard, ^(A|B|…)$ over its names, given
# every name on stdin. Test names are Go identifiers, so none needs escaping.
# It fails when the shard has no tests.
pattern() {
  local shard=$1 shards=$2 mine
  mine=$(assign "$shards" | awk -v s="$shard" '$1 == s { print $2 }' | paste -sd '|' -)
  if [[ -z "$mine" ]]; then
    echo "race-shards: shard $shard of $shards has no tests" >&2
    return 1
  fi
  printf '^(%s)$\n' "$mine"
}

# count prints how many lines $1 has.
count() {
  if [[ -z "$1" ]]; then
    echo 0
  else
    printf '%s\n' "$1" | wc -l | tr -d ' '
  fi
}

# indent prints $1 with each line indented, for a list in an error.
indent() {
  printf '%s\n' "$1" | sed 's/^/  /' >&2
}

check_shards() {
  if ! [[ "$1" =~ ^[1-9][0-9]*$ ]]; then
    echo "race-shards: the number of shards must be a positive integer, not \"$1\"" >&2
    exit 2
  fi
}

cmd_run() {
  [[ $# -ge 3 ]] || usage
  local shard=$1 shards=$2 pkg=$3
  shift 3
  check_shards "$shards"
  if ! [[ "$shard" =~ ^[1-9][0-9]*$ ]] || ((shard > shards)); then
    echo "race-shards: the shard must be 1 to $shards, not \"$shard\"" >&2
    exit 2
  fi
  local all run mine
  all=$(names "$pkg" . "$@") || exit 1
  run=$(printf '%s\n' "$all" | pattern "$shard" "$shards") || exit 1
  mine=$(names "$pkg" "$run" "$@") || exit 1
  echo "race-shards: shard $shard of $shards of $pkg runs $(count "$mine") of its $(count "$all") tests"
  go test "$@" -run "$run" "$pkg"
}

cmd_check() {
  [[ $# -ge 2 ]] || usage
  local shards=$1 pkg=$2
  shift 2
  check_shards "$shards"
  local listed all union="" s run got
  listed=$(names "$pkg" . "$@") || exit 1
  all=$(printf '%s\n' "$listed" | sort)
  for ((s = 1; s <= shards; s++)); do
    run=$(printf '%s\n' "$all" | pattern "$s" "$shards") || exit 1
    got=$(names "$pkg" "$run" "$@") || exit 1
    echo "race-shards: shard $s of $shards of $pkg selects $(count "$got") tests"
    union+="$got"$'\n'
  done
  local selected distinct dups missing extra
  selected=$(printf '%s' "$union" | awk 'NF' | sort)
  distinct=$(printf '%s\n' "$selected" | uniq)
  dups=$(printf '%s\n' "$selected" | uniq -d)
  missing=$(comm -23 <(printf '%s\n' "$all") <(printf '%s\n' "$distinct"))
  extra=$(comm -13 <(printf '%s\n' "$all") <(printf '%s\n' "$distinct"))
  echo "race-shards: $pkg lists $(count "$all") tests, and its $shards shards select $(count "$selected")"
  local failed=0
  if [[ -n "$missing" ]]; then
    echo "race-shards: no shard runs these tests:" >&2
    indent "$missing"
    failed=1
  fi
  if [[ -n "$dups" ]]; then
    echo "race-shards: more than one shard runs these tests:" >&2
    indent "$dups"
    failed=1
  fi
  if [[ -n "$extra" ]]; then
    echo "race-shards: a shard selects these, which the package's list doesn't have:" >&2
    indent "$extra"
    failed=1
  fi
  return "$failed"
}

# cmd_entry is the matrix's own check: each job runs shard job-index + 1, so
# a label that differs means the matrix doesn't list the shards as 1 to N,
# and its labels name shards other than the ones its jobs run.
cmd_entry() {
  [[ $# -eq 3 ]] || usage
  local label=$1 index=$2 shards=$3
  check_shards "$shards"
  if ! [[ "$index" =~ ^[0-9]+$ ]]; then
    echo "race-shards: the matrix index must be a non-negative integer, not \"$index\"" >&2
    exit 2
  fi
  if [[ "$label" != "$((index + 1))" ]]; then
    echo "::error::matrix entry $((index + 1)) is labelled shard $label: list the shards as 1 to $shards, in order"
    exit 1
  fi
}

case "${1:-}" in
  run) shift && cmd_run "$@" ;;
  check) shift && cmd_check "$@" ;;
  entry) shift && cmd_entry "$@" ;;
  *) usage ;;
esac
