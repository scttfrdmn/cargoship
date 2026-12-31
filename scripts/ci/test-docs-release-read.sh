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
# A tag that isn't vX.Y.Z or vX.Y.Z-PRERELEASE is refused before any read,
# and isn't echoed.
check "a tag short of vX.Y.Z is refused unread"  v0.58        2    0     -       "$new"
check "a tag with a newline is refused unread"   'v0.58.0\nv0.57.0' 2 0  -       "$new"
# shellcheck disable=SC2016 # the $( is the input under test, unexpanded on purpose
check "a tag with \$( is refused unread"         'v0.58.0$(touch pwned)' 2 0 - "$new"
check "a tag with a space is refused unread"     'v0.58.0 true' 2 0      -       "$new"
check "a tag without its v is refused unread"    0.58.0       2    0     -       "$new"

# Usage errors exit 2.
got_exit=0
PATH="$work/bin:$PATH" GITHUB_REPOSITORY=owner/repo bash "$script" >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 2 ]; then
  echo "FAIL: no arguments: exit ${got_exit} (want 2)"
  failed=1
else
  echo "ok: no arguments is a usage error"
fi

if [ "$failed" -ne 0 ]; then
  echo "docs-release-read: FAILED"
  exit 1
fi
echo "docs-release-read: all cases passed"
