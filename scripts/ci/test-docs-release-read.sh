#!/usr/bin/env bash
# scripts/ci/test-docs-release-read.sh
#
# Tests scripts/ci/docs-release-read.sh, a Deploy Documentation run's one
# release read (#3119, #898), against a stub gh. When the Release workflow
# starts the run for the release it just published, a listing that lags the
# publish must be read again, and a release that never shows must fail the
# run, not deploy the previous root. A push or a dispatch by hand reads once.
# Each case checks the exit code, the number of reads and the file written.
#
# It also pins scripts/ci/release-tag-ok.sh, the one release-tag pattern the
# read checks RELEASE_TAG with: its cases, that every check of a release tag
# calls it and none keeps a copy of the pattern, and that release.yml runs it
# before anything builds a draft.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/docs-release-read.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

mkdir "$work/bin"
# The stub answers read N with $STUB_DIR/N, or with the highest-numbered
# answer once it runs out; an answer of "FAIL" is a failed listing. It counts
# its calls in $STUB_DIR/calls and records the arguments of the last one.
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
n=$(( $(cat "$STUB_DIR/calls" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$STUB_DIR/calls"
printf '%s\n' "$@" >"$STUB_DIR/args"
answer="$STUB_DIR/$n"
while [ ! -f "$answer" ] && [ "$n" -gt 1 ]; do
  n=$((n - 1))
  answer="$STUB_DIR/$n"
done
if [ "$(cat "$answer")" = FAIL ]; then
  echo "HTTP 502: Bad Gateway" >&2
  exit 1
fi
cat "$answer"
STUB
chmod +x "$work/bin/gh"

# check NAME RELEASE_TAG WANT_EXIT WANT_READS WANT_FILE ANSWER...
# WANT_FILE is the file the script must write, or "-" for none. RELEASE_TAG
# goes through printf %b, so "\n" in it is a newline. A refused tag (exit 2)
# must not be echoed.
check() {
  local name=$1 tag want_exit=$3 want_reads=$4 want_file=$5
  tag=$(printf '%b' "$2")
  shift 5
  local dir="$work/case" out="$work/case/releases" got_exit=0 got_reads i=0
  rm -rf "$dir"
  mkdir "$dir"
  for answer in "$@"; do
    i=$((i + 1))
    printf '%b' "$answer" >"$dir/$i"
  done
  PATH="$work/bin:$PATH" STUB_DIR="$dir" GITHUB_REPOSITORY=owner/repo DOCS_RELEASE_READ_DELAYS="0 0 0" \
    bash "$script" "$out" "$tag" >"$dir/stdout" 2>&1 || got_exit=$?
  got_reads=$(cat "$dir/calls" 2>/dev/null || echo 0)
  if [ "$got_exit" -ne "$want_exit" ] || [ "$got_reads" -ne "$want_reads" ]; then
    echo "FAIL: ${name}: exit ${got_exit} (want ${want_exit}), ${got_reads} reads (want ${want_reads})"
    sed 's/^/    /' "$dir/stdout"
    failed=1
    return
  fi
  if [ "$want_file" = "-" ]; then
    if [ -e "$out" ]; then
      echo "FAIL: ${name}: wrote ${out} on a failed read"
      failed=1
      return
    fi
  elif [ "$(cat "$out")" != "$(printf '%b' "$want_file")" ]; then
    echo "FAIL: ${name}: wrote '$(cat "$out")', want '$(printf '%b' "$want_file")'"
    failed=1
    return
  fi
  if [ "$want_exit" -ne 0 ] && ! grep -q '^::error' "$dir/stdout"; then
    echo "FAIL: ${name}: failed without an ::error:: line"
    failed=1
    return
  fi
  if [ "$want_exit" -eq 2 ]; then
    if [ -n "$tag" ] && grep -qF -- "$tag" "$dir/stdout"; then
      echo "FAIL: ${name}: echoed the refused tag"
      sed 's/^/    /' "$dir/stdout"
      failed=1
      return
    fi
    echo "ok: ${name}"
    return
  fi
  if ! grep -qx -- '--exclude-drafts' "$dir/args"; then
    echo "FAIL: ${name}: the listing doesn't exclude drafts"
    failed=1
    return
  fi
  echo "ok: ${name}"
}

old='v0.57.0 false\n'
new='v0.58.0 false\nv0.57.0 false\n'
# name                                           release_tag  exit reads file    answers...
check "a push reads once"                        ""           0    1     "$old"  "$old"
check "a push doesn't wait for any release"      ""           0    1     "$old"  "$old" "$new"
check "a push's failed listing fails"            ""           1    1     -       FAIL "$old"
check "the Release run's tag, listed at once"    v0.58.0      0    1     "$new"  "$new"
check "a lagging listing is read again"          v0.58.0      0    3     "$new"  "$old" "$old" "$new"
check "a failed listing is read again"           v0.58.0      0    2     "$new"  FAIL "$new"
check "a release that never shows fails"         v0.58.0      1    4     -       "$old"
check "a listing that keeps failing fails"       v0.58.0      1    4     -       FAIL
check "a tag only as a prefix doesn't count"     v0.58.0      1    4     -       'v0.58.0-rc.1 true\nv0.57.0 false\n'
check "a published rc counts"                    v0.58.0-rc.1 0    1     'v0.58.0-rc.1 true\nv0.57.0 false\n' 'v0.58.0-rc.1 true\nv0.57.0 false\n'
check "an rc tag passes the check, then waits"   v0.58.0-rc.2 0    2     'v0.58.0-rc.2 true\n' 'v0.57.0 false\n' 'v0.58.0-rc.2 true\n'
check "an inner hyphen passes the check"         v0.58.0-rc-1 0    1     'v0.58.0-rc-1 true\n' 'v0.58.0-rc-1 true\n'
check "a beta tag passes the check"              v0.58.0-beta.2 0  1     'v0.58.0-beta.2 true\n' 'v0.58.0-beta.2 true\n'
# A tag that isn't vX.Y.Z or vX.Y.Z-PRERELEASE is refused before any read,
# and isn't echoed.
check "a tag short of vX.Y.Z is refused unread"  v0.58        2    0     -       "$new"
check "a tag with a newline is refused unread"   'v0.58.0\nv0.57.0' 2 0  -       "$new"
# shellcheck disable=SC2016 # the $( is the input under test, unexpanded on purpose
check "a tag with \$( is refused unread"         'v0.58.0$(touch pwned)' 2 0 - "$new"
check "a tag with a space is refused unread"     'v0.58.0 true' 2 0      -       "$new"
check "a tag without its v is refused unread"    0.58.0       2    0     -       "$new"
check "build metadata is refused unread"         v0.58.0+build.1 2 0     -       "$new"
check "an empty prerelease is refused unread"    v0.58.0-     2    0     -       "$new"

# Usage errors exit 2.
got_exit=0
PATH="$work/bin:$PATH" GITHUB_REPOSITORY=owner/repo bash "$script" >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 2 ]; then
  echo "FAIL: no arguments: exit ${got_exit} (want 2)"
  failed=1
else
  echo "ok: no arguments is a usage error"
fi

# release-tag-ok.sh itself: exit 0 or 2, and never a word of output.
tag_ok="$here/release-tag-ok.sh"
# tag_case NAME WANT_EXIT ARG...
tag_case() {
  local name=$1 want=$2 got=0 out
  shift 2
  out=$(bash "$tag_ok" "$@" 2>&1) || got=$?
  if [ "$got" -ne "$want" ] || [ -n "$out" ]; then
    echo "FAIL: release-tag-ok: ${name}: exit ${got} (want ${want}), output '${out}' (want none)"
    failed=1
  else
    echo "ok: release-tag-ok: ${name}"
  fi
}
tag_case "a stable tag"        0 v0.58.0
tag_case "an rc with a dot"    0 v0.58.0-rc.1
tag_case "an inner hyphen"     0 v0.58.0-rc-1
tag_case "a beta"              0 v0.58.0-beta.2
tag_case "build metadata"      2 v0.58.0+build.1
# shellcheck disable=SC2016 # the $( is the input under test, unexpanded on purpose
tag_case "a refused tag"       2 'v0.58.0$(x)'
tag_case "no tag"              2
tag_case "two tags"            2 v0.58.0 v0.58.1

# One pattern, defined once: each check of a release tag calls the script,
# and none of them, nor any other workflow or CI script, keeps a copy of an
# anchored tag pattern (^v<major>.<minor>.<patch>). Version strings matched
# inside other text, as check-doc-versions.sh does, aren't tag checks.
#
# A call is a line that runs the script, not a comment naming it: lines that
# start with # (after leading space) don't count.
repo=$(cd "$here/../.." && pwd)
# calls FILE ERE: how many non-comment lines of FILE match ERE.
calls() {
  awk -v re="$2" '/^[[:space:]]*#/ { next } $0 ~ re { n++ } END { print n + 0 }' "$1"
}
# check_calls FILE ERE WANT
check_calls() {
  local got
  got=$(calls "$repo/$1" "$2")
  if [ "$got" -ne "$3" ]; then
    echo "FAIL: ${1} runs release-tag-ok.sh ${got} times (want ${3})"
    failed=1
  else
    echo "ok: ${1} runs release-tag-ok.sh ${3} time(s)"
  fi
}
check_calls scripts/ci/docs-release-read.sh 'bash "[$]here/release-tag-ok[.]sh"' 1
check_calls .github/workflows/release.yml 'bash scripts/ci/release-tag-ok[.]sh' 1
# the guard, attach-report's release_tag, and a re-attach's ref
check_calls .github/workflows/real-aws-integration.yml 'bash scripts/ci/release-tag-ok[.]sh' 3
if copies=$(grep -rlF -- '^v[0-9]+\.[0-9]+\.[0-9]+' "$repo/.github/workflows" "$repo/scripts/ci" | grep -v '/release-tag-ok\.sh$' | grep -v '/test-docs-release-read\.sh$'); then
  echo "FAIL: a copy of the release-tag pattern outside release-tag-ok.sh: $(echo "$copies" | tr '\n' ' ')"
  failed=1
else
  echo "ok: the release-tag pattern is defined once"
fi

# release.yml checks the tag before anything builds: in the goreleaser job,
# the check's call comes before every step that uses an action other than
# checkout, goreleaser's among them. Comment lines don't count.
order=$(awk '
  /^  goreleaser:$/ { injob = 1; next }
  injob && /^  [A-Za-z0-9_-]+:$/ { injob = 0 }
  !injob { next }
  /^[[:space:]]*#/ { next }
  /bash scripts\/ci\/release-tag-ok\.sh/ && !check { check = NR }
  /uses: / && !/uses: actions\/checkout@/ && !first { first = NR }
  /uses: goreleaser\/goreleaser-action@/ && !gr { gr = NR }
  END { printf "%d %d %d\n", check, first, gr }
' "$repo/.github/workflows/release.yml")
read -r check_line first_line gr_line <<<"$order"
if [ "$check_line" -eq 0 ] || [ "$gr_line" -eq 0 ] || [ "$check_line" -ge "$first_line" ] || [ "$check_line" -ge "$gr_line" ]; then
  echo "FAIL: release.yml's goreleaser job doesn't check the tag before it builds (check at line ${check_line}, first non-checkout action at ${first_line}, goreleaser at ${gr_line})"
  failed=1
else
  echo "ok: release.yml checks the tag (line ${check_line}) before any build step (line ${first_line}) and goreleaser (line ${gr_line})"
fi

if [ "$failed" -ne 0 ]; then
  echo "docs-release-read: FAILED"
  exit 1
fi
echo "docs-release-read: all cases passed"
